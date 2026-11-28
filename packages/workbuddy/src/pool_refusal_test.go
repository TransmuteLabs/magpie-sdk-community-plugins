package workbuddy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestFlashPoolRefusalNeedsTypedFutureReset(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	const reply = `{"error":{"type":"rate_limit_exceeded","message":"Usage limit reached. Your usage will reset at 2026-11-26 18:32:30 UTC+8"}}`
	const resetText = "2026-11-26T10:32:30Z"
	reset, err := time.Parse(time.RFC3339, resetText)
	if err != nil {
		t.Fatal(err)
	}
	now := reset.Add(-time.Minute).UnixMilli()
	t.Run("both aliases", func(t *testing.T) {
		for _, modelID := range []string{model, "deepseek-v4.1-flash-sg"} {
			result, timestamp := flashPoolRefusal(http.StatusTooManyRequests, modelID, "", []byte(reply), now)
			if timestamp != reset.UnixMilli() || result.Outcome != "not-started" || result.Refusal == nil ||
				result.Refusal.Evidence != "rejected-before-effect" || len(result.Refusal.Windows) != 1 {
				t.Fatalf("typed refusal %s: %+v, reset %d", modelID, result, timestamp)
			}
			window := result.Refusal.Windows[0]
			if window.ResetAt != resetText || !slices.Equal(window.Models, []string{model, "deepseek-v4.1-flash-sg"}) {
				t.Fatalf("pool window: %+v", window)
			}
		}
	})
	gzipped := func(text string) []byte {
		t.Helper()
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := io.WriteString(writer, text); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return compressed.Bytes()
	}
	t.Run("gzip response", func(t *testing.T) {
		result, timestamp := flashPoolRefusal(429, model, "gzip", gzipped(reply), now)
		if timestamp != reset.UnixMilli() || result.Refusal == nil {
			t.Fatalf("gzip refused result=%+v reset=%d", result, timestamp)
		}
	})
	t.Run("oversize decoded response", func(t *testing.T) {
		_, timestamp := flashPoolRefusal(429, model, "gzip", gzipped(reply+strings.Repeat(" ", 64<<10)), now)
		if timestamp != 0 {
			t.Fatalf("oversize response accepted: reset=%d", timestamp)
		}
	})
	t.Run("truncated gzip response", func(t *testing.T) {
		body := gzipped(reply)
		_, timestamp := flashPoolRefusal(429, model, "gzip", body[:len(body)-1], now)
		if timestamp != 0 {
			t.Fatalf("truncated gzip accepted: reset=%d", timestamp)
		}
	})
	for _, testcase := range []struct {
		name   string
		status int
		model  string
		body   string
		now    int64
	}{
		{"paid model", 429, "glm-5.3", reply, now},
		{"server error", 503, model, reply, now},
		{"expired", 429, model, reply, reset.UnixMilli()},
		{"untyped", 429, model, strings.Replace(reply, "rate_limit_exceeded", "error", 1), now},
		{"no reset", 429, model, strings.Replace(reply, "reset at", "return on", 1), now},
		{"invalid date", 429, model, strings.Replace(reply, "18:32:30", "17:92:30", 1), now},
		{"unknown time zone", 429, model, strings.Replace(reply, "UTC+8", "unknown", 1), now},
		{"trailing garbage", 429, model, reply + "not-json", now},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			result, timestamp := flashPoolRefusal(testcase.status, testcase.model, "", []byte(testcase.body), testcase.now)
			if timestamp != 0 || result.Refusal != nil {
				t.Fatalf("unexpected refusal: %+v, reset %d", result, timestamp)
			}
		})
	}
}

type flashPoolStateRecord struct {
	version uint64
	value   json.RawMessage
}

type flashPoolStateStore struct {
	mu      sync.Mutex
	records map[string]flashPoolStateRecord
}

func newFlashPoolStateStore() *flashPoolStateStore {
	return &flashPoolStateStore{records: map[string]flashPoolStateRecord{}}
}

func (s *flashPoolStateStore) get(key string) sdk.StateValue {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[key]
	return sdk.StateValue{
		Found:   rec.version != 0,
		Version: strconv.FormatUint(rec.version, 10),
		Value:   slices.Clone(rec.value),
	}
}

