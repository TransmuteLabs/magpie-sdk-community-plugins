package zcode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/controller"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type giftFixture struct {
	remaining  atomic.Int64
	start      atomic.Int32
	paid       atomic.Int32
	quota      atomic.Int64
	quotaReset atomic.Int64
	quotaErr   atomic.Int32
	reserve    atomic.Bool
	allow52    atomic.Bool
	answer     string
	media      string
	paidReply  http.HandlerFunc
	status     int
}

func newGiftFixture(t *testing.T, answer string, status int) (*giftFixture, *httptest.Server) {
	t.Helper()
	fixture := &giftFixture{answer: answer, status: status}
	fixture.remaining.Store(75)
	fixture.quota.Store(100)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Date", fixtureNow.Format(http.TimeFormat))
		switch request.URL.Path {
		case "/api/v1/oauth/profile":
			profile(writer, request, "fixture-user")
		case "/api/v1/client/configs":
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{
				"configs": map[string]string{"builtin_provider_config_json": server.URL + "/public"},
			}})
		case "/public":
			config := modelConfigFixture()
			if fixture.allow52.Load() {
				delete(config["config"].(map[string]any)["modelConfigRules"].(map[string]any), "builtinProviderModelRules")
			}
			providers := config["config"].(map[string]any)["providerConfigRules"].(map[string]any)
			providers["providerRules"] = append(providers["providerRules"].([]any),
				map[string]any{"providerId": "account:zai-start-plan", "config": map[string]any{"builtinModelIds": []string{"GLM-5.3"}}})
			json.NewEncoder(writer).Encode(config)
		case "/api/biz/subscription/list":
			io.WriteString(writer, `{"code":200,"data":[{"status":"VALID","inCurrentPeriod":true,"productName":"GLM Coding Pro"}]}`)
		case "/api/v1/zcode-plan/billing/balance":
			balances := []any{map[string]any{"plan_id": "grant", "user_plan_id": "owned", "total_units": 100,
				"remaining_units": fixture.remaining.Load(), "capabilities": []string{
					"model:glm-5.3", "model:glm-limited-preview", "model:GLM-LIMITED-PREVIEW", "tool:web-search",
				}}}
			if fixture.reserve.Load() {
				balances = append(balances, map[string]any{"plan_id": "grant", "user_plan_id": "owned",
					"show_name": "Reserve", "total_units": 25, "remaining_units": 0, "capabilities": []string{"model:GLM-5.3"}})
			}
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{
				"plans": []any{map[string]any{"plan_id": "grant", "user_plan_id": "owned", "status": "active",
					"ends_at": fixtureNow.Add(time.Hour).Unix()}},
				"balances": balances,
			}})
		case "/quota/zai":
			if code := int(fixture.quotaErr.Load()); code != 0 {
				writer.WriteHeader(code)
				io.WriteString(writer, `{"code":500,"msg":"temporary quota error"}`)
				return
			}
			limit := map[string]any{"type": "TOKENS_LIMIT", "unit": 3, "number": 5, "percentage": fixture.quota.Load()}
			if resetAt := fixture.quotaReset.Load(); resetAt > 0 {
				limit["nextResetTime"] = resetAt
			}
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{
				"limits": []any{limit},
			}})
		case "/start":
			fixture.start.Add(1)
			if request.Header.Get("Authorization") != "Bearer fixture-zcode-session" || request.Header.Get("X-Api-Key") != "" {
				t.Error("gift request used a paid credential")
			}
			if fixture.media != "" {
				writer.Header().Set("Content-Type", fixture.media)
			}
			var body map[string]any
			json.NewDecoder(request.Body).Decode(&body)
			if strings.HasSuffix(body["model"].(string), "-Trial") {
				t.Error("gift alias reached the vendor")
			}
			writer.WriteHeader(fixture.status)
			io.WriteString(writer, fixture.answer)
		case "/zai":
			fixture.paid.Add(1)
			if fixture.paidReply != nil {
				fixture.paidReply(writer, request)
				return
			}
			io.WriteString(writer, `{"type":"message","content":[{"type":"text","text":"paid"}]}`)
		default:
			t.Errorf("unexpected gift fixture %s", request.URL.Path)
			writer.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	return fixture, server
}

func giftAccount() Credentials {
	account := nativeCredentials()
	account.Discovery = true
	return account
}

func giftRequest(model string) sdk.ExecuteRequest {
	return sdk.ExecuteRequest{Protocol: "messages", Model: model, Body: raw(map[string]any{"model": model, "messages": []any{}})}
}

func TestGiftCatalogKeepsSpentAliasesAndModelsAbsentFromPaidCatalog(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"type":"message","content":[]}`, 200)
	h := newHarness(t, endpointOptions(server))
	for _, remaining := range []int64{75, 0} {
		fixture.remaining.Store(remaining)
		account := giftAccount()
		frame, _ := h.call(sdk.MethodProviderModels, scope(account), sdk.ModelsRequest{}, raw(account))
		var result sdk.ModelsResult
		if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil {
			t.Fatalf("gift catalog: %+v", frame.Error)
		}
		seen := map[string]sdk.Model{}
		for _, model := range result.Models {
			seen[model.ID] = model
		}
		if !seen["GLM-5.3-Trial"].Free || !seen["glm-limited-preview-Trial"].Free || seen["GLM-5.3"].Free ||
			len(result.Models) != 3 {
			t.Fatalf("grant discovery lost a spent/uncatalogued free model or changed the paid model: %+v", result.Models)
		}
	}
}

func TestGiftTrialRefusalNeverSpendsPaidAndQuotaInside200Is429(t *testing.T) {
	for _, scenario := range []struct {
		answer string
		status int
		want   int
	}{
		{`{"type":"message","content":[{"type":"text","text":"gift"}]}`, 200, 200},
		{`{"code":1005,"msg":"exceed quota limit"}`, 200, 429},
		{`{"code":"1113","msg":"no resource package"}`, 200, 429},
		{`{"error":{"type":"permission_error","message":"refused"}}`, 403, 403},
	} {
		t.Run(scenario.answer, func(t *testing.T) {
			fixture, server := newGiftFixture(t, scenario.answer, scenario.status)
			fixture.quota.Store(20)
			h := newHarness(t, endpointOptions(server))
			account := giftAccount()
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
			var result sdk.ExecuteResult
			proved := giftSpentReply(scenario.status, []byte(scenario.answer))
			statusMatches := len(h.headers) == 1 && h.headers[0].Status == scenario.want
			if proved {
				statusMatches = json.Unmarshal(frame.Result, &result) == nil && result.Refusal != nil &&
					result.Refusal.Facts.Status == scenario.status && result.Outcome == "not-started" && !h.accepted.Load()
			}
			if frame.Error != nil || !statusMatches ||
				fixture.start.Load() != 1 || fixture.paid.Load() != 0 {
				t.Fatalf("strict gift route or quota translation failed: %+v %+v", frame.Error, h.headers)
			}
		})
	}
}

func TestGiftSpentTrialRefusesLocallyButStaysDiscoverable(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"type":"message","content":[]}`, 200)
	fixture.remaining.Store(0)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()
	frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
	if frame.Error == nil || frame.Error.Outcome != "not-started" || fixture.start.Load() != 0 ||
		fixture.paid.Load() != 0 || h.accepted.Load() {
		t.Fatal("spent Trial admitted inference or paid fallback")
	}
}

func TestGiftFreeFirstDefaultsOnAndCanBeDisabled(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "default", false: "disabled"}[enabled], func(t *testing.T) {
			fixture, server := newGiftFixture(t, `{"type":"message","content":[{"type":"text","text":"gift"}]}`, 200)
			config := map[string]any{}
			if !enabled {
				config["freeFirst"] = false
			}
			h := newHarnessConfigured(t, endpointOptions(server), config)
			account := giftAccount()
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
			if frame.Error != nil || enabled && (fixture.start.Load() != 1 || fixture.paid.Load() != 0) ||
				!enabled && (fixture.start.Load() != 0 || fixture.paid.Load() != 1) {
				t.Fatalf("free-first policy ignored: %+v", frame.Error)
			}
		})
	}
}

func TestGiftFreeFirstUnknownReplyNeverReplaysOntoPaid(t *testing.T) {
	for _, answer := range []string{`{"code":500,"msg":"unknown server failure"}`, `{"type":"message","content":null}`,
		`{"code":1005,"content":[{"type":"text","text":"partial"}],"usage":{"output_tokens":1}}`, `garbled`} {
		t.Run(answer, func(t *testing.T) {
			fixture, server := newGiftFixture(t, answer, 200)
			fixture.quota.Store(20)
			h := newHarness(t, endpointOptions(server))
			account := giftAccount()
			h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
			if fixture.start.Load() != 1 || fixture.paid.Load() != 0 || !h.accepted.Load() {
				t.Fatalf("unknown gift result reached paid fallback or lost acceptance fence: start=%d paid=%d accepted=%t",
					fixture.start.Load(), fixture.paid.Load(), h.accepted.Load())
			}
		})
	}
}