func (s *flashPoolStateStore) cas(req sdk.StateCASRequest) (sdk.StateCASResult, *sdk.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expected uint64
	if req.Version != "" {
		parsed, err := strconv.ParseUint(req.Version, 10, 64)
		if err != nil {
			return sdk.StateCASResult{}, &sdk.Error{Code: "invalid_state", Message: "invalid state version"}
		}
		expected = parsed
	}
	rec := s.records[req.Key]
	if rec.version != expected {
		return sdk.StateCASResult{Swapped: false, Version: strconv.FormatUint(rec.version, 10)}, nil
	}
	rec.version++
	rec.value = slices.Clone(req.Value)
	s.records[req.Key] = rec
	return sdk.StateCASResult{Swapped: true, Version: strconv.FormatUint(rec.version, 10)}, nil
}

func (s *flashPoolStateStore) version(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strconv.FormatUint(s.records[key].version, 10)
}

func TestFlashPoolUsageStateCheckC33(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 31, 30, 0, time.UTC)
	const resetText = "2026-11-26T10:32:30Z"
	resetTime, err := time.Parse(time.RFC3339, resetText)
	if err != nil {
		t.Fatal(err)
	}
	const refusalReply = `{"error":{"type":"rate_limit_exceeded","message":"Usage limit reached. Your usage will reset at 2026-11-26 18:32:30 UTC+8"}}`

	newFixture := func(t *testing.T, store *flashPoolStateStore, enterpriseMode, failSummary *atomic.Bool, summaryHits *atomic.Int32) *wbHarness {
		t.Helper()
		dir := t.TempDir()
		factory := func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case summaryURI:
					if summaryHits != nil {
						summaryHits.Add(1)
					}
					if failSummary != nil && failSummary.Load() {
						return jsonResponse(500, map[string]any{"code": 5000, "msg": "meter unavailable"}, nil), nil
					}
					if enterpriseMode != nil && enterpriseMode.Load() {
						return jsonResponse(200, map[string]any{
							"code": 0,
							"data": map[string]any{"Packages": []any{}},
						}, nil), nil
					}
					return jsonResponse(200, map[string]any{
						"code": 0,
						"data": map[string]any{
							"IsPaidUser":              true,
							"SubscriptionPackageCode": "TCACA_code_002_AkiJS3ZHF5",
							"CreditGroups": []any{
								map[string]any{"Kind": "plan_base", "CycleTotalCapacity": "500", "CycleUsedCapacity": "50"},
							},
							"Packages": []any{
								map[string]any{"PackageCode": "TCACA_code_002_AkiJS3ZHF5", "CycleTotalCapacity": "500", "CycleUsedCapacity": "50"},
							},
						},
					}, nil), nil
				case "/billing/meter/get-user-resource-paid-packages":
					return jsonResponse(200, map[string]any{
						"code": 0,
						"data": map[string]any{"TotalCount": 0, "Accounts": []any{}},
					}, nil), nil
				case "/billing/meter/get-user-resource-free-packages":
					return jsonResponse(200, map[string]any{
						"code": 0,
						"data": map[string]any{"TotalCount": 0, "Accounts": []any{}},
					}, nil), nil
				case "/billing/meter/get-enterprise-user-usage":
					return jsonResponse(200, map[string]any{
						"code": 0,
						"data": map[string]any{
							"limitNum":       "1000",
							"credit":         "250",
							"cycleStartTime": "2026-11-01 00:00:00",
							"cycleResetTime": "2026-12-01 00:00:00",
						},
					}, nil), nil
				case "/v3/config":
					return jsonResponse(200, map[string]any{
						"code": 0,
						"data": map[string]any{
							"agents": []any{
								map[string]any{"name": "cli", "models": []any{"deepseek-v4.1-flash"}},
							},
							"models": []any{
								map[string]any{"id": "deepseek-v4.1-flash", "credits": "0"},
							},
						},
					}, nil), nil
				case "/v2/chat/completions":
					return jsonResponse(http.StatusTooManyRequests, refusalReply, nil), nil
				case "/v2/report":
					return jsonResponse(200, map[string]any{"code": 0}, nil), nil
				default:
					return jsonResponse(404, map[string]any{"error": req.URL.Path}, nil), nil
				}
			}), func() {}, nil
		}
		mod := NewModule(ModuleOptions{
			Endpoints:   Endpoints{CN: "https://cn.test", AI: "https://ai.test"},
			Now:         func() time.Time { return now },
			HTTPFactory: factory,
			WorkDir:     func() string { return dir },
			HomeDir:     func() string { return dir },
			Env:         func(string) string { return "" },
		})
		harness := newWBHarness(t, mod, nil)
		if store != nil {
			harness.onHostCall = func(method string, params json.RawMessage) (any, *sdk.Error, bool) {
				switch method {
				case sdk.MethodStateGet:
					var req sdk.StateGetRequest
					if err := json.Unmarshal(params, &req); err != nil {
						return nil, &sdk.Error{Code: "invalid_params", Message: err.Error()}, true
					}
					return store.get(req.Key), nil, true
				case sdk.MethodStateCAS:
					var req sdk.StateCASRequest
					if err := json.Unmarshal(params, &req); err != nil {
						return nil, &sdk.Error{Code: "invalid_params", Message: err.Error()}, true
					}
					res, hostErr := store.cas(req)
					return res, hostErr, true
				default:
					return nil, nil, false
				}
			}
		}
		return harness
	}

	readUsage := func(t *testing.T, harness *wbHarness, scope sdk.Scope, cred *Credential, revision string) sdk.UsageResult {
		t.Helper()
		frame, _ := harness.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: revision}, cred)
		if frame.Error != nil {
			t.Fatalf("usage RPC failed: %v", frame.Error)
		}
		validated, _, err := sdk.ValidateUsageResult(Manifest(), frame.Result)
		if err != nil {
			t.Fatalf("sdk.ValidateUsageResult rejected result: %v\nraw=%s", err, string(frame.Result))
		}
		if validated.Revision != revision {
			t.Fatalf("usage revision = %q, want %q", validated.Revision, revision)
		}
		return validated
	}

	findWindow := func(windows []sdk.UsageWindow, name string) (sdk.UsageWindow, bool) {
		for _, win := range windows {
			if win.Name == name {
				return win, true
			}
		}
		return sdk.UsageWindow{}, false
	}

	t.Run("quiet-usage-carries-state-check-across-concurrent-refusal", func(t *testing.T) {
		for _, startVersion := range []string{"0", "1"} {
			t.Run("version-"+startVersion, func(t *testing.T) {
				store := newFlashPoolStateStore()
				if startVersion == "1" {
					expired, _ := json.Marshal(now.Add(-time.Minute).UnixMilli())
					if casRes, casErr := store.cas(sdk.StateCASRequest{
						Key:     flashPoolStateKey,
						Version: "0",
						Value:   expired,
					}); casErr != nil || !casRes.Swapped || casRes.Version != "1" {
						t.Fatalf("seed expired state failed: res=%+v err=%v", casRes, casErr)
					}
				}
				fxA := newFixture(t, store, nil, nil, nil)
				fxB := newFixture(t, store, nil, nil, nil)
				cred := sampleOAuthCred(ProviderAI, now.Add(time.Hour).UnixMilli())
				scope := sdk.Scope{Provider: ProviderAI, Account: "acct-ai-" + startVersion, Generation: 1}

				baseHostCall := fxA.onHostCall
				refusalCommitted := false
				fxA.onHostCall = func(method string, params json.RawMessage) (any, *sdk.Error, bool) {
					if method == sdk.MethodNetworkProxy && !refusalCommitted {
						var proxyReq sdk.NetworkProxyRequest
						if json.Unmarshal(params, &proxyReq) == nil && strings.Contains(proxyReq.URL, summaryURI) {
							refusalCommitted = true
							execFrame, _ := fxB.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
								Protocol: "chat",
								Model:    "deepseek-v4.1-flash",
								Body: rawJSON(map[string]any{
									"model":    "deepseek-v4.1-flash",
									"messages": []map[string]string{{"role": "user", "content": "hi"}},
								}),
							}, &cred)
							var execRes sdk.ExecuteResult
							if err := json.Unmarshal(execFrame.Result, &execRes); execFrame.Error != nil || err != nil {
								t.Fatalf("peer execute failed: rpc=%v decode=%v", execFrame.Error, err)
							}
							if execRes.Outcome != "not-started" || execRes.Refusal == nil {
								t.Fatalf("peer execute did not return flash pool refusal: %+v", execRes)
							}
						}
					}
					return baseHostCall(method, params)
				}

				stale := readUsage(t, fxA, scope, &cred, "7")
				if !refusalCommitted {
					t.Fatal("fixture did not commit peer flash refusal during Usage")
				}
				wantStaleCheck := sdk.StateVersionCheck{Key: flashPoolStateKey, Version: startVersion}
				if stale.ReadDeferred || stale.StateCAS != nil || stale.StateCheck == nil || *stale.StateCheck != wantStaleCheck {
					t.Fatalf("in-flight Usage did not carry originally read stateCheck %+v: %+v", wantStaleCheck, stale)
				}
				if _, hasFlash := findWindow(stale.Windows, freeWindowAI.Name); hasFlash {
					t.Fatalf("in-flight Usage unexpectedly included post-read flash refusal window: %+v", stale.Windows)
				}
				afterVersion := store.version(flashPoolStateKey)
				if afterVersion == stale.StateCheck.Version {
					t.Fatalf("peer refusal did not advance state version beyond %q", startVersion)
				}

				fresh := readUsage(t, fxA, scope, &cred, "7")
				wantFreshCheck := sdk.StateVersionCheck{Key: flashPoolStateKey, Version: afterVersion}
				if fresh.ReadDeferred || fresh.StateCAS != nil || fresh.StateCheck == nil || *fresh.StateCheck != wantFreshCheck {
					t.Fatalf("refreshed Usage did not carry updated stateCheck %+v: %+v", wantFreshCheck, fresh)
				}
				flashWin, hasFlash := findWindow(fresh.Windows, freeWindowAI.Name)
				if !hasFlash {
					t.Fatalf("refreshed Usage missing confirmed flash refusal window: %+v", fresh.Windows)
				}
				if flashWin.Used != 100 || flashWin.ResetsAt != resetTime.UnixMilli() || flashWin.Aside ||
					flashWin.Amount != nil || flashWin.Limit != 0 ||
					!slices.Equal(flashWin.Models, []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-sg"}) {
					t.Fatalf("unexpected confirmed flash refusal window: %+v", flashWin)
				}
			})
		}
	})

	t.Run("absent-empty-version-normalizes-to-zero", func(t *testing.T) {
		fx := newFixture(t, nil, nil, nil, nil)
		fx.onHostCall = func(method string, _ json.RawMessage) (any, *sdk.Error, bool) {
			if method == sdk.MethodStateGet {
				return sdk.StateValue{Found: false, Version: ""}, nil, true
			}
			return nil, nil, false
		}
		cred := sampleOAuthCred(ProviderAI, now.Add(time.Hour).UnixMilli())
		scope := sdk.Scope{Provider: ProviderAI, Account: "acct-ai-empty", Generation: 1}
		res := readUsage(t, fx, scope, &cred, "3")
		want := sdk.StateVersionCheck{Key: flashPoolStateKey, Version: "0"}
		if res.StateCheck == nil || *res.StateCheck != want {
			t.Fatalf("StateCheck = %+v, want %+v", res.StateCheck, want)
		}
	})

	t.Run("enterprise-fallback-carries-state-check", func(t *testing.T) {
		store := newFlashPoolStateStore()
		var enterpriseMode atomic.Bool
		enterpriseMode.Store(true)
		fx := newFixture(t, store, &enterpriseMode, nil, nil)
		cred := sampleOAuthCred(ProviderAI, now.Add(time.Hour).UnixMilli())
		scope := sdk.Scope{Provider: ProviderAI, Account: "acct-ai-ent", Generation: 1}

		before := readUsage(t, fx, scope, &cred, "4")
		wantBefore := sdk.StateVersionCheck{Key: flashPoolStateKey, Version: "0"}
		if before.StateCheck == nil || *before.StateCheck != wantBefore {
			t.Fatalf("enterprise before refusal StateCheck = %+v, want %+v", before.StateCheck, wantBefore)
		}

		value, _ := json.Marshal(resetTime.UnixMilli())
		if casRes, casErr := store.cas(sdk.StateCASRequest{
			Key:     flashPoolStateKey,
			Version: "0",
			Value:   value,
		}); casErr != nil || !casRes.Swapped {
			t.Fatalf("seed refusal state failed: res=%+v err=%v", casRes, casErr)
		}
		after := readUsage(t, fx, scope, &cred, "4")
		wantAfter := sdk.StateVersionCheck{Key: flashPoolStateKey, Version: "1"}
		if after.StateCheck == nil || *after.StateCheck != wantAfter {
			t.Fatalf("enterprise after refusal StateCheck = %+v, want %+v", after.StateCheck, wantAfter)
		}
		if _, hasFlash := findWindow(after.Windows, freeWindowAI.Name); !hasFlash {
			t.Fatalf("enterprise Usage missing confirmed flash refusal window: %+v", after.Windows)
		}
	})

	t.Run("state-read-failure-defers-usage-closed", func(t *testing.T) {
		cases := []struct {
			name    string
			reply   sdk.StateValue
			hostErr *sdk.Error
		}{
			{name: "host-error", hostErr: &sdk.Error{Code: "internal", Message: "state store busy"}},
			{name: "non-canonical-version", reply: sdk.StateValue{Found: true, Version: "01", Value: json.RawMessage(`1`)}},
			{name: "found-with-zero-version", reply: sdk.StateValue{Found: true, Version: "0", Value: json.RawMessage(`1`)}},
			{name: "missing-with-nonzero-version", reply: sdk.StateValue{Found: false, Version: "1"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var summaryHits atomic.Int32
				fx := newFixture(t, nil, nil, nil, &summaryHits)
				fx.onHostCall = func(method string, _ json.RawMessage) (any, *sdk.Error, bool) {
					if method == sdk.MethodStateGet {
						if tc.hostErr != nil {
							return nil, tc.hostErr, true
						}
						return tc.reply, nil, true
					}
					return nil, nil, false
				}
				cred := sampleOAuthCred(ProviderAI, now.Add(time.Hour).UnixMilli())
				scope := sdk.Scope{Provider: ProviderAI, Account: "acct-ai-err", Generation: 1}
				res := readUsage(t, fx, scope, &cred, "9")
				if !res.ReadDeferred || res.Error == "" || res.StateCheck != nil || len(res.Windows) != 0 {
					t.Fatalf("expected deferred closed Usage without StateCheck, got %+v", res)
				}
				if summaryHits.Load() != 0 {
					t.Fatalf("expected no billing summary call after state read failure, got %d", summaryHits.Load())
				}
			})
		}
	})

	t.Run("billing-error-omits-state-check", func(t *testing.T) {
		store := newFlashPoolStateStore()
		var failSummary atomic.Bool
		failSummary.Store(true)
		fx := newFixture(t, store, nil, &failSummary, nil)
		cred := sampleOAuthCred(ProviderAI, now.Add(time.Hour).UnixMilli())
		scope := sdk.Scope{Provider: ProviderAI, Account: "acct-ai-500", Generation: 1}
		res := readUsage(t, fx, scope, &cred, "11")
		if res.Error == "" || res.StateCheck != nil {
			t.Fatalf("expected error Usage without StateCheck, got %+v", res)
		}
	})

	t.Run("unscoped-ai-and-china-omit-state-check", func(t *testing.T) {
		cases := []struct {
			name  string
			scope sdk.Scope
			site  string
		}{
			{name: "unscoped-ai-no-account", scope: sdk.Scope{Provider: ProviderAI, Generation: 1}, site: ProviderAI},
			{name: "unscoped-ai-no-generation", scope: sdk.Scope{Provider: ProviderAI, Account: "acct-ai"}, site: ProviderAI},
			{name: "china-account-scoped", scope: sdk.Scope{Provider: ProviderWorkBuddy, Account: "acct-cn", Generation: 1}, site: ProviderWorkBuddy},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var stateGets atomic.Int32
				fx := newFixture(t, nil, nil, nil, nil)
				fx.onHostCall = func(method string, _ json.RawMessage) (any, *sdk.Error, bool) {
					if method == sdk.MethodStateGet {
						stateGets.Add(1)
						return nil, &sdk.Error{Code: "unexpected", Message: fmt.Sprintf("unexpected %s", method)}, true
					}
					return nil, nil, false
				}
				cred := sampleOAuthCred(tc.site, now.Add(time.Hour).UnixMilli())
				res := readUsage(t, fx, tc.scope, &cred, "12")
				if res.Error != "" || res.StateCheck != nil {
					t.Fatalf("expected clean Usage without StateCheck, got %+v", res)
				}
				if stateGets.Load() != 0 {
					t.Fatalf("unexpected MethodStateGet count %d", stateGets.Load())
				}
			})
		}
	})
}