func TestGiftFreeFirstReplaysOnlyDefinitiveUnusedQuotaWithConfirmedPaidRoom(t *testing.T) {
	for _, quota := range []int64{50, 100} {
		t.Run(map[int64]string{50: "room", 100: "full"}[quota], func(t *testing.T) {
			fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, 200)
			fixture.quota.Store(quota)
			h := newHarness(t, endpointOptions(server))
			account := giftAccount()
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
			wantPaid := int32(0)
			if quota < 100 {
				wantPaid = 1
			}
			var result sdk.ExecuteResult
			if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil || fixture.start.Load() != 1 || fixture.paid.Load() != wantPaid {
				t.Fatalf("definitive quota fallback or paid-full barrier failed: %+v result=%+v", frame.Error, result)
			}
			if quota < 100 {
				if !h.accepted.Load() || result.Outcome != "completed" || result.Status != http.StatusOK {
					t.Fatalf("paid replay did not complete normally: accepted=%t result=%+v", h.accepted.Load(), result)
				}
			} else if h.accepted.Load() || result.Outcome != "not-started" || result.Refusal == nil ||
				result.Refusal.Evidence != "rejected-before-effect" || result.Refusal.Facts.Code != "1005" {
				t.Fatalf("definitive unused gift refusal emitted premature acceptance: accepted=%t result=%+v", h.accepted.Load(), result)
			}
		})
	}
}

func TestGiftSpentReplyRestsOnlyThatModelAndNeverReplaysTrial(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, 200)
	fixture.quota.Store(20)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()
	for range 2 {
		frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
		if frame.Error != nil {
			t.Fatalf("free-first paid fallback failed: %+v", frame.Error)
		}
	}
	frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
	if frame.Error == nil || frame.Error.Outcome != "not-started" || fixture.start.Load() != 1 || fixture.paid.Load() != 2 {
		t.Fatalf("model rest repeated gift or spent paid through Trial: %+v gift=%d paid=%d", frame.Error, fixture.start.Load(), fixture.paid.Load())
	}
}

func TestGiftDualUsageSeparatesTrialFromExhaustedPaidQuota(t *testing.T) {
	_, server := newGiftFixture(t, `{"type":"message","content":[]}`, 200)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()
	frame, _ := h.call(sdk.MethodProviderUsage, scope(account), sdk.UsageRequest{}, raw(account))
	var result sdk.UsageResult
	if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil {
		t.Fatalf("dual usage: %+v", frame.Error)
	}
	paidExcluded, trialOpen := false, false
	for _, window := range result.Windows {
		if window.Name == "5 hours" {
			paidExcluded = containsString(window.NotModels, "GLM-5.3-Trial") && !containsString(window.NotModels, "GLM-5.3")
		}
		if containsString(window.Models, "GLM-5.3-Trial") && window.Used == 25 && !window.Unknown {
			trialOpen = true
		}
	}
	if !paidExcluded || !trialOpen {
		t.Fatalf("paid quota blocks gift or gift quota became unknown: %+v", result.Windows)
	}
}

func TestGiftUsagePreservesAsideBucketScope(t *testing.T) {
	for _, test := range []struct {
		name      string
		account   Credentials
		config    map[string]any
		models    []string
		available string
	}{
		{name: "start", account: fixtureCredentials("start"), config: map[string]any{}, models: []string{"glm-5.3"},
			available: "glm-limited-preview"},
		{name: "dual", account: giftAccount(), config: map[string]any{}, models: []string{"GLM-5.3-Trial", "GLM-5.3"},
			available: "glm-limited-preview-Trial"},
		{name: "dual_paid_first", account: giftAccount(), config: map[string]any{"freeFirst": false},
			models: []string{"GLM-5.3-Trial"}, available: "glm-limited-preview-Trial"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, server := newGiftFixture(t, `{"type":"message","content":[]}`, 200)
			fixture.reserve.Store(true)
			harness := newHarnessConfigured(t, endpointOptions(server), test.config)
			frame, _ := harness.call(sdk.MethodProviderUsage, scope(test.account), sdk.UsageRequest{}, raw(test.account))
			var result sdk.UsageResult
			if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil {
				t.Fatalf("usage: %+v", frame.Error)
			}
			reserve, other := false, false
			for _, window := range result.Windows {
				if window.Name == "Reserve · Start Plan" {
					reserve = true
					if !window.Aside || window.Used != 100 || !slices.Equal(window.Models, test.models) {
						t.Fatalf("reserve usage = %+v, want an aside at 100%% scoped to %v", window, test.models)
					}
				}
				other = other || !window.Aside && window.Used == 25 && containsString(window.Models, test.available)
			}
			if !reserve || !other {
				t.Fatalf("reserve or ordinary neighboring model missing from usage: %+v", result.Windows)
			}
		})
	}
}

func TestGiftFallbackKeepsUnsettledPrincipalDebt(t *testing.T) {
	for _, debt := range []string{"none", "claim", "reset"} {
		t.Run(debt, func(t *testing.T) {
			fixture, server := newGiftFixture(t, `{"code":1005}`, 200)
			fixture.quota.Store(20)
			path := filepath.Join(t.TempDir(), "controller")
			account := giftAccount()
			store, err := controller.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			err = store.Locked(t.Context(), controller.Principal(server.URL, account.UserID), func(transaction *controller.Transaction) error {
				switch debt {
				case "claim":
					transaction.Journal.Claims["unresolved"] = controller.Claim{Plan: "unresolved", Operation: "claim",
						Reference: "reference", State: "unknown", Generation: 1}
				case "reset":
					transaction.Journal.Reset[scope(account).Account] = controller.Reset{Pending: &controller.ResetClaim{
						Key: "reset", Window: "FIVE_HOUR", Operation: "reset", Generation: 1}}
				}
				return transaction.Save()
			})
			if err != nil {
				t.Fatal(err)
			}
			h := newHarnessConfigured(t, endpointOptions(server), moduleConfig{DataDir: path})
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
			want := int32(0)
			if debt == "none" {
				want = 1
			}
			if frame.Error != nil || fixture.start.Load() != 1 || fixture.paid.Load() != want {
				t.Fatalf("gift fallback bypassed financial debt or blocked settled principal: %+v paid=%d", frame.Error, fixture.paid.Load())
			}
		})
	}
}

func TestGiftFreeFirstDefinitive1113RefusesBeforeAcceptanceWithoutPaidRoom(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			fixture, server := newGiftFixture(t, `{"code":"1113","msg":"no resource package"}`, status)
			fixture.quota.Store(100)
			h := newHarness(t, endpointOptions(server))
			account := giftAccount()
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
			var result sdk.ExecuteResult
			if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil ||
				fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
				result.Outcome != "not-started" || result.Refusal == nil ||
				result.Refusal.Evidence != "rejected-before-effect" || result.Refusal.Facts.Code != "1113" {
				t.Fatalf("definitive 1113 refusal blocked sibling or lost refusal facts: err=%+v accepted=%t start=%d paid=%d result=%+v",
					frame.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), result)
			}
		})
	}
}

func TestGiftRestedFallbackHandoffsWhilePaidExhaustedAndRecoversOnReset(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
	fixture.quota.Store(100)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()
	usageFrame, _ := h.call(sdk.MethodProviderUsage, scope(account), sdk.UsageRequest{}, raw(account))
	if usageFrame.Error != nil {
		t.Fatalf("usage read failed: %+v", usageFrame.Error)
	}
	first, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var firstResult sdk.ExecuteResult
	if first.Error != nil || json.Unmarshal(first.Result, &firstResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		firstResult.Outcome != "not-started" || firstResult.Refusal == nil || firstResult.Refusal.Facts.Code != "1005" {
		t.Fatalf("first gift refusal failed pre-acceptance contract: err=%+v accepted=%t result=%+v", first.Error, h.accepted.Load(), firstResult)
	}
	second, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var secondResult sdk.ExecuteResult
	if second.Error != nil || json.Unmarshal(second.Result, &secondResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		secondResult.Outcome != "not-started" || secondResult.Refusal == nil ||
		secondResult.Refusal.Facts.Phase != "admission" || secondResult.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("rested gift bypassed exhausted paid observation: err=%+v accepted=%t start=%d paid=%d result=%+v",
			second.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), secondResult)
	}
	fixture.quota.Store(20)
	third, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var thirdResult sdk.ExecuteResult
	if third.Error != nil || json.Unmarshal(third.Result, &thirdResult) != nil ||
		fixture.paid.Load() != 1 || !h.accepted.Load() || thirdResult.Outcome != "completed" || thirdResult.Status != http.StatusOK {
		t.Fatalf("recovered paid quota did not resume paid dispatch: err=%+v accepted=%t paid=%d result=%+v",
			third.Error, h.accepted.Load(), fixture.paid.Load(), thirdResult)
	}
}

func TestGiftStaleUsageReadCannotOverwriteNewerPaidExhaustion(t *testing.T) {
	var startCalls, paidCalls, quotaCalls atomic.Int32
	staleStarted := make(chan struct{})
	releaseStale := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseStale) })
	defer release()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Date", fixtureNow.Format(http.TimeFormat))
		switch request.URL.Path {
		case "/api/v1/client/configs":
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{
				"configs": map[string]string{"builtin_provider_config_json": server.URL + "/public"},
			}})
		case "/public":
			config := modelConfigFixture()
			providers := config["config"].(map[string]any)["providerConfigRules"].(map[string]any)
			providers["providerRules"] = append(providers["providerRules"].([]any),
				map[string]any{"providerId": "account:zai-start-plan", "config": map[string]any{"builtinModelIds": []string{"GLM-5.3"}}})
			json.NewEncoder(writer).Encode(config)
		case "/api/biz/subscription/list":
			io.WriteString(writer, `{"code":200,"data":[{"status":"VALID","inCurrentPeriod":true,"productName":"GLM Coding Pro"}]}`)
		case "/api/v1/zcode-plan/billing/balance":
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{
				"plans": []any{map[string]any{"plan_id": "grant", "user_plan_id": "owned", "status": "active",
					"ends_at": fixtureNow.Add(time.Hour).Unix()}},
				"balances": []any{map[string]any{"plan_id": "grant", "user_plan_id": "owned", "total_units": 100,
					"remaining_units": 75, "capabilities": []string{"model:glm-5.3"}}},
			}})
		case "/quota/zai":
			callNo := quotaCalls.Add(1)
			used := 100
			if callNo == 1 {
				close(staleStarted)
				select {
				case <-releaseStale:
				case <-request.Context().Done():
					return
				}
				used = 20
			}
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{
				"limits": []any{map[string]any{"type": "TOKENS_LIMIT", "unit": 3, "number": 5, "percentage": used}},
			}})
		case "/start":
			startCalls.Add(1)
			io.WriteString(writer, `{"code":1005,"msg":"exceed quota limit"}`)
		case "/zai":
			paidCalls.Add(1)
			io.WriteString(writer, `{"type":"message","content":[{"type":"text","text":"paid"}]}`)
		default:
			t.Errorf("unexpected stale-race fixture %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()
	h.conn.SetDeadline(time.Now().Add(10 * time.Second))

	usageScope := scope(account)
	usageScope.Plugin, usageScope.Operation = ProviderID, "stale-usage-1"
	if err := h.send(sdk.Frame{Kind: sdk.KindCall, ID: usageScope.Operation, Method: sdk.MethodProviderUsage,
		Scope: usageScope, Auth: raw(account), Params: raw(sdk.UsageRequest{})}); err != nil {
		t.Fatal(err)
	}

	var proxyFrame sdk.Frame
	if err := h.read.Decode(&proxyFrame); err != nil {
		t.Fatal(err)
	}
	var proxy sdk.NetworkProxyRequest
	if proxyFrame.Kind != sdk.KindHostCall || proxyFrame.Method != sdk.MethodNetworkProxy ||
		proxyFrame.Scope != usageScope || proxyFrame.Parent != usageScope.Operation || len(proxyFrame.Auth) != 0 ||
		json.Unmarshal(proxyFrame.Params, &proxy) != nil || proxy.URL != server.URL+"/quota/zai" {
		t.Fatalf("unexpected first Usage callback: kind=%s method=%s parent=%s", proxyFrame.Kind, proxyFrame.Method, proxyFrame.Parent)
	}
	if err := h.send(sdk.Frame{Kind: sdk.KindHostResult, ID: proxyFrame.ID, Parent: proxyFrame.Parent,
		Result: raw(sdk.NetworkProxyResult{})}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-staleStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the older quota read did not reach the fixture")
	}

	newer, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var newerResult sdk.ExecuteResult
	if newer.Error != nil || json.Unmarshal(newer.Result, &newerResult) != nil ||
		newerResult.Outcome != "not-started" || newerResult.Refusal == nil || newerResult.Refusal.Facts.Code != "1005" ||
		h.accepted.Load() || startCalls.Load() != 1 || quotaCalls.Load() != 2 || paidCalls.Load() != 0 {
		t.Fatalf("newer gift refusal failed: err=%+v result=%+v start=%d quota=%d paid=%d",
			newer.Error, newerResult, startCalls.Load(), quotaCalls.Load(), paidCalls.Load())
	}
	release()
	h.conn.SetDeadline(time.Now().Add(10 * time.Second))
	stale, _ := h.readCall(usageScope)
	var usage sdk.UsageResult
	if stale.Error != nil || json.Unmarshal(stale.Result, &usage) != nil ||
		!slices.ContainsFunc(usage.Windows, func(window sdk.UsageWindow) bool { return !window.Aside && window.Used == 20 }) {
		t.Fatalf("older Usage did not return its stale 20 percent reading: err=%+v usage=%+v", stale.Error, usage)
	}

	after, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var afterResult sdk.ExecuteResult
	if after.Error != nil || json.Unmarshal(after.Result, &afterResult) != nil ||
		startCalls.Load() != 1 || paidCalls.Load() != 0 || h.accepted.Load() ||
		afterResult.Outcome != "not-started" || afterResult.Refusal == nil ||
		afterResult.Refusal.Facts.Phase != "admission" || afterResult.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("stale usage read overwrote newer paid exhaustion: err=%+v accepted=%t start=%d paid=%d result=%+v",
			after.Error, h.accepted.Load(), startCalls.Load(), paidCalls.Load(), afterResult)
	}
}

func TestGiftPaidOnlyModelUnaffectedByTransientQuotaError(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"type":"message","content":[{"type":"text","text":"start"}]}`, http.StatusOK)
	fixture.allow52.Store(true)
	fixture.quotaErr.Store(http.StatusInternalServerError)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()
	usageFrame, _ := h.call(sdk.MethodProviderUsage, scope(account), sdk.UsageRequest{}, raw(account))
	if usageFrame.Error == nil {
		t.Fatal("expected transient quota 500 error from usage read")
	}
	frame, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.2"), raw(account))
	var result sdk.ExecuteResult
	if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil ||
		fixture.start.Load() != 0 || fixture.paid.Load() != 1 || !h.accepted.Load() ||
		result.Outcome != "completed" || result.Status != http.StatusOK {
		t.Fatalf("transient quota error blocked unrelated paid-only GLM-5.2: err=%+v accepted=%t start=%d paid=%d result=%+v",
			frame.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), result)
	}
}

func TestGiftRestedAfterTrialMissingObservationChecksLivePaidQuota(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
	fixture.quota.Store(100)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()

	trial, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
	var trialResult sdk.ExecuteResult
	if trial.Error != nil || json.Unmarshal(trial.Result, &trialResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		trialResult.Outcome != "not-started" || trialResult.Refusal == nil || trialResult.Refusal.Facts.Code != "1005" {
		t.Fatalf("trial gift exhaustion did not rest cleanly: err=%+v accepted=%t start=%d paid=%d result=%+v",
			trial.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), trialResult)
	}

	bare, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var bareResult sdk.ExecuteResult
	if bare.Error != nil || json.Unmarshal(bare.Result, &bareResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		bareResult.Outcome != "not-started" || bareResult.Refusal == nil ||
		bareResult.Refusal.Facts.Phase != "admission" || bareResult.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("rested bare model bypassed live paid check without prior observation: err=%+v accepted=%t start=%d paid=%d result=%+v",
			bare.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), bareResult)
	}

	fixture.quota.Store(20)
	recovered, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var recoveredResult sdk.ExecuteResult
	if recovered.Error != nil || json.Unmarshal(recovered.Result, &recoveredResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 1 || !h.accepted.Load() ||
		recoveredResult.Outcome != "completed" || recoveredResult.Status != http.StatusOK {
		t.Fatalf("rested bare model did not resume paid dispatch once paid quota recovered: err=%+v accepted=%t start=%d paid=%d result=%+v",
			recovered.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), recoveredResult)
	}
}

func TestGiftRestExpiryDoesNotRevokePaidQuotaCheck(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
	fixture.quota.Store(100)
	options := endpointOptions(server)
	var advance, selected atomic.Bool
	options.Now = func() time.Time {
		if selected.Load() {
			return fixtureNow.Add(time.Minute)
		}
		// Cross the rest deadline immediately after the planner sees the rest.
		if advance.Load() {
			pc, _, _, _ := runtime.Caller(1)
			if caller := runtime.FuncForPC(pc); caller != nil && strings.HasSuffix(caller.Name(), ".giftRested") {
				selected.Store(true)
				return fixtureNow.Add(time.Minute - time.Nanosecond)
			}
		}
		return fixtureNow
	}
	h := newHarness(t, options)
	account := giftAccount()
	trial, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
	var result sdk.ExecuteResult
	if trial.Error != nil || json.Unmarshal(trial.Result, &result) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || result.Refusal == nil || result.Refusal.Facts.Code != "1005" {
		t.Fatalf("could not rest the trial model: err=%+v result=%+v", trial.Error, result)
	}

	advance.Store(true)
	bare, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	result = sdk.ExecuteResult{}
	if bare.Error != nil || json.Unmarshal(bare.Result, &result) != nil ||
		!selected.Load() || fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		result.Outcome != "not-started" || result.Refusal == nil ||
		result.Refusal.Facts.Phase != "admission" || result.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("rest expiry bypassed paid quota: err=%+v start=%d paid=%d result=%+v",
			bare.Error, fixture.start.Load(), fixture.paid.Load(), result)
	}
}

func TestGiftRestedAcrossSessionMarginChecksLivePaidQuota(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
	fixture.quota.Store(100)
	fixture.allow52.Store(true)
	var clock atomic.Int64
	clock.Store(fixtureNow.UnixNano())
	options := endpointOptions(server)
	options.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	h := newHarness(t, options)
	account := giftAccount()
	account.SessionExpiresAt = fixtureNow.Add(35 * time.Second).UnixMilli()

	trial, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
	var result sdk.ExecuteResult
	if trial.Error != nil || json.Unmarshal(trial.Result, &result) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		result.Outcome != "not-started" || result.Refusal == nil || result.Refusal.Facts.Code != "1005" {
		t.Fatalf("could not rest the trial model before session margin: err=%+v accepted=%t start=%d paid=%d result=%+v",
			trial.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), result)
	}

	// Advance into the 30-second gift-session margin while the 60-second gift rest is still active.
	clock.Store(fixtureNow.Add(10 * time.Second).UnixNano())
	bare, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	result = sdk.ExecuteResult{}
	if bare.Error != nil || json.Unmarshal(bare.Result, &result) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		result.Outcome != "not-started" || result.Refusal == nil ||
		result.Refusal.Facts.Phase != "admission" || result.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("session margin bypassed paid quota for rested gift: err=%+v accepted=%t start=%d paid=%d result=%+v",
			bare.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), result)
	}

	// Unrelated paid models on the same expired-margin session stay unaffected even if quota reads fail.
	fixture.quotaErr.Store(http.StatusInternalServerError)
	paidOnly, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.2"), raw(account))
	result = sdk.ExecuteResult{}
	if paidOnly.Error != nil || json.Unmarshal(paidOnly.Result, &result) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 1 || !h.accepted.Load() ||
		result.Outcome != "completed" || result.Status != http.StatusOK {
		t.Fatalf("rested gift inside session margin blocked unrelated paid model: err=%+v accepted=%t start=%d paid=%d result=%+v",
			paidOnly.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), result)
	}

	// Ordinary bare paid dispatch with no active gift rest inside the session margin skips paid fallback checks.
	ordinaryFixture, ordinaryServer := newGiftFixture(t, "", http.StatusOK)
	ordinaryFixture.quotaErr.Store(http.StatusInternalServerError)
	ordinaryHarness := newHarness(t, endpointOptions(ordinaryServer))
	ordinaryAccount := giftAccount()
	ordinaryAccount.SessionExpiresAt = fixtureNow.Add(25 * time.Second).UnixMilli()
	ordinary, _ := ordinaryHarness.call(sdk.MethodProviderExecute, scope(ordinaryAccount), giftRequest("GLM-5.3"), raw(ordinaryAccount))
	result = sdk.ExecuteResult{}
	if ordinary.Error != nil || json.Unmarshal(ordinary.Result, &result) != nil ||
		ordinaryFixture.start.Load() != 0 || ordinaryFixture.paid.Load() != 1 || !ordinaryHarness.accepted.Load() ||
		result.Outcome != "completed" || result.Status != http.StatusOK {
		t.Fatalf("ordinary no-rest paid model inside session margin was blocked: err=%+v accepted=%t start=%d paid=%d result=%+v",
			ordinary.Error, ordinaryHarness.accepted.Load(), ordinaryFixture.start.Load(), ordinaryFixture.paid.Load(), result)
	}
}

func TestGiftRestedAfterGenerationChangeChecksLivePaidQuota(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
	fixture.quota.Store(100)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()

	firstScope := scope(account)
	first, _ := h.call(sdk.MethodProviderExecute, firstScope, giftRequest("GLM-5.3"), raw(account))
	var firstResult sdk.ExecuteResult
	if first.Error != nil || json.Unmarshal(first.Result, &firstResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		firstResult.Outcome != "not-started" || firstResult.Refusal == nil || firstResult.Refusal.Facts.Code != "1005" {
		t.Fatalf("first gift refusal failed: err=%+v accepted=%t start=%d paid=%d result=%+v",
			first.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), firstResult)
	}

	nextScope := scope(account)
	nextScope.Generation++
	second, _ := h.call(sdk.MethodProviderExecute, nextScope, giftRequest("GLM-5.3"), raw(account))
	var secondResult sdk.ExecuteResult
	if second.Error != nil || json.Unmarshal(second.Result, &secondResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		secondResult.Outcome != "not-started" || secondResult.Refusal == nil ||
		secondResult.Refusal.Facts.Phase != "admission" || secondResult.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("generation change bypassed live paid admission while gift rested: err=%+v accepted=%t start=%d paid=%d result=%+v",
			second.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), secondResult)
	}
}

func TestGiftRestedStalePositiveAndUnsettledJournalCannotBypassLivePaidAdmission(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resetAt   int64
		nextQuota int64
		debt      string
	}{
		{name: "stale_positive_with_future_reset", resetAt: fixtureNow.Add(time.Hour).UnixMilli(), nextQuota: 100},
		{name: "stale_positive_without_reset", resetAt: 0, nextQuota: 100},
		{name: "unsettled_claim", resetAt: fixtureNow.Add(time.Hour).UnixMilli(), nextQuota: 20, debt: "claim"},
		{name: "unsettled_reset", resetAt: fixtureNow.Add(time.Hour).UnixMilli(), nextQuota: 20, debt: "reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
			fixture.quota.Store(20)
			fixture.quotaReset.Store(tc.resetAt)
			account := giftAccount()

			cfg := moduleConfig{}
			var store *controller.Store
			if tc.debt != "" {
				path := filepath.Join(t.TempDir(), "controller")
				var err error
				store, err = controller.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				cfg.DataDir = path
			}

			h := newHarnessConfigured(t, endpointOptions(server), cfg)
			usageFrame, _ := h.call(sdk.MethodProviderUsage, scope(account), sdk.UsageRequest{}, raw(account))
			var usage sdk.UsageResult
			if usageFrame.Error != nil || json.Unmarshal(usageFrame.Result, &usage) != nil ||
				!slices.ContainsFunc(usage.Windows, func(window sdk.UsageWindow) bool { return !window.Aside && window.Used == 20 }) {
				t.Fatalf("initial positive usage observation failed: err=%+v usage=%+v", usageFrame.Error, usage)
			}

			fixture.quota.Store(tc.nextQuota)
			if store != nil {
				err := store.Locked(t.Context(), controller.Principal(server.URL, account.UserID), func(transaction *controller.Transaction) error {
					switch tc.debt {
					case "claim":
						transaction.Journal.Claims["unresolved"] = controller.Claim{Plan: "unresolved", Operation: "claim",
							Reference: "reference", State: "unknown", Generation: 1}
					case "reset":
						transaction.Journal.Reset[scope(account).Account] = controller.Reset{Pending: &controller.ResetClaim{
							Key: "reset", Window: "FIVE_HOUR", Operation: "reset", Generation: 1}}
					}
					return transaction.Save()
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			trial, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
			var trialResult sdk.ExecuteResult
			if trial.Error != nil || json.Unmarshal(trial.Result, &trialResult) != nil ||
				fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
				trialResult.Outcome != "not-started" || trialResult.Refusal == nil || trialResult.Refusal.Facts.Code != "1005" {
				t.Fatalf("trial gift exhaustion did not rest cleanly: err=%+v accepted=%t start=%d paid=%d result=%+v",
					trial.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), trialResult)
			}

			bare, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
			var bareResult sdk.ExecuteResult
			if bare.Error != nil || json.Unmarshal(bare.Result, &bareResult) != nil ||
				fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
				bareResult.Outcome != "not-started" || bareResult.Refusal == nil ||
				bareResult.Refusal.Facts.Phase != "admission" || bareResult.Refusal.Evidence != "rejected-before-effect" {
				t.Fatalf("stale positive usage admitted rested paid dispatch (%s): err=%+v accepted=%t start=%d paid=%d result=%+v",
					tc.name, bare.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), bareResult)
			}
		})
	}
}

func TestGiftRestedTransientQuotaErrorHandsOffWithoutBlockingPaidOnlyModel(t *testing.T) {
	fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
	fixture.allow52.Store(true)
	fixture.quota.Store(20)
	h := newHarness(t, endpointOptions(server))
	account := giftAccount()

	trial, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3-Trial"), raw(account))
	var trialResult sdk.ExecuteResult
	if trial.Error != nil || json.Unmarshal(trial.Result, &trialResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		trialResult.Outcome != "not-started" || trialResult.Refusal == nil || trialResult.Refusal.Facts.Code != "1005" {
		t.Fatalf("trial gift exhaustion did not rest cleanly: err=%+v accepted=%t start=%d paid=%d result=%+v",
			trial.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), trialResult)
	}

	fixture.quotaErr.Store(http.StatusInternalServerError)
	bare, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.3"), raw(account))
	var bareResult sdk.ExecuteResult
	if bare.Error != nil || json.Unmarshal(bare.Result, &bareResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 || h.accepted.Load() ||
		bareResult.Outcome != "not-started" || bareResult.Refusal == nil ||
		bareResult.Refusal.Facts.Phase != "admission" || bareResult.Refusal.Evidence != "rejected-before-effect" {
		t.Fatalf("rested bare model did not hand off on quota 500: err=%+v accepted=%t start=%d paid=%d result=%+v",
			bare.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), bareResult)
	}

	paidOnly, _ := h.call(sdk.MethodProviderExecute, scope(account), giftRequest("GLM-5.2"), raw(account))
	var paidOnlyResult sdk.ExecuteResult
	if paidOnly.Error != nil || json.Unmarshal(paidOnly.Result, &paidOnlyResult) != nil ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 1 || !h.accepted.Load() ||
		paidOnlyResult.Outcome != "completed" || paidOnlyResult.Status != http.StatusOK {
		t.Fatalf("rested GLM-5.3 quota 500 blocked unrelated paid-only GLM-5.2: err=%+v accepted=%t start=%d paid=%d result=%+v",
			paidOnly.Error, h.accepted.Load(), fixture.start.Load(), fixture.paid.Load(), paidOnlyResult)
	}
}
