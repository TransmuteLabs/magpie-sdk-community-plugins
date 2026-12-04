package codearts

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

type testDoer func(*http.Request) (*http.Response, error)

func (fn testDoer) Do(req *http.Request) (*http.Response, error) { return fn(req) }

func makeResponse(status int, body, contentType string, extra http.Header) *http.Response {
	hdr := http.Header{"Content-Type": {contentType}}
	for k, v := range extra {
		hdr[k] = append([]string(nil), v...)
	}
	return &http.Response{
		StatusCode: status,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func makeJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func sampleSTSCred(t *testing.T, station string) CodeArtsCredential {
	t.Helper()
	jwk, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey: %v", err)
	}
	stsTok := makeJWT(map[string]any{
		"user_profile": map[string]any{
			"user_id":   "hw-user-42",
			"user_name": "alice",
			"domain_id": "dom-42",
		},
	})
	return CodeArtsCredential{
		AccessKeyID:       "AKIAEXAMPLE123",
		SecretAccessKey:   "SECRETEXAMPLE456",
		SecurityToken:     stsTok,
		RefreshToken:      "refresh-tok-1",
		CodeVerifier:      "verifier-42",
		SessionID:         "sess-42",
		DPoPPrivateKeyJWK: &jwk,
		Station:           station,
		DomainID:          "dom-42",
		UserID:            "hw-user-42",
		UserName:          "alice",
		ExpiresAt:         time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC).Format(time.RFC3339),
	}
}

func sampleOACred(t *testing.T) CodeArtsCredential {
	t.Helper()
	cred := sampleSTSCred(t, "mainland")
	cred.ProjectID = "proj-sw-2"
	cred.ModelAppKey = "oa-app-key-1"
	cred.ModelAppSecret = "oa-app-secret-1"
	cred.MaaSBaseURL = "https://maas.test"
	return cred
}

type storedEntry struct {
	version int
	body    json.RawMessage
}

type sharedStateStore struct {
	mu      sync.Mutex
	entries map[string]storedEntry
}

func newSharedStateStore() *sharedStateStore {
	return &sharedStateStore{entries: map[string]storedEntry{}}
}

func (s *sharedStateStore) get(key string) (storedEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ent, ok := s.entries[key]
	if ok {
		ent.body = append(json.RawMessage(nil), ent.body...)
	}
	return ent, ok
}

func (s *sharedStateStore) cas(req sdk.StateCASRequest) sdk.StateCASResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	ent := s.entries[req.Key]
	expected := fmt.Sprint(ent.version)
	if req.Version == "" || req.Version == expected {
		ent.version++
		ent.body = append(json.RawMessage(nil), req.Value...)
		s.entries[req.Key] = ent
		return sdk.StateCASResult{Swapped: true, Version: fmt.Sprint(ent.version)}
	}
	return sdk.StateCASResult{Swapped: false, Version: expected}
}

func (s *sharedStateStore) applyUsageCAS(t *testing.T, req *sdk.StateCASRequest) {
	t.Helper()
	if req == nil {
		t.Fatal("expected non-nil UsageResult.StateCAS")
	}
	if req.Key != paidDownshiftStateKey {
		t.Fatalf("unexpected StateCAS key %q", req.Key)
	}
	if res := s.cas(*req); !res.Swapped {
		t.Fatalf("shared StateCAS version mismatch: expected %q, current %q", req.Version, res.Version)
	}
}

type testHarness struct {
	t            *testing.T
	conn         net.Conn
	enc          *json.Encoder
	dec          *json.Decoder
	seq          int
	mu           sync.Mutex
	state        map[string]storedEntry
	store        *sharedStateStore
	replaced     []json.RawMessage
	events       []sdk.Frame
	onHostCall   func(method string)
	failStateGet func(key string) *sdk.Error
}

func rawJSON(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	if raw, ok := v.(json.RawMessage); ok {
		return raw
	}
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

func newTestHarness(t *testing.T, mod sdk.Module) *testHarness {
	t.Helper()
	if err := mod.Validate(); err != nil {
		t.Fatalf("module validation failed: %v", err)
	}
	host, worker := net.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- sdk.Serve(ctx, worker, worker, mod) }()
	fixture := &testHarness{
		t:     t,
		conn:  host,
		enc:   json.NewEncoder(host),
		dec:   json.NewDecoder(host),
		state: map[string]storedEntry{},
	}
	t.Cleanup(func() {
		cancel()
		host.Close()
		worker.Close()
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Error("CodeArts SDK fixture did not stop")
		}
	})
	frame, _ := fixture.invoke(sdk.MethodComponentConfigure, sdk.Scope{}, sdk.ComponentConfigureRequest{
		Component: sdk.PrimaryComponent,
		Instance:  "codearts-test",
		Config:    sdk.ConfigSnapshot{Version: "1", Values: json.RawMessage(`{}`)},
	}, nil)
	if frame.Error != nil {
		t.Fatalf("configure failed: %v", frame.Error)
	}
	return fixture
}

func newTestHarnessWithStore(t *testing.T, mod sdk.Module, store *sharedStateStore) *testHarness {
	t.Helper()
	fixture := newTestHarness(t, mod)
	fixture.mu.Lock()
	fixture.store = store
	fixture.mu.Unlock()
	return fixture
}

func (fixture *testHarness) invoke(method string, scope sdk.Scope, params any, cred *CodeArtsCredential) (sdk.Frame, []byte) {
	fixture.t.Helper()
	fixture.seq++
	id := fmt.Sprintf("call-%d", fixture.seq)
	scope.Plugin = ModuleID
	scope.Operation = id
	req := sdk.Frame{Kind: "call", ID: id, Method: method, Scope: scope, Params: rawJSON(params)}
	if cred != nil {
		req.Auth = rawJSON(cred)
	}
	fixture.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := fixture.enc.Encode(req); err != nil {
		fixture.t.Fatal(err)
	}
	var data []byte
	for {
		var frame sdk.Frame
		if err := fixture.dec.Decode(&frame); err != nil {
			fixture.t.Fatalf("decode during %s: %v", method, err)
		}
		switch frame.Kind {
		case sdk.KindEvent:
			fixture.mu.Lock()
			fixture.events = append(fixture.events, frame)
			fixture.mu.Unlock()
			if frame.Event == "data" {
				var chunk []byte
				if json.Unmarshal(frame.Data, &chunk) == nil {
					data = append(data, chunk...)
				}
			}
			if err := fixture.enc.Encode(sdk.Frame{Kind: sdk.KindAck, ID: id, Seq: frame.Seq}); err != nil {
				fixture.t.Fatal(err)
			}
		case sdk.KindHostCall:
			fixture.mu.Lock()
			hook := fixture.onHostCall
			fixture.mu.Unlock()
			if hook != nil {
				hook(frame.Method)
			}
			resFrame := sdk.Frame{Kind: sdk.KindHostResult, ID: frame.ID, Parent: id}
			switch frame.Method {
			case sdk.MethodStateGet:
				var getReq sdk.StateGetRequest
				_ = json.Unmarshal(frame.Params, &getReq)
				fixture.mu.Lock()
				failFn := fixture.failStateGet
				store := fixture.store
				var ent storedEntry
				var ok bool
				if store == nil {
					ent, ok = fixture.state[getReq.Key]
				}
				fixture.mu.Unlock()
				if failFn != nil {
					if err := failFn(getReq.Key); err != nil {
						resFrame.Error = err
						break
					}
				}
				if store != nil {
					ent, ok = store.get(getReq.Key)
				}
				if ok {
					resFrame.Result = rawJSON(sdk.StateValue{Found: true, Version: fmt.Sprint(ent.version), Value: ent.body})
				} else {
					resFrame.Result = rawJSON(sdk.StateValue{Found: false, Version: "0"})
				}
			case sdk.MethodStateCAS:
				var casReq sdk.StateCASRequest
				_ = json.Unmarshal(frame.Params, &casReq)
				fixture.mu.Lock()
				store := fixture.store
				if store == nil {
					ent := fixture.state[casReq.Key]
					expected := fmt.Sprint(ent.version)
					if casReq.Version == "" || casReq.Version == expected {
						ent.version++
						ent.body = append(json.RawMessage(nil), casReq.Value...)
						fixture.state[casReq.Key] = ent
						resFrame.Result = rawJSON(sdk.StateCASResult{Swapped: true, Version: fmt.Sprint(ent.version)})
					} else {
						resFrame.Result = rawJSON(sdk.StateCASResult{Swapped: false, Version: expected})
					}
				}
				fixture.mu.Unlock()
				if store != nil {
					resFrame.Result = rawJSON(store.cas(casReq))
				}
			case sdk.MethodAccountReplace:
				var repReq sdk.AccountReplaceRequest
				_ = json.Unmarshal(frame.Params, &repReq)
				fixture.mu.Lock()
				fixture.replaced = append(fixture.replaced, append(json.RawMessage(nil), repReq.Credentials...))
				fixture.mu.Unlock()
				resFrame.Result = rawJSON(sdk.AccountReplaceResult{Generation: 2})
			case sdk.MethodNetworkProxy:
				resFrame.Result = rawJSON(sdk.NetworkProxyResult{})
			default:
				resFrame.Error = &sdk.Error{Code: "unsupported", Message: "unexpected host call " + frame.Method}
			}
			if err := fixture.enc.Encode(resFrame); err != nil {
				fixture.t.Fatal(err)
			}
		case sdk.KindResult:
			return frame, data
		default:
			fixture.t.Fatalf("unexpected frame kind %q", frame.Kind)
		}
	}
}

func testEndpoints() Endpoints {
	return Endpoints{
		Stations: map[string]Station{
			"mainland": {
				ID:      "mainland",
				Snap:    "https://snap.test",
				OpenGW:  "https://opengw.test",
				Console: "https://console.test",
				Portal:  "https://portal.test",
				Locale:  "zh-cn",
			},
			"international": {
				ID:      "international",
				Snap:    "https://snap-intl.test",
				OpenGW:  "",
				Console: "https://console-intl.test",
				Portal:  "https://portal-intl.test",
				Locale:  "en-us",
				Login:   "https://login-intl.test",
			},
		},
		STSToken:           "https://sts.test/v1/oauth2/tokens",
		IAMHost:            "https://iam.test",
		OAClawBase:         "https://claw.test",
		OASubscriptionBase: "https://oa-sub.test",
		OAMaaSBase:         "https://maas.test",
	}
}

func TestSignersAndDPoP(t *testing.T) {
	stamp := "20261124T080000Z"
	body := []byte(`{"model":"deepseek-v4-flash-0731","messages":[]}`)
	signed, err := SignRequestHuawei("AK1", "SK1", "TOK1", http.MethodPost,
		"https://snap.test/api/v2/chat/completions?b=2&a=1", body, map[string]string{"maas_type": "benefit"}, stamp)
	if err != nil {
		t.Fatalf("SignRequestHuawei: %v", err)
	}
	auth := signed["Authorization"]
	if !strings.HasPrefix(auth, "SDK-HMAC-SHA256 Access=AK1,SignedHeaders=") || !strings.Contains(auth, "maas_type") {
		t.Fatalf("unexpected Huawei Authorization header: %s", auth)
	}
	if signed["x-sdk-date"] != stamp || signed["x-security-token"] != "TOK1" || signed["maas_type"] != "benefit" {
		t.Fatalf("missing expected Huawei headers: %+v", signed)
	}

	v11, err := SignOfficeAceV11("https://oa-sub.test/v1/subscription?x=1", "AK1", "SK1", "TOK1", "proj-1", http.MethodGet, nil, stamp)
	if err != nil {
		t.Fatalf("SignOfficeAceV11: %v", err)
	}
	if !strings.HasPrefix(v11["Authorization"], "V11-HMAC-SHA256 Credential=AK1/20261124/cn-southwest-2/apic, SignedHeaders=") {
		t.Fatalf("unexpected V11 Authorization header: %s", v11["Authorization"])
	}
	if v11["X-Project-ID"] != "proj-1" || v11["x-subscription-type"] != "v2" {
		t.Fatalf("unexpected V11 headers: %+v", v11)
	}

	pkce, err := GeneratePKCE()
	if err != nil || len(pkce.Verifier) < 40 || pkce.Challenge == "" {
		t.Fatalf("bad PKCE: %+v err=%v", pkce, err)
	}
	jwk, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey: %v", err)
	}
	jws, err := SignDPoPJWS(jwk, http.MethodPost, "https://sts.test/v1/oauth2/tokens", time.Unix(1795500000, 0))
	if err != nil {
		t.Fatalf("SignDPoPJWS: %v", err)
	}
	parts := strings.Split(jws, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWS parts, got %d", len(parts))
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("expected 64-byte raw ES256 signature, got len=%d err=%v", len(sigBytes), err)
	}
	priv, _, err := parseDPoPPrivateKey(jwk)
	if err != nil {
		t.Fatalf("parseDPoPPrivateKey: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])
	if !ecdsa.Verify(&priv.PublicKey, digest[:], r, s) {
		t.Fatal("DPoP ES256 signature failed verification")
	}
}

func TestChatPrepToolShorteningAndSSEFold(t *testing.T) {
	longTool := "mcp__very_long_namespace_prefix__some_extremely_verbose_tool_function_name_exceeding_64_chars"
	raw := map[string]any{
		"model":            "codearts/deepseek-v4-pro-0813",
		"stream":           false,
		"reasoning_effort": "high",
		"stop":             []any{"A", "B", "C", "D", "E"},
		"messages": []any{
			map[string]any{"role": "user", "content": "run tool"},
		},
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":       longTool,
					"parameters": map[string]any{"type": "object"},
				},
			},
		},
	}
	prep := PrepareChatBody(raw, true, "mainland")
	if prep == nil {
		t.Fatal("PrepareChatBody returned nil")
	}
	if !prep.Fold {
		t.Fatal("expected stream:false to enable SSE fold")
	}
	if prep.Body["stream"] != true {
		t.Fatalf("expected outbound stream=true, got %v", prep.Body["stream"])
	}
	if len(prep.Names) != 1 {
		t.Fatalf("expected 1 shortened tool name mapping, got %+v", prep.Names)
	}
	var shortName string
	for k, v := range prep.Names {
		shortName = k
		if len(k) > 64 || v != longTool {
			t.Fatalf("bad shortened tool name %q -> %q", k, v)
		}
	}
	if _, exists := prep.Body["stop"]; exists {
		t.Fatalf("mainland should strip stop, got %#v", prep.Body["stop"])
	}
	prepIntl := PrepareChatBody(map[string]any{
		"model":    "codearts/deepseek-v4-pro-0813",
		"stop":     []any{"A", "B"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, true, "international")
	if stopIntl, ok := prepIntl.Body["stop"].([]string); !ok || len(stopIntl) != 2 {
		t.Fatalf("international should preserve stop strings, got %#v", prepIntl.Body["stop"])
	}
	sse := strings.Join([]string{
		fmt.Sprintf(`data: {"id":"cmpl-1","model":"deepseek-v4-pro-0813","choices":[{"index":0,"delta":{"reasoning_content":"plan","tool_calls":[{"index":0,"id":"tc1","type":"function","function":{"name":%q,"arguments":"{\"a\":"}}]}}]}`, shortName),
		`data: {"id":"cmpl-1","model":"deepseek-v4-pro-0813","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
		`data: [DONE]`,
		``,
	}, "\n")
	events := ParseSSEEvents(sse)
	comp := CompletionFromChunks(events, prep.Names)
	choices, _ := comp["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("expected 1 choice, got %#v", comp)
	}
	choice0, _ := choices[0].(map[string]any)
	msg, _ := choice0["message"].(map[string]any)
	if msg["reasoning_content"] != "plan" {
		t.Fatalf("expected reasoning_content=plan, got %#v", msg)
	}
	tcs, _ := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("expected 1 tool call, got %#v", msg["tool_calls"])
	}
	tc0, _ := tcs[0].(map[string]any)
	fnObj, _ := tc0["function"].(map[string]any)
	if fnObj["name"] != longTool || fnObj["arguments"] != `{"a":1}` {
		t.Fatalf("restored tool call mismatch: %#v", fnObj)
	}
}

func TestContentRefusalHeadUsesErrorFields(t *testing.T) {
	const code = "InferHub.ModelArts.81011.403"
	for _, tc := range []struct {
		name string
		body string
		done bool
		want string
	}{
		{"success JSON before EOF", `{"choices":[{"message":{"role":"assistant","content":"` + code + `"}}]}` + "\n", false, ""},
		{"SSE comment before content", ": diagnostic mentions " + code + "\n\n", false, ""},
		{"SSE nested error", `data: {"error":{"message":"` + code + `"}}` + "\n\n", false, code},
		{"JSON message error", `{"error_msg":"` + code + `"}`, true, code},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyHead(tc.body, tc.done); got != tc.want {
				t.Fatalf("classified head as %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSavedSignInAndRefresh(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	var stsCalls atomic.Int32
	var clawCalls atomic.Int32
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       func() time.Time { return now },
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasPrefix(req.URL.String(), "https://sts.test/v1/oauth2/tokens"):
					stsCalls.Add(1)
					if req.Header.Get("DPoP") == "" {
						t.Errorf("expected DPoP header on STS token refresh")
					}
					raw, _ := io.ReadAll(req.Body)
					if strings.Contains(string(raw), "dead-refresh") {
						return makeResponse(400, `{"error":"invalid_grant","error_description":"refresh token expired"}`, "application/json", nil), nil
					}
					return makeResponse(200, `{"credentials":{"access_key_id":"AK-NEW","secret_access_key":"SK-NEW","security_token":"TOK-NEW","expiration":"2026-11-25T12:00:00Z"},"refresh_token":"refresh-tok-2"}`, "application/json", nil), nil
				case strings.HasPrefix(req.URL.String(), "https://claw.test"+OAPermissionPath):
					clawCalls.Add(1)
					return makeResponse(200, `{"model_auth_info":{"app_key":"oa-k2","app_secret":"oa-s2","base_url":"https://maas.test"}}`, "application/json", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	savedBytes, _ := json.Marshal(cred)

	startFrame, _ := fx.invoke(sdk.MethodAuthStart, sdk.Scope{Provider: CodeArtsProvider}, sdk.AuthStartRequest{
		Method: sdk.SavedSignInMethod,
		Input:  rawJSON(map[string]string{"record": string(savedBytes)}),
	}, nil)
	if startFrame.Error != nil {
		t.Fatalf("saved-signin start failed: %v", startFrame.Error)
	}
	var startRes sdk.AuthStartResult
	_ = json.Unmarshal(startFrame.Result, &startRes)

	finFrame, _ := fx.invoke(sdk.MethodAuthFinish, sdk.Scope{Provider: CodeArtsProvider}, sdk.AuthFinishRequest{
		Continuation: startRes.Continuation,
	}, nil)
	if finFrame.Error != nil {
		t.Fatalf("saved-signin finish failed: %v", finFrame.Error)
	}
	var finRes sdk.AuthResult
	_ = json.Unmarshal(finFrame.Result, &finRes)
	if finRes.Pending || finRes.ID != "hw-user-42" {
		t.Fatalf("unexpected finish result: %+v", finRes)
	}

	refFrame, _ := fx.invoke(sdk.MethodAuthRefresh, sdk.Scope{Provider: CodeArtsProvider}, sdk.AuthRefreshRequest{
		Credentials: finRes.Credentials,
	}, nil)
	if refFrame.Error != nil {
		t.Fatalf("codearts refresh failed: %v", refFrame.Error)
	}
	var refRes sdk.AuthResult
	_ = json.Unmarshal(refFrame.Result, &refRes)
	var refreshed CodeArtsCredential
	_ = json.Unmarshal(refRes.Credentials, &refreshed)
	if refreshed.AccessKeyID != "AK-NEW" || refreshed.RefreshToken != "refresh-tok-2" || stsCalls.Load() != 1 {
		t.Fatalf("unexpected refreshed cred: %+v stsCalls=%d", refreshed, stsCalls.Load())
	}

	dead := cred
	dead.RefreshToken = "dead-refresh"
	deadFrame, _ := fx.invoke(sdk.MethodAuthRefresh, sdk.Scope{Provider: CodeArtsProvider}, sdk.AuthRefreshRequest{
		Credentials: rawJSON(dead),
	}, nil)
	if deadFrame.Error == nil || deadFrame.Error.Code != "unauthenticated" {
		t.Fatalf("expected unauthenticated on dead refresh token, got %+v", deadFrame.Error)
	}

	oaCred := sampleOACred(t)
	oaRefFrame, _ := fx.invoke(sdk.MethodAuthRefresh, sdk.Scope{Provider: OfficeAceProvider}, sdk.AuthRefreshRequest{
		Credentials: rawJSON(oaCred),
	}, nil)
	if oaRefFrame.Error != nil {
		t.Fatalf("officeace refresh failed: %v", oaRefFrame.Error)
	}
	var oaRefRes sdk.AuthResult
	_ = json.Unmarshal(oaRefFrame.Result, &oaRefRes)
	var oaNext CodeArtsCredential
	_ = json.Unmarshal(oaRefRes.Credentials, &oaNext)
	if oaNext.ModelAppKey != "oa-k2" || oaNext.ModelAppSecret != "oa-s2" || clawCalls.Load() != 1 {
		t.Fatalf("unexpected refreshed officeace cred: %+v clawCalls=%d", oaNext, clawCalls.Load())
	}
}

func TestCodeArtsBenefitIsolationC33(t *testing.T) {
	now := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
	var (
		mu                sync.Mutex
		balanceFail       bool
		balanceUsed       int64 = 100
		balanceLimit      int64 = 1000
		refuseBenefitCode string
		chatCalls         []string
	)
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       func() time.Time { return now },
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				switch {
				case strings.Contains(u, "/api/v1/gateway/config"):
					return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"benefit-only-model","model_name":"Benefit Only"}]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/benefit/claim"):
					return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/model/builtin"):
					return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"paid-only-model","model_name":"Paid Only"}]}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/agents"):
					return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
				case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
					return makeResponse(200, `{"code":0,"data":{"package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800},{"name":"usageBasicPackageCredit","package_credit_amount":500,"package_credit_remain":400}]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/user/tokens/balance"):
					mu.Lock()
					fail := balanceFail
					used := balanceUsed
					lim := balanceLimit
					mu.Unlock()
					if fail {
						return makeResponse(502, `bad gateway`, "text/plain", nil), nil
					}
					return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_tokens_used":%d,"daily_token_limit":%d}}`, used, lim), "application/json", nil), nil
				case strings.Contains(u, "/api/v2/chat/completions"):
					maasType := req.Header.Get("maas_type")
					mu.Lock()
					chatCalls = append(chatCalls, maasType)
					refCode := refuseBenefitCode
					mu.Unlock()
					if maasType == "benefit" && refCode != "" {
						return makeResponse(200, fmt.Sprintf("data: {\"error_code\":%q,\"error_msg\":\"no benefit\"}\n\n", refCode), "text/event-stream", nil), nil
					}
					return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-1", Generation: 1}

	// 1. Models discovery lists regular models + :benefit aliases.
	mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred)
	if mFrame.Error != nil {
		t.Fatalf("models failed: %v", mFrame.Error)
	}
	var mRes sdk.ModelsResult
	_ = json.Unmarshal(mFrame.Result, &mRes)
	var ids []string
	aliasFree := false
	for _, m := range mRes.Models {
		ids = append(ids, m.ID)
		if m.ID == "deepseek-v4-flash-0731:benefit" {
			aliasFree = m.Free
		}
	}
	if !slices.Contains(ids, "deepseek-v4-flash-0731:benefit") || !slices.Contains(ids, "benefit-only-model:benefit") || !aliasFree {
		t.Fatalf("expected free :benefit aliases in models: %+v", ids)
	}

	// 2. Usage reads fresh balance and scopes windows cleanly (notModels on credits, models on 免费额度).
	uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "17"}, &cred)
	if uFrame.Error != nil {
		t.Fatalf("usage failed: %v", uFrame.Error)
	}
	var uRes sdk.UsageResult
	_ = json.Unmarshal(uFrame.Result, &uRes)
	if uRes.Revision != "17" {
		t.Fatalf("CodeArts did not acknowledge usage revision 17: %q", uRes.Revision)
	}
	var foundCredit, foundBenefit bool
	for _, w := range uRes.Windows {
		if w.Name == "总积分" {
			foundCredit = true
			if !slices.Contains(w.NotModels, "deepseek-v4-flash-0731:benefit") {
				t.Fatalf("credit window missing alias in NotModels: %+v", w)
			}
		}
		if w.Name == BenefitWindowLabel {
			foundBenefit = true
			if w.Used != 10 || !slices.Contains(w.Models, "deepseek-v4-flash-0731:benefit") || strings.HasPrefix(w.Display, "上次已知：") {
				t.Fatalf("unexpected fresh benefit window: %+v", w)
			}
		}
	}
	if !foundCredit || !foundBenefit {
		t.Fatalf("missing credit or benefit window: %+v", uRes.Windows)
	}

	// 3. :benefit alias sends signed maas_type=benefit when fresh & under 100%.
	execReq := func(model string) (sdk.Frame, []byte) {
		body := rawJSON(map[string]any{
			"model":    model,
			"stream":   true,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    model,
			Body:     body,
		}, &cred)
	}
	eFrame, _ := execReq("deepseek-v4-flash-0731:benefit")
	if eFrame.Error != nil {
		t.Fatalf("benefit execute failed: %v", eFrame.Error)
	}
	var eRes sdk.ExecuteResult
	_ = json.Unmarshal(eFrame.Result, &eRes)
	if eRes.Status != 200 || len(chatCalls) != 1 || chatCalls[0] != "benefit" {
		t.Fatalf("expected single signed benefit POST, status=%d calls=%v", eRes.Status, chatCalls)
	}

	// 4. Stale same-day balance preservation: failing balance keeps previous window with 上次已知：
	// and blocks :benefit alias before any upstream POST or accepted event.
	mu.Lock()
	balanceFail = true
	chatCalls = nil
	mu.Unlock()
	uFrame2, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{}, &cred)
	var uRes2 sdk.UsageResult
	_ = json.Unmarshal(uFrame2.Result, &uRes2)
	staleSeen := false
	for _, w := range uRes2.Windows {
		if w.Name == BenefitWindowLabel && strings.HasPrefix(w.Display, "上次已知：") {
			staleSeen = true
		}
	}
	if !staleSeen {
		t.Fatalf("expected stale benefit window prefixed with 上次已知：, got %+v", uRes2.Windows)
	}
	firstEvent := len(fx.events)
	eFrameStale, staleOutput := execReq("deepseek-v4-flash-0731:benefit")
	var eResStale sdk.ExecuteResult
	_ = json.Unmarshal(eFrameStale.Result, &eResStale)
	if eResStale.Outcome != "not-started" || eResStale.Status != http.StatusTooManyRequests ||
		eResStale.Refusal == nil || eResStale.Refusal.Facts.Phase != "admission" || len(staleOutput) != 0 ||
		len(fx.events) != firstEvent || len(chatCalls) != 0 {
		t.Fatalf("stale balance completed inference instead of handing off locally: status=%d outcome=%q refusal=%v POSTs=%v bytes=%d",
			eResStale.Status, eResStale.Outcome, eResStale.Refusal, chatCalls, len(staleOutput))
	}

	// 5. Refresh balance back to fresh, then verify upstream InferHub.4004.200 on :benefit alias
	// returns 404 with ZERO paid retry (only 1 POST with maas_type=benefit).
	mu.Lock()
	balanceFail = false
	balanceUsed = 200
	refuseBenefitCode = "InferHub.4004.200"
	chatCalls = nil
	mu.Unlock()
	_, _ = fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{}, &cred)
	eFrameRefuse, _ := execReq("deepseek-v4-flash-0731:benefit")
	var eResRefuse sdk.ExecuteResult
	_ = json.Unmarshal(eFrameRefuse.Result, &eResRefuse)
	if eResRefuse.Status != 404 || !slices.Equal(chatCalls, []string{"benefit"}) {
		t.Fatalf(":benefit refusal must NOT retry paid; status=%d calls=%v", eResRefuse.Status, chatCalls)
	}

	// 6. Auto (non-alias) request on regular model whose alias was refused skips benefit and uses paid directly.
	mu.Lock()
	chatCalls = nil
	mu.Unlock()
	eFrameAuto, _ := execReq("deepseek-v4-flash-0731")
	var eResAuto sdk.ExecuteResult
	_ = json.Unmarshal(eFrameAuto.Result, &eResAuto)
	if eResAuto.Status != 200 || !slices.Equal(chatCalls, []string{""}) {
		t.Fatalf("expected auto request on regular model to route without benefit header, status=%d calls=%v", eResAuto.Status, chatCalls)
	}

	// 7. When daily balance is 100% exhausted:
	// - benefit-only model (not in regular) hands off with zero POSTs.
	// - regular model auto request succeeds without maas_type=benefit.
	mu.Lock()
	balanceUsed = 1000
	refuseBenefitCode = ""
	chatCalls = nil
	mu.Unlock()
	_, _ = fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{}, &cred)
	eFrameBenOnly, exhaustedOutput := execReq("benefit-only-model")
	var eResBenOnly sdk.ExecuteResult
	_ = json.Unmarshal(eFrameBenOnly.Result, &eResBenOnly)
	if eResBenOnly.Outcome != "not-started" || eResBenOnly.Status != http.StatusTooManyRequests ||
		eResBenOnly.Refusal == nil || eResBenOnly.Refusal.Facts.Phase != "admission" || len(exhaustedOutput) != 0 || len(chatCalls) != 0 {
		t.Fatalf("exhausted benefit-only model did not hand off locally: status=%d outcome=%q refusal=%v POSTs=%v bytes=%d",
			eResBenOnly.Status, eResBenOnly.Outcome, eResBenOnly.Refusal, chatCalls, len(exhaustedOutput))
	}
	eFrameReg, _ := execReq("deepseek-v4-flash-0731")
	var eResReg sdk.ExecuteResult
	_ = json.Unmarshal(eFrameReg.Result, &eResReg)
	if eResReg.Status != 200 || !slices.Equal(chatCalls, []string{""}) {
		t.Fatalf("exhausted regular model should proceed paid, status=%d calls=%v", eResReg.Status, chatCalls)
	}
}

func TestCodeArtsExecuteErrorsRefreshAndFolding(t *testing.T) {
	now := time.Date(2026, 11, 24, 4, 0, 0, 0, time.UTC)
	var mode atomic.Int32
	var attempt atomic.Int32
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       func() time.Time { return now },
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				if strings.HasPrefix(req.URL.String(), "https://sts.test/v1/oauth2/tokens") {
					return makeResponse(200, `{"credentials":{"access_key_id":"AK-REF","secret_access_key":"SK-REF","security_token":"TOK-REF","expiration":"2026-11-25T12:00:00Z"},"refresh_token":"ref-2"}`, "application/json", nil), nil
				}
				switch mode.Load() {
				case 1:
					return makeResponse(429, `queued`, "text/plain", http.Header{
						"Queue-Status": {"queued"},
						"Retry-After":  {"7"},
					}), nil
				case 2:
					return makeResponse(200, "data: {\"error_code\":\"TM.00001041\",\"error_msg\":\"session limit\"}\n\n", "text/event-stream", nil), nil
				case 4:
					attempt.Add(1)
					return makeResponse(403, `{"error_code":"InferHub.ModelArts.81011.403","error_msg":"request content refused"}`, "application/json", nil), nil
				case 5:
					attempt.Add(1)
					return makeResponse(403, `{"error_msg":"InferHub.ModelArts.81011.403"}`, "application/json", nil), nil
				case 6:
					attempt.Add(1)
					return makeResponse(200, "data: {\"error_msg\":\"InferHub.ModelArts.81011.403\"}\n\n", "text/event-stream", nil), nil
				case 3:
					n := attempt.Add(1)
					if n == 1 {
						return makeResponse(401, `{"error_code":"APIG.0301","error_msg":"expired"}`, "application/json", nil), nil
					}
					if !strings.Contains(req.Header.Get("Authorization"), "Access=AK-REF") {
						t.Errorf("expected refreshed AK on retry, got %s", req.Header.Get("Authorization"))
					}
					raw, _ := io.ReadAll(req.Body)
					if !bytes.Contains(raw, []byte(`"const":9007199254740993`)) {
						t.Errorf("attempt %d lost tool schema precision: %s", n, raw)
					}
					for _, field := range []string{"max_tokens", "max_completion_tokens"} {
						if !bytes.Contains(raw, []byte(fmt.Sprintf(`"%s":%d`, field, MaxOutputTokens))) {
							t.Errorf("attempt %d did not cap %s: %s", n, field, raw)
						}
					}
					if n == 2 && bytes.Contains(raw, []byte(`"thinking"`)) {
						return makeResponse(400, `{"error":"unsupported field thinking"}`, "application/json", nil), nil
					}
					return makeResponse(200, "data: {\"id\":\"c2\",\"created\":9007199254740993,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3.0,\"completion_tokens\":4,\"total_tokens\":7}}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
				default:
					return makeResponse(500, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-2", Generation: 1}
	callExec := func(stream bool) (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    "deepseek-v4-pro-0813",
			Body: rawJSON(map[string]any{
				"model":                 "deepseek-v4-pro-0813",
				"stream":                stream,
				"max_tokens":            MaxOutputTokens + 1,
				"max_completion_tokens": json.Number("1e999999999999999999999"),
				"tools":                 json.RawMessage(`[{"type":"function","function":{"name":"run","parameters":{"const":9007199254740993}}}]`),
				"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
			}),
		}, &cred)
	}

	mode.Store(1)
	fQueued, _ := callExec(true)
	var rQueued sdk.ExecuteResult
	_ = json.Unmarshal(fQueued.Result, &rQueued)
	if rQueued.Outcome != "not-started" || rQueued.Refusal == nil || rQueued.Refusal.Facts.Status != 503 || rQueued.Refusal.Facts.RetryAfterMS == nil || *rQueued.Refusal.Facts.RetryAfterMS != 7000 {
		t.Fatalf("expected queued 503 refusal with 7000ms retry, got %+v", rQueued)
	}

	mode.Store(2)
	fLimit, _ := callExec(true)
	var rLimit sdk.ExecuteResult
	_ = json.Unmarshal(fLimit.Result, &rLimit)
	if rLimit.Outcome != "not-started" || rLimit.Refusal == nil || rLimit.Refusal.Facts.Code != SessionLimitError {
		t.Fatalf("expected TM.00001041 refusal, got %+v", rLimit)
	}

	for _, tc := range []struct {
		name string
		mode int32
	}{
		{"structured HTTP refusal", 4},
		{"message-only HTTP refusal", 5},
		{"message-only SSE refusal", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode.Store(tc.mode)
			for _, streaming := range []bool{false, true} {
				attempt.Store(0)
				frame, body := callExec(streaming)
				var refusal sdk.ExecuteResult
				if frame.Error != nil || json.Unmarshal(frame.Result, &refusal) != nil || refusal.Status != 400 ||
					refusal.Headers.Get("X-Magpie-Sign-In") != "kept" ||
					!bytes.Contains(body, []byte(`"code":"content_filter"`)) || !bytes.Contains(body, []byte(`"type":"content_filter"`)) ||
					!bytes.Contains(body, []byte(`InferHub.ModelArts.81011.403`)) || len(fx.replaced) != 0 || attempt.Load() != 1 {
					t.Fatalf("stream=%v: content refusal changed sign-in or response: %+v %v %s", streaming, refusal, frame.Error, body)
				}
			}
		})
	}
	attempt.Store(0)

	mode.Store(3)
	fFold, dataFold := callExec(false)
	if fFold.Error != nil {
		t.Fatalf("refresh+thinking retry fold failed: %v", fFold.Error)
	}
	if !bytes.Contains(dataFold, []byte(`"created":9007199254740993`)) {
		t.Errorf("SSE fold lost created precision: %s", dataFold)
	}
	var rFold sdk.ExecuteResult
	_ = json.Unmarshal(fFold.Result, &rFold)
	if rFold.Usage == nil || rFold.Usage.InputTokens != 3 || rFold.Usage.OutputTokens != 4 {
		t.Errorf("folded usage counters changed: %+v", rFold.Usage)
	}
	if rFold.Status != 200 || !strings.Contains(string(dataFold), `"content":"done"`) || len(fx.replaced) != 1 {
		t.Fatalf("expected folded 200 + account replace, status=%d replaced=%d body=%s", rFold.Status, len(fx.replaced), string(dataFold))
	}
}

func TestCodeArtsDailyCheckinAndRecovery(t *testing.T) {
	now := time.Date(2026, 11, 24, 5, 0, 0, 0, time.UTC)
	var (
		mu          sync.Mutex
		claimable   = true
		status      = "AVAILABLE"
		failConfirm = true
	)
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       func() time.Time { return now },
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(u, "/v1/ops/delivery"):
					return makeResponse(200, fmt.Sprintf(`{"code":"0000","data":[{"campaignId":"camp-1","campaignType":"USER_LOGIN","campaignName":"每日登录领取积分","claimable":%v,"status":%q,"benefitAmount":100}]}`, claimable, status), "application/json", nil), nil
				case strings.Contains(u, "/v1/ops/claim"):
					claimable = false
					status = "CLAIMED"
					return makeResponse(200, `{"code":"0000","data":{"id":"ben-1","benefitAmount":100}}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/ops/confirm"):
					if failConfirm {
						failConfirm = false
						return makeResponse(500, `{"error_msg":"confirm transient"}`, "application/json", nil), nil
					}
					status = "CONFIRMED"
					return makeResponse(200, `{"code":"0000"}`, "application/json", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-checkin", Generation: 1}

	// First checkin claims, fails confirm, persists unconfirmed claim via StateCAS.
	checkinCall := func() sdk.Frame {
		fr, _ := fx.invoke(sdk.MethodModuleCall, scope, sdk.ModuleCallRequest{
			Action: "account.checkin",
			Input:  rawJSON(sdk.AccountCheckinRequest{Day: "2026-11-24"}),
		}, &cred)
		return fr
	}
	f1 := checkinCall()
	if f1.Error != nil {
		t.Fatalf("checkin 1 error: %v", f1.Error)
	}
	var r1 sdk.AccountCheckinResult
	_ = json.Unmarshal(f1.Result, &r1)
	if r1.Outcome != "failed" {
		t.Fatalf("expected failed outcome when confirm fails, got %+v", r1)
	}
	if len(fx.state) != 1 {
		t.Fatalf("expected unconfirmed claim saved in host state, got %+v", fx.state)
	}

	// Second checkin recovers unconfirmed claim and confirms it cleanly.
	f2 := checkinCall()
	var r2 sdk.AccountCheckinResult
	_ = json.Unmarshal(f2.Result, &r2)
	if r2.Outcome != "claimed" || !strings.Contains(r2.Message, "100") {
		t.Fatalf("expected recovered claimed outcome with 100 credits, got %+v", r2)
	}

	// Third checkin sees CONFIRMED and returns done.
	f3 := checkinCall()
	var r3 sdk.AccountCheckinResult
	_ = json.Unmarshal(f3.Result, &r3)
	if r3.Outcome != "done" {
		t.Fatalf("expected done outcome on third checkin, got %+v", r3)
	}
}

func TestOfficeAceEndToEnd(t *testing.T) {
	now := time.Date(2026, 11, 24, 6, 0, 0, 0, time.UTC)
	var chatCalls atomic.Int32
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       func() time.Time { return now },
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				switch {
				case strings.HasPrefix(u, "https://maas.test"+OAModelsPath):
					return makeResponse(200, `{"data":[{"id":"deepseek-v3.2"},{"id":"glm-5"},{"id":"deepseek-v4-pro"}]}`, "application/json", nil), nil
				case strings.HasPrefix(u, "https://oa-sub.test"+OATokenRatesPath):
					if !strings.HasPrefix(req.Header.Get("Authorization"), "V11-HMAC-SHA256 ") {
						t.Errorf("expected V11 auth on token rates, got %s", req.Header.Get("Authorization"))
					}
					return makeResponse(200, `{"models":[{"model_name":"deepseek-v3.2","cost_coefficient":1.5},{"model_name":"glm-5","cost_coefficient":2.0},{"model_name":"deepseek-v4-pro","cost_coefficient":1.0}]}`, "application/json", nil), nil
				case strings.HasPrefix(u, "https://maas.test"+OAChatPath):
					n := chatCalls.Add(1)
					if n == 1 {
						return makeResponse(401, `{"error":"invalid basic auth"}`, "application/json", nil), nil
					}
					raw, _ := io.ReadAll(req.Body)
					if !bytes.Contains(raw, []byte(`"const":9007199254740993`)) {
						t.Errorf("OfficeAce model rewrite lost tool schema precision: %s", raw)
					}
					if strings.Contains(string(raw), "officeace/") {
						t.Errorf("expected officeace/ prefix stripped, got %s", string(raw))
					}
					return makeResponse(200, `{"id":"oa-1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, "application/json", nil), nil
				case strings.HasPrefix(u, "https://sts.test/v1/oauth2/tokens"):
					return makeResponse(200, `{"credentials":{"access_key_id":"AK-OA2","secret_access_key":"SK-OA2","security_token":"TOK-OA2","expiration":"2026-11-25T12:00:00Z"},"refresh_token":"ref-oa2"}`, "application/json", nil), nil
				case strings.HasPrefix(u, "https://claw.test"+OAPermissionPath):
					return makeResponse(200, `{"model_auth_info":{"app_key":"oa-key-2","app_secret":"oa-sec-2","base_url":"https://maas.test"}}`, "application/json", nil), nil
				case strings.HasPrefix(u, "https://oa-sub.test"+OASubscriptionPath) && !strings.Contains(u, "bonus"):
					return makeResponse(200, `{"skus":[{"sku_code":"pro.monthly","sku_name":"Pro","expired_time":"2026-12-24T00:00:00Z","quotas":[{"sku_attr_code":"officeace_points","sku_value":1000,"current_value":250}]}],"bonus_skus":[{"points":100,"current_value":20,"expired_time":"2026-12-01T00:00:00Z"}]}`, "application/json", nil), nil
				case strings.HasPrefix(u, "https://oa-sub.test"+OABonusClaimPath):
					return makeResponse(200, `{"bonus_skus":[{"activity_name":"每日签到","points":50}]}`, "application/json", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleOACred(t)
	scope := sdk.Scope{Provider: OfficeAceProvider, Account: "oa-1", Generation: 1}

	mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred)
	if mFrame.Error != nil {
		t.Fatalf("officeace models failed: %v", mFrame.Error)
	}
	var mRes sdk.ModelsResult
	_ = json.Unmarshal(mFrame.Result, &mRes)
	var ids []string
	for _, m := range mRes.Models {
		ids = append(ids, m.ID)
	}
	if !slices.Contains(ids, "deepseek-v3.2") || !slices.Contains(ids, "glm-5") {
		t.Fatalf("expected live officeace models, got %v", ids)
	}
	if slices.Contains(ids, "deepseek-v4-pro") {
		t.Fatalf("unavailable OA model should have been filtered out: %v", ids)
	}

	eFrame, data := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "officeace/deepseek-v3.2",
		Body:     json.RawMessage(`{"model":"officeace/deepseek-v3.2","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"run","parameters":{"const":9007199254740993}}}]}`),
	}, &cred)
	if eFrame.Error != nil {
		t.Fatalf("officeace execute failed: %v", eFrame.Error)
	}
	var eRes sdk.ExecuteResult
	_ = json.Unmarshal(eFrame.Result, &eRes)
	if eRes.Status != 200 || chatCalls.Load() != 2 || len(fx.replaced) != 1 || !strings.Contains(string(data), `"hi"`) {
		t.Fatalf("expected OA 401 refresh+retry success: status=%d calls=%d replaced=%d body=%s", eRes.Status, chatCalls.Load(), len(fx.replaced), string(data))
	}

	uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "18"}, &cred)
	if uFrame.Error != nil {
		t.Fatalf("officeace usage failed: %v", uFrame.Error)
	}
	var uRes sdk.UsageResult
	_ = json.Unmarshal(uFrame.Result, &uRes)
	if uRes.Revision != "18" {
		t.Fatalf("OfficeAce did not acknowledge usage revision 18: %q", uRes.Revision)
	}
	if len(uRes.Windows) < 2 {
		t.Fatalf("expected OA usage windows + aggregate, got %+v", uRes.Windows)
	}

	cFrame, _ := fx.invoke(sdk.MethodModuleCall, scope, sdk.ModuleCallRequest{
		Action: "account.checkin",
		Input:  rawJSON(sdk.AccountCheckinRequest{Day: "2026-11-24"}),
	}, &cred)
	if cFrame.Error != nil {
		t.Fatalf("officeace checkin failed: %v", cFrame.Error)
	}
	var cRes sdk.AccountCheckinResult
	_ = json.Unmarshal(cFrame.Result, &cRes)
	if cRes.Outcome != "claimed" || cRes.Credit == nil || *cRes.Credit != 50 {
		t.Fatalf("expected OA checkin claimed, got %+v", cRes)
	}
}

func applyUsageStateCAS(t *testing.T, fx *testHarness, req *sdk.StateCASRequest) {
	t.Helper()
	if req == nil {
		t.Fatal("expected non-nil UsageResult.StateCAS")
	}
	if req.Key != paidDownshiftStateKey {
		t.Fatalf("unexpected StateCAS key %q", req.Key)
	}
	fx.mu.Lock()
	defer fx.mu.Unlock()
	ent := fx.state[req.Key]
	expected := fmt.Sprint(ent.version)
	if req.Version != "" && req.Version != expected {
		t.Fatalf("StateCAS version mismatch: got %q want %q", req.Version, expected)
	}
	ent.version++
	ent.body = append(json.RawMessage(nil), req.Value...)
	fx.state[req.Key] = ent
}

func findUsageWindow(windows []sdk.UsageWindow, name string) (sdk.UsageWindow, bool) {
	for _, w := range windows {
		if w.Name == name {
			return w, true
		}
	}
	return sdk.UsageWindow{}, false
}

func assertAdmissionHandoff(t *testing.T, label string, eFrame sdk.Frame, out []byte, chatCalls []string) {
	t.Helper()
	if eFrame.Error != nil {
		t.Fatalf("%s: unexpected RPC error %v", label, eFrame.Error)
	}
	var eRes sdk.ExecuteResult
	if err := json.Unmarshal(eFrame.Result, &eRes); err != nil {
		t.Fatalf("%s: unmarshal execute result: %v", label, err)
	}
	if eRes.Outcome != "not-started" || eRes.Status != http.StatusTooManyRequests ||
		eRes.Refusal == nil || eRes.Refusal.Facts.Phase != "admission" || len(out) != 0 || len(chatCalls) != 0 {
		t.Fatalf("%s: expected admission handoff with 0 POSTs, got status=%d outcome=%q refusal=%+v bytes=%d calls=%v",
			label, eRes.Status, eRes.Outcome, eRes.Refusal, len(out), chatCalls)
	}
}

func TestCodeArtsPaidAdmissionAndCapDistinctionC33(t *testing.T) {
	var (
		mu           sync.Mutex
		now          = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
		statsBody    = `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`
		balanceUsed  = int64(1000)
		balanceLimit = int64(1000)
		chatCalls    []string
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       nowFn,
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				switch {
				case strings.Contains(u, "/api/v1/gateway/config"):
					return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/benefit/claim"):
					return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/model/builtin"):
					return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"paid-only-model","model_name":"Paid Only"}]}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/agents"):
					return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
				case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
					mu.Lock()
					body := statsBody
					mu.Unlock()
					return makeResponse(200, body, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/user/tokens/balance"):
					mu.Lock()
					used := balanceUsed
					lim := balanceLimit
					mu.Unlock()
					return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_tokens_used":%d,"daily_token_limit":%d}}`, used, lim), "application/json", nil), nil
				case strings.Contains(u, "/api/v2/chat/completions"):
					mu.Lock()
					chatCalls = append(chatCalls, req.Header.Get("maas_type"))
					mu.Unlock()
					return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-paid-gate", Generation: 1}

	readUsage := func(rev string) sdk.UsageResult {
		t.Helper()
		uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: rev}, &cred)
		if uFrame.Error != nil {
			t.Fatalf("usage rev=%s failed: %v", rev, uFrame.Error)
		}
		var uRes sdk.UsageResult
		if err := json.Unmarshal(uFrame.Result, &uRes); err != nil {
			t.Fatalf("unmarshal usage rev=%s: %v", rev, err)
		}
		return uRes
	}
	execAuto := func() (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    "deepseek-v4-flash-0731",
			Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
	}
	takeCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), chatCalls...)
		chatCalls = nil
		return out
	}

	mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred)
	if mFrame.Error != nil {
		t.Fatalf("models failed: %v", mFrame.Error)
	}

	// 1. Free-only, aside-only, 100%-exhausted, and expired dated credit windows
	// must not downshift, must keep bare models inside 免费额度.Models, and must fail closed.
	// Confirmed 100%-exhausted paid windows publish an empty-model durable denial when no record exists.
	blockedCases := []struct {
		name            string
		body            string
		expectDenialCAS bool
	}{
		{
			name: "zero-credit",
			body: `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`,
		},
		{
			name: "aside-only-subpackage",
			body: `{"code":0,"data":{"package":{"name":"Basic"},"metrics":[{"name":"usageBasicPackageCredit","package_credit_amount":500,"package_credit_remain":400}]}}`,
		},
		{
			name:            "exhausted-total-credit-no-end-date",
			body:            `{"code":0,"data":{"package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`,
			expectDenialCAS: true,
		},
		{
			name: "expired-dated-credit",
			body: `{"code":0,"data":{"end_date":"2026-11-24T02:59:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`,
		},
	}
	for idx, tc := range blockedCases {
		mu.Lock()
		statsBody = tc.body
		balanceUsed = 1000
		chatCalls = nil
		mu.Unlock()
		uRes := readUsage(fmt.Sprintf("%d", idx+1))
		if tc.expectDenialCAS {
			if uRes.ReadDeferred || uRes.StateCAS == nil || uRes.StateCAS.Key != paidDownshiftStateKey || uRes.StateCAS.Version != "0" {
				t.Fatalf("%s: expected empty-model denial StateCAS at version 0, got %+v", tc.name, uRes)
			}
			var denied paidDownshiftRecord
			if err := json.Unmarshal(uRes.StateCAS.Value, &denied); err != nil {
				t.Fatalf("%s: unmarshal denial StateCAS: %v", tc.name, err)
			}
			if denied.Day != "2026-11-24" || denied.PaidResetsAt != nil || len(denied.RegularModels) != 0 {
				t.Fatalf("%s: unexpected denial payload: %+v", tc.name, denied)
			}
		} else if uRes.StateCAS != nil {
			t.Fatalf("%s: expected nil StateCAS without admitted paid window, got %+v", tc.name, uRes.StateCAS)
		}
		bw, ok := findUsageWindow(uRes.Windows, BenefitWindowLabel)
		if !ok || !slices.Contains(bw.Models, "deepseek-v4-flash-0731") || !slices.Contains(bw.Models, "deepseek-v4-flash-0731:benefit") {
			t.Fatalf("%s: expected bare and :benefit models to stay in 免费额度, got %+v", tc.name, uRes.Windows)
		}
		eFrame, out := execAuto()
		assertAdmissionHandoff(t, tc.name, eFrame, out, takeCalls())
	}

	// 2. Distinguish plugin paid availability (Used < 100) from host named cap (e.g. 70%):
	// at 总积分=80% (<100%) and 免费额度=100%, plugin still omits bare from 免费额度 so the
	// host evaluates the 70% named cap on 总积分 rather than mislabeling bare under 免费额度.
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":200}]}}`
	balanceUsed = 1000
	chatCalls = nil
	mu.Unlock()
	uRes80 := readUsage("10")
	applyUsageStateCAS(t, fx, uRes80.StateCAS)
	cw80, okCW := findUsageWindow(uRes80.Windows, creditMetricLabels[totalCreditMetric])
	bw80, okBW := findUsageWindow(uRes80.Windows, BenefitWindowLabel)
	if !okCW || cw80.Aside || cw80.Used != 80 || !slices.Contains(cw80.NotModels, "deepseek-v4-flash-0731:benefit") || slices.Contains(cw80.NotModels, "deepseek-v4-flash-0731") {
		t.Fatalf("expected active 总积分 at 80%% covering bare and excluding :benefit, got %+v", cw80)
	}
	if !okBW || slices.Contains(bw80.Models, "deepseek-v4-flash-0731") || !slices.Contains(bw80.Models, "deepseek-v4-flash-0731:benefit") {
		t.Fatalf("expected bare omitted from 免费额度 while :benefit remains, got %+v", bw80)
	}

	// 3. When 总积分 drops to 20% (below host cap), bare executes on the paid lane.
	// An unchanged end_date skips redundant StateCAS; tightening end_date updates paid_resets_at.
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	balanceUsed = 1000
	chatCalls = nil
	mu.Unlock()
	uResSameExpiry := readUsage("11")
	if uResSameExpiry.StateCAS != nil {
		t.Fatalf("expected already-latched model with unchanged expiry to skip redundant StateCAS, got %+v", uResSameExpiry.StateCAS)
	}
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-11-24T03:10:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	mu.Unlock()
	uRes20 := readUsage("12")
	applyUsageStateCAS(t, fx, uRes20.StateCAS)
	ePaid, _ := execAuto()
	if ePaid.Error != nil {
		t.Fatalf("expected paid execute without RPC error, got %v", ePaid.Error)
	}
	var paidRes sdk.ExecuteResult
	_ = json.Unmarshal(ePaid.Result, &paidRes)
	if calls := takeCalls(); paidRes.Status != 200 || !slices.Equal(calls, []string{""}) {
		t.Fatalf("expected paid route on active 总积分, status=%d calls=%v", paidRes.Status, calls)
	}

	// 4. Same-day expiration of the dated credit window (now >= end_date) blocks paid execution
	// even before the next Usage read, while the durable latch keeps benefit closed.
	mu.Lock()
	now = time.Date(2026, 11, 24, 3, 15, 0, 0, time.UTC)
	mu.Unlock()
	eExpired, expiredOut := execAuto()
	assertAdmissionHandoff(t, "same-day-expired-credit", eExpired, expiredOut, takeCalls())

	// 5. Mid-day disappearance of paid credits returns bare to 免费额度.Models (holding at 85% / cap 75%)
	// and keeps execute fail-closed even if 免费额度 later drops to 50%.
	mu.Lock()
	statsBody = `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`
	balanceUsed = 850
	mu.Unlock()
	uLost85 := readUsage("13")
	if uLost85.StateCAS != nil {
		t.Fatalf("expected nil StateCAS after mid-day credit loss, got %+v", uLost85.StateCAS)
	}
	bwLost, ok := findUsageWindow(uLost85.Windows, BenefitWindowLabel)
	if !ok || !slices.Contains(bwLost.Models, "deepseek-v4-flash-0731") {
		t.Fatalf("expected bare model back in 免费额度.Models after credit loss, got %+v", uLost85.Windows)
	}
	mu.Lock()
	balanceUsed = 500
	mu.Unlock()
	_ = readUsage("14")
	eLost50, lostOut := execAuto()
	assertAdmissionHandoff(t, "mid-day-credit-loss-at-50pct", eLost50, lostOut, takeCalls())
}

func TestCodeArtsStaleDownshiftColdRestartAndNextDayRolloverC33(t *testing.T) {
	var (
		mu           sync.Mutex
		now          = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
		statsBody    = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
		balanceUsed  = int64(1000)
		balanceFail  = false
		advanceOnBal time.Time
		chatCalls    []string
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	makeMod := func() sdk.Module {
		return NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now:       nowFn,
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/api/v1/gateway/config"):
						return makeResponse(200, `{"result":{"models":[{"model_id":"glm-5.3-flash","model_name":"GLM 5.3 Flash"},{"model_id":"deepseek-v4.1-flash","model_name":"DeepSeek V4.1 Flash"},{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"deepseek-v4-pro-0813","model_name":"DeepSeek V4 Pro"},{"model_id":"custom-flash-2026","model_name":"Custom Flash"}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/benefit/claim"):
						return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/model/builtin"):
						return makeResponse(200, `{"builtinModels":[{"model_id":"glm-5.3-flash","model_name":"GLM 5.3 Flash"},{"model_id":"deepseek-v4.1-flash","model_name":"DeepSeek V4.1 Flash"},{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"deepseek-v4-pro-0813","model_name":"DeepSeek V4 Pro"},{"model_id":"custom-flash-2026","model_name":"Custom Flash"}]}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/agents"):
						return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						mu.Lock()
						body := statsBody
						mu.Unlock()
						return makeResponse(200, body, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						mu.Lock()
						fail := balanceFail
						used := balanceUsed
						if !advanceOnBal.IsZero() {
							now = advanceOnBal
							advanceOnBal = time.Time{}
						}
						mu.Unlock()
						if fail {
							return makeResponse(502, `bad gateway`, "text/plain", nil), nil
						}
						return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_tokens_used":%d,"daily_token_limit":1000}}`, used), "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
	}
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-rollover", Generation: 1}
	execModel := func(fx *testHarness, model string) (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    model,
			Body:     rawJSON(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
	}
	readUsage := func(fx *testHarness, rev string) sdk.UsageResult {
		t.Helper()
		uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: rev}, &cred)
		if uFrame.Error != nil {
			t.Fatalf("usage rev=%s failed: %v", rev, uFrame.Error)
		}
		var uRes sdk.UsageResult
		if err := json.Unmarshal(uFrame.Result, &uRes); err != nil {
			t.Fatalf("unmarshal usage rev=%s: %v", rev, err)
		}
		return uRes
	}
	takeCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), chatCalls...)
		chatCalls = nil
		return out
	}

	// 1. Stale "上次已知：" balance at 100% after a late Models load must not emit StateCAS,
	// must keep bare models in 免费额度.Models, and must not trigger unlatched paid execution.
	fx := newTestHarness(t, makeMod())
	uPreModels := readUsage(fx, "1")
	if uPreModels.StateCAS != nil {
		t.Fatalf("expected nil StateCAS before Models load, got %+v", uPreModels.StateCAS)
	}
	if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
		t.Fatalf("models failed: %v", mFrame.Error)
	}
	mu.Lock()
	balanceFail = true
	mu.Unlock()
	uStale := readUsage(fx, "2")
	if uStale.StateCAS != nil {
		t.Fatalf("stale balance unexpectedly emitted StateCAS: %+v", uStale.StateCAS)
	}
	bwStale, ok := findUsageWindow(uStale.Windows, BenefitWindowLabel)
	if !ok || !strings.HasPrefix(bwStale.Display, "上次已知：") || bwStale.AsOf != 0 || !slices.Contains(bwStale.Models, "deepseek-v4-flash-0731") {
		t.Fatalf("expected stale 免费额度 to preserve cap hold without downshifting bare model, got %+v", uStale.Windows)
	}
	eStale, staleOut := execModel(fx, "deepseek-v4-flash-0731")
	assertAdmissionHandoff(t, "stale-100pct-unlatched", eStale, staleOut, takeCalls())

	// 2. Fresh 100% commits durable latch for all fallback models plus custom-flash-2026.
	mu.Lock()
	balanceFail = false
	balanceUsed = 1000
	mu.Unlock()
	uCommit := readUsage(fx, "3")
	applyUsageStateCAS(t, fx, uCommit.StateCAS)

	// 3. Cold restart: Usage before Models preserves 免费额度 window and :benefit alias isolation
	// on both 免费额度.Models and 总积分.NotModels even when every fallback model is downshifted.
	copyState := func(dst, src *testHarness) {
		src.mu.Lock()
		defer src.mu.Unlock()
		dst.mu.Lock()
		defer dst.mu.Unlock()
		for k, v := range src.state {
			dst.state[k] = storedEntry{version: v.version, body: append(json.RawMessage(nil), v.body...)}
		}
	}
	fxColdUsage := newTestHarness(t, makeMod())
	copyState(fxColdUsage, fx)
	mu.Lock()
	balanceUsed = 850
	mu.Unlock()
	uCold := readUsage(fxColdUsage, "4")
	cwCold, okCW := findUsageWindow(uCold.Windows, creditMetricLabels[totalCreditMetric])
	bwCold, okBW := findUsageWindow(uCold.Windows, BenefitWindowLabel)
	if !okCW || !okBW {
		t.Fatalf("expected both 总积分 and 免费额度 after cold-restart Usage before Models, got %+v", uCold.Windows)
	}
	for _, id := range append(append([]string(nil), benefitModelFallback...), "custom-flash-2026") {
		alias := benefitModelID(id)
		if slices.Contains(bwCold.Models, id) {
			t.Fatalf("cold-restart Usage kept downshifted bare %q in 免费额度.Models: %+v", id, bwCold.Models)
		}
		if !slices.Contains(bwCold.Models, alias) || !slices.Contains(cwCold.NotModels, alias) {
			t.Fatalf("cold-restart Usage missing alias %q isolation: benefit=%+v creditNot=%+v", alias, bwCold.Models, cwCold.NotModels)
		}
	}

	// Cold restart before Models and before Usage still routes latched bare model on paid lane.
	fxColdExec := newTestHarness(t, makeMod())
	copyState(fxColdExec, fx)
	eColdPaid, _ := execModel(fxColdExec, "deepseek-v4-flash-0731")
	if eColdPaid.Error != nil {
		t.Fatalf("cold-restart latched execute RPC error: %v", eColdPaid.Error)
	}
	var coldPaidRes sdk.ExecuteResult
	_ = json.Unmarshal(eColdPaid.Result, &coldPaidRes)
	if calls := takeCalls(); coldPaidRes.Status != 200 || !slices.Equal(calls, []string{""}) {
		t.Fatalf("expected cold-restart latched execute on paid lane, status=%d calls=%v", coldPaidRes.Status, calls)
	}

	// 4. Midnight-straddling Usage started on Day D (23:59:58 Beijing) and finishing on Day D+1
	// (00:00:02 Beijing) must not stamp Day D's credit observation onto Day D+1 or downshift.
	fxMid := newTestHarness(t, makeMod())
	mu.Lock()
	now = time.Date(2026, 11, 24, 15, 59, 58, 0, time.UTC) // 23:59:58 Beijing
	statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	balanceUsed = 1000
	mu.Unlock()
	if mFrame, _ := fxMid.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
		t.Fatalf("midnight models failed: %v", mFrame.Error)
	}
	mu.Lock()
	advanceOnBal = time.Date(2026, 11, 24, 16, 0, 2, 0, time.UTC) // 00:00:02 Beijing (2026-11-25)
	mu.Unlock()
	uStraddle := readUsage(fxMid, "5")
	if uStraddle.StateCAS != nil {
		t.Fatalf("midnight-straddling read unexpectedly emitted StateCAS: %+v", uStraddle.StateCAS)
	}
	bwStraddle, ok := findUsageWindow(uStraddle.Windows, BenefitWindowLabel)
	if !ok || !slices.Contains(bwStraddle.Models, "deepseek-v4-flash-0731") {
		t.Fatalf("midnight-straddling read mislabeled bare model out of 免费额度: %+v", uStraddle.Windows)
	}

	// 5. Next-day rollover on fx (which held Day D's latch and Day D's paidWindowAdmitted=true):
	// Day D's latch and dated credit observation cannot mislabel Day D+1 onto paid or reopen
	// paid routing once Day D+1 has no active credit window.
	mu.Lock()
	now = time.Date(2026, 11, 25, 1, 0, 0, 0, time.UTC) // 09:00 Beijing next day
	balanceUsed = 850
	mu.Unlock()
	uNext85 := readUsage(fx, "6")
	if uNext85.StateCAS != nil {
		t.Fatalf("next day at 85%% unexpectedly emitted StateCAS: %+v", uNext85.StateCAS)
	}
	bwNext85, ok := findUsageWindow(uNext85.Windows, BenefitWindowLabel)
	if !ok || !slices.Contains(bwNext85.Models, "deepseek-v4-flash-0731") {
		t.Fatalf("Day D latch mislabeled Day D+1 bare model at 85%% out of 免费额度: %+v", uNext85.Windows)
	}
	eNextDayBen, _ := execModel(fx, "deepseek-v4-flash-0731")
	if eNextDayBen.Error != nil {
		t.Fatalf("next-day benefit execute RPC error: %v", eNextDayBen.Error)
	}
	var nextDayBenRes sdk.ExecuteResult
	_ = json.Unmarshal(eNextDayBen.Result, &nextDayBenRes)
	if calls := takeCalls(); nextDayBenRes.Status != 200 || !slices.Equal(calls, []string{"benefit"}) {
		t.Fatalf("expected next-day bare request to reopen benefit cleanly, status=%d calls=%v", nextDayBenRes.Status, calls)
	}
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-11-24T16:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	balanceUsed = 1000
	mu.Unlock()
	uNextExpired := readUsage(fx, "7")
	if uNextExpired.StateCAS != nil {
		t.Fatalf("next day with expired Day D end_date unexpectedly emitted StateCAS: %+v", uNextExpired.StateCAS)
	}
	bwNext, ok := findUsageWindow(uNextExpired.Windows, BenefitWindowLabel)
	if !ok || !slices.Contains(bwNext.Models, "deepseek-v4-flash-0731") {
		t.Fatalf("next day with expired Day D credit must keep bare in 免费额度.Models, got %+v", uNextExpired.Windows)
	}
	eNextBlocked, nextBlockedOut := execModel(fx, "deepseek-v4-flash-0731")
	assertAdmissionHandoff(t, "next-day-expired-credit", eNextBlocked, nextBlockedOut, takeCalls())
}

func (fixture *testHarness) invokeTwoUsage(scope sdk.Scope, revA, revB string, cred *CodeArtsCredential, readyForB <-chan struct{}, aDone, bDone chan struct{}) (sdk.UsageResult, sdk.UsageResult) {
	fixture.t.Helper()
	fixture.seq++
	idA := fmt.Sprintf("call-%d", fixture.seq)
	fixture.seq++
	idB := fmt.Sprintf("call-%d", fixture.seq)

	scopeA := scope
	scopeA.Plugin = ModuleID
	scopeA.Operation = idA
	reqA := sdk.Frame{Kind: "call", ID: idA, Method: sdk.MethodProviderUsage, Scope: scopeA, Params: rawJSON(sdk.UsageRequest{Revision: revA})}
	if cred != nil {
		reqA.Auth = rawJSON(cred)
	}

	scopeB := scope
	scopeB.Plugin = ModuleID
	scopeB.Operation = idB
	reqB := sdk.Frame{Kind: "call", ID: idB, Method: sdk.MethodProviderUsage, Scope: scopeB, Params: rawJSON(sdk.UsageRequest{Revision: revB})}
	if cred != nil {
		reqB.Auth = rawJSON(cred)
	}

	fixture.conn.SetDeadline(time.Now().Add(10 * time.Second))
	var encMu sync.Mutex
	encode := func(f sdk.Frame) error {
		encMu.Lock()
		defer encMu.Unlock()
		return fixture.enc.Encode(f)
	}
	if err := encode(reqA); err != nil {
		fixture.t.Fatal(err)
	}
	sendErr := make(chan error, 1)
	go func() {
		<-readyForB
		sendErr <- encode(reqB)
	}()

	results := map[string]sdk.Frame{}
	for len(results) < 2 {
		var frame sdk.Frame
		if err := fixture.dec.Decode(&frame); err != nil {
			fixture.t.Fatalf("decode during concurrent usage: %v", err)
		}
		switch frame.Kind {
		case sdk.KindHostCall:
			resFrame := sdk.Frame{Kind: sdk.KindHostResult, ID: frame.ID, Parent: frame.Parent}
			switch frame.Method {
			case sdk.MethodStateGet:
				var getReq sdk.StateGetRequest
				_ = json.Unmarshal(frame.Params, &getReq)
				fixture.mu.Lock()
				failFn := fixture.failStateGet
				ent, ok := fixture.state[getReq.Key]
				fixture.mu.Unlock()
				if failFn != nil {
					if err := failFn(getReq.Key); err != nil {
						resFrame.Error = err
						break
					}
				}
				if ok {
					resFrame.Result = rawJSON(sdk.StateValue{Found: true, Version: fmt.Sprint(ent.version), Value: ent.body})
				} else {
					resFrame.Result = rawJSON(sdk.StateValue{Found: false, Version: "0"})
				}
			case sdk.MethodStateCAS:
				var casReq sdk.StateCASRequest
				_ = json.Unmarshal(frame.Params, &casReq)
				fixture.mu.Lock()
				ent := fixture.state[casReq.Key]
				expected := fmt.Sprint(ent.version)
				if casReq.Version == "" || casReq.Version == expected {
					ent.version++
					ent.body = append(json.RawMessage(nil), casReq.Value...)
					fixture.state[casReq.Key] = ent
					resFrame.Result = rawJSON(sdk.StateCASResult{Swapped: true, Version: fmt.Sprint(ent.version)})
				} else {
					resFrame.Result = rawJSON(sdk.StateCASResult{Swapped: false, Version: expected})
				}
				fixture.mu.Unlock()
			case sdk.MethodNetworkProxy:
				resFrame.Result = rawJSON(sdk.NetworkProxyResult{})
			default:
				resFrame.Error = &sdk.Error{Code: "unsupported", Message: "unexpected host call " + frame.Method}
			}
			if err := encode(resFrame); err != nil {
				fixture.t.Fatal(err)
			}
		case sdk.KindResult:
			results[frame.ID] = frame
			if frame.ID == idA && aDone != nil {
				close(aDone)
			}
			if frame.ID == idB && bDone != nil {
				close(bDone)
			}
		default:
			fixture.t.Fatalf("unexpected frame kind %q during concurrent usage", frame.Kind)
		}
	}
	if err := <-sendErr; err != nil {
		fixture.t.Fatal(err)
	}

	decodeUsage := func(label string, f sdk.Frame) sdk.UsageResult {
		if f.Error != nil {
			fixture.t.Fatalf("%s: unexpected RPC error %v", label, f.Error)
		}
		var res sdk.UsageResult
		if err := json.Unmarshal(f.Result, &res); err != nil {
			fixture.t.Fatalf("%s: unmarshal usage result: %v", label, err)
		}
		return res
	}
	return decodeUsage("usageA", results[idA]), decodeUsage("usageB", results[idB])
}

func TestCodeArtsConcurrentStaleUsageDeferredC33(t *testing.T) {
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-concurrent-usage", Generation: 1}

	// Subcase A: Reader A sees active paid credits, gets superseded by in-flight Reader B
	// (which sees missing paid credits), and finishes before Reader B. Reader A must return
	// ReadDeferred=true with nil StateCAS and no windows, without poisoning paid admission.
	t.Run("superseded-while-newer-in-flight", func(t *testing.T) {
		var (
			mu        sync.Mutex
			now       = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
			statsSeq  int
			chatCalls []string
		)
		aInStats := make(chan struct{})
		bEnteredStats := make(chan struct{})
		aDone := make(chan struct{})
		mod := NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/api/v1/gateway/config"):
						return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/benefit/claim"):
						return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/model/builtin"):
						return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/agents"):
						return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						mu.Lock()
						statsSeq++
						seq := statsSeq
						mu.Unlock()
						switch seq {
						case 1:
							// Prime fresh 100% daily balance with no paid credits.
							return makeResponse(200, `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`, "application/json", nil), nil
						case 2:
							// Reader A: stale read sees active paid credits, waits until Reader B supersedes st.dailyRead.
							close(aInStats)
							<-bEnteredStats
							return makeResponse(200, `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
						default:
							// Reader B: supersedes st.dailyRead, lets Reader A finish first, then returns missing paid credits.
							close(bEnteredStats)
							<-aDone
							return makeResponse(200, `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`, "application/json", nil), nil
						}
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						return makeResponse(200, `{"error_code":"0000","result":{"daily_tokens_used":1000,"daily_token_limit":1000}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
		fx := newTestHarness(t, mod)
		if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models failed: %v", mFrame.Error)
		}
		// Prime st.daily with fresh 100% benefit window.
		if uPrime, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "1"}, &cred); uPrime.Error != nil {
			t.Fatalf("prime usage failed: %v", uPrime.Error)
		}

		resA, resB := fx.invokeTwoUsage(scope, "2", "3", &cred, aInStats, aDone, nil)
		if !resA.ReadDeferred || resA.StateCAS != nil || len(resA.Windows) != 0 || resA.Revision != "2" {
			t.Fatalf("stale Reader A must defer without StateCAS or windows, got %+v", resA)
		}
		if resB.ReadDeferred || resB.StateCAS != nil || resB.Revision != "3" {
			t.Fatalf("newer Reader B must succeed without StateCAS, got %+v", resB)
		}
		bwB, ok := findUsageWindow(resB.Windows, BenefitWindowLabel)
		if !ok || !slices.Contains(bwB.Models, "deepseek-v4-flash-0731") {
			t.Fatalf("Reader B must keep bare model in 免费额度.Models, got %+v", resB.Windows)
		}
		eFrame, out := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    "deepseek-v4-flash-0731",
			Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
		mu.Lock()
		calls := append([]string(nil), chatCalls...)
		mu.Unlock()
		assertAdmissionHandoff(t, "post-concurrent-stale-usage", eFrame, out, calls)
	})

	// Subcase B: Reader A fetches unbounded paid credits, Reader B finishes first with a dated
	// paid window expiring at 03:10, clock advances past 03:10, and Reader A resumes. Reader A
	// must return ReadDeferred=true with nil StateCAS and must not overwrite the expired window.
	t.Run("superseded-after-newer-dated-window-expired", func(t *testing.T) {
		var (
			mu        sync.Mutex
			now       = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
			statsSeq  int
			chatCalls []string
		)
		aInStats := make(chan struct{})
		bDone := make(chan struct{})
		mod := NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/api/v1/gateway/config"):
						return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/benefit/claim"):
						return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/model/builtin"):
						return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/agents"):
						return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						mu.Lock()
						statsSeq++
						seq := statsSeq
						mu.Unlock()
						if seq == 1 {
							// Reader A: unbounded paid credits, held until Reader B finishes and expires.
							close(aInStats)
							<-bDone
							mu.Lock()
							now = time.Date(2026, 11, 24, 3, 15, 0, 0, time.UTC)
							mu.Unlock()
							return makeResponse(200, `{"code":0,"data":{"package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
						}
						// Reader B: dated paid credits expiring at 03:10:00Z.
						return makeResponse(200, `{"code":0,"data":{"end_date":"2026-11-24T03:10:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						return makeResponse(200, `{"error_code":"0000","result":{"daily_tokens_used":1000,"daily_token_limit":1000}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
		fx := newTestHarness(t, mod)
		if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models failed: %v", mFrame.Error)
		}
		resA, resB := fx.invokeTwoUsage(scope, "10", "11", &cred, aInStats, nil, bDone)
		if !resA.ReadDeferred || resA.StateCAS != nil || len(resA.Windows) != 0 {
			t.Fatalf("stale Reader A after expiry must defer without StateCAS or windows, got %+v", resA)
		}
		if resB.ReadDeferred || resB.StateCAS == nil {
			t.Fatalf("newer Reader B at 03:00 should emit StateCAS, got %+v", resB)
		}
		applyUsageStateCAS(t, fx, resB.StateCAS)
		eFrame, out := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    "deepseek-v4-flash-0731",
			Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
		mu.Lock()
		calls := append([]string(nil), chatCalls...)
		mu.Unlock()
		assertAdmissionHandoff(t, "expired-newer-not-overwritten-by-stale-A", eFrame, out, calls)
	})
}

func TestCodeArtsLegacyRetryMemoAndPaidOnlyDispatchC33(t *testing.T) {
	var (
		mu                sync.Mutex
		now               = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
		statsBody         = `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`
		refuseBenefitCode string
		chatCalls         []string
	)
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				switch {
				case strings.Contains(u, "/api/v1/gateway/config"):
					return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"glm-5.3-flash","model_name":"GLM 5.3 Flash"}]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/benefit/claim"):
					return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/model/builtin"):
					return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"glm-5.3-flash","model_name":"GLM 5.3 Flash"},{"model_id":"paid-only-model","model_name":"Paid Only"}]}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/agents"):
					return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
				case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
					mu.Lock()
					body := statsBody
					mu.Unlock()
					return makeResponse(200, body, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/user/tokens/balance"):
					return makeResponse(200, `{"error_code":"0000","result":{"daily_tokens_used":200,"daily_token_limit":1000}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v2/chat/completions"):
					mt := req.Header.Get("maas_type")
					mu.Lock()
					chatCalls = append(chatCalls, mt)
					refuse := refuseBenefitCode
					mu.Unlock()
					if mt == "benefit" && refuse != "" {
						return makeResponse(404, fmt.Sprintf(`{"error_code":%q,"error_msg":"benefit not found"}`, refuse), "application/json", nil), nil
					}
					return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-legacy-retry", Generation: 1}
	execModel := func(model string) (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    model,
			Body:     rawJSON(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
	}
	takeCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), chatCalls...)
		chatCalls = nil
		return out
	}

	// 1. Purely paid-only model dispatches normally before Models/Usage and after missing paid Usage.
	ePaidCold, _ := execModel("paid-only-model")
	var rPaidCold sdk.ExecuteResult
	_ = json.Unmarshal(ePaidCold.Result, &rPaidCold)
	if ePaidCold.Error != nil || rPaidCold.Status != 200 || !slices.Equal(takeCalls(), []string{""}) {
		t.Fatalf("cold paid-only model must dispatch normally, err=%v res=%+v", ePaidCold.Error, rPaidCold)
	}
	if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
		t.Fatalf("models failed: %v", mFrame.Error)
	}
	if uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "1"}, &cred); uFrame.Error != nil {
		t.Fatalf("usage failed: %v", uFrame.Error)
	}
	ePaidAfter, _ := execModel("paid-only-model")
	var rPaidAfter sdk.ExecuteResult
	_ = json.Unmarshal(ePaidAfter.Result, &rPaidAfter)
	if ePaidAfter.Error != nil || rPaidAfter.Status != 200 || !slices.Equal(takeCalls(), []string{""}) {
		t.Fatalf("paid-only model must keep normal dispatch after Usage, err=%v res=%+v", ePaidAfter.Error, rPaidAfter)
	}

	// 2. Legacy noBenefitChannel refusal on bare benefit model without confirmed paid headroom
	// must NOT retry paid (only the initial benefit POST) and must hand off.
	mu.Lock()
	refuseBenefitCode = "InferHub.APIG.0101.404"
	mu.Unlock()
	eRefuse, outRefuse := execModel("deepseek-v4-flash-0731")
	var rRefuse sdk.ExecuteResult
	_ = json.Unmarshal(eRefuse.Result, &rRefuse)
	callsRefuse := takeCalls()
	if rRefuse.Outcome != "not-started" || rRefuse.Status != http.StatusTooManyRequests ||
		rRefuse.Refusal == nil || rRefuse.Refusal.Facts.Phase != "admission" || len(outRefuse) != 0 ||
		!slices.Equal(callsRefuse, []string{"benefit"}) {
		t.Fatalf("legacy retry without paid headroom must fail closed after benefit refusal, res=%+v calls=%v", rRefuse, callsRefuse)
	}

	// 3. Subsequent bare request hits st.noBenefit memo and fails closed with 0 POSTs.
	eMemo, outMemo := execModel("deepseek-v4-flash-0731")
	assertAdmissionHandoff(t, "legacy-noBenefit-memo-without-paid", eMemo, outMemo, takeCalls())

	// 4. Alias refusal memo (st.aliasRefusals) also fails closed when paid headroom is absent.
	mu.Lock()
	refuseBenefitCode = "InferHub.4004.200"
	mu.Unlock()
	eAlias, _ := execModel("glm-5.3-flash:benefit")
	var rAlias sdk.ExecuteResult
	_ = json.Unmarshal(eAlias.Result, &rAlias)
	if rAlias.Status != 404 || !slices.Equal(takeCalls(), []string{"benefit"}) {
		t.Fatalf("expected 404 on :benefit alias refusal, res=%+v", rAlias)
	}
	eAliasMemo, outAliasMemo := execModel("glm-5.3-flash")
	assertAdmissionHandoff(t, "aliasRefusals-memo-without-paid", eAliasMemo, outAliasMemo, takeCalls())

	// 5. Once Usage confirms active paid headroom, memoized benefit->paid transitions succeed.
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	refuseBenefitCode = ""
	mu.Unlock()
	if uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "2"}, &cred); uFrame.Error != nil {
		t.Fatalf("paid usage failed: %v", uFrame.Error)
	}
	eMemoPaid, _ := execModel("deepseek-v4-flash-0731")
	var rMemoPaid sdk.ExecuteResult
	_ = json.Unmarshal(eMemoPaid.Result, &rMemoPaid)
	if rMemoPaid.Status != 200 || !slices.Equal(takeCalls(), []string{""}) {
		t.Fatalf("expected paid dispatch after confirmed headroom, res=%+v", rMemoPaid)
	}

	// Use a fresh scope so the first attempt gets the benefit reply, rather than
	// taking the paid route from the previous request's refusal memo.
	scope.Account = "acc-forced-paid-state-get"
	if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
		t.Fatalf("retry models failed: %v", mFrame.Error)
	}
	if uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "1"}, &cred); uFrame.Error != nil {
		t.Fatalf("retry usage failed: %v", uFrame.Error)
	}
	mu.Lock()
	refuseBenefitCode = "InferHub.APIG.0101.404"
	mu.Unlock()
	var reads atomic.Int32
	fx.mu.Lock()
	fx.failStateGet = func(key string) *sdk.Error {
		if key == paidDownshiftStateKey && reads.Add(1) == 2 {
			return &sdk.Error{Code: "temporary", Message: "StateGet unavailable on paid retry"}
		}
		return nil
	}
	fx.mu.Unlock()
	eRetry, outRetry := execModel("deepseek-v4-flash-0731")
	retryCalls := takeCalls()
	var rRetry sdk.ExecuteResult
	if err := json.Unmarshal(eRetry.Result, &rRetry); err != nil {
		t.Fatalf("retry completion was not an Execute result: %v (%v)", err, eRetry.Error)
	}
	if reads.Load() != 2 || !slices.Equal(retryCalls, []string{"benefit"}) {
		t.Fatalf("retry fixture did not reach StateGet before the paid POST: reads=%d calls=%v", reads.Load(), retryCalls)
	}
	if eRetry.Error != nil || rRetry.Outcome != "not-started" || rRetry.Refusal == nil ||
		rRetry.Status != http.StatusTooManyRequests || rRetry.Refusal.Facts.Phase != "admission" || len(outRetry) != 0 {
		t.Fatalf("StateGet on forced paid retry must hand off: outcome=%s status=%d emitted=%t", rRetry.Outcome, rRetry.Status, len(outRetry) != 0)
	}
}

func TestCodeArtsColdFallbackAliasesAndPersistedLatchExpiryC33(t *testing.T) {
	var (
		mu          sync.Mutex
		now         = time.Date(2026, 11, 24, 3, 15, 0, 0, time.UTC)
		statsBody   = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
		balanceUsed = int64(200)
		chatCalls   []string
	)
	makeMod := func() sdk.Module {
		return NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						mu.Lock()
						body := statsBody
						mu.Unlock()
						return makeResponse(200, body, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						mu.Lock()
						used := balanceUsed
						mu.Unlock()
						return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_tokens_used":%d,"daily_token_limit":1000}}`, used), "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
	}
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-cold-alias-expiry", Generation: 1}
	takeCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), chatCalls...)
		chatCalls = nil
		return out
	}

	// 1. Cold Usage before Models with empty downshifted set still isolates every fallback
	// :benefit alias in 总积分.NotModels and 免费额度.Models.
	fxColdEmpty := newTestHarness(t, makeMod())
	uFrame, _ := fxColdEmpty.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "1"}, &cred)
	if uFrame.Error != nil {
		t.Fatalf("cold usage failed: %v", uFrame.Error)
	}
	var uCold sdk.UsageResult
	_ = json.Unmarshal(uFrame.Result, &uCold)
	cw, okCW := findUsageWindow(uCold.Windows, creditMetricLabels[totalCreditMetric])
	bw, okBW := findUsageWindow(uCold.Windows, BenefitWindowLabel)
	if !okCW || !okBW {
		t.Fatalf("expected 总积分 and 免费额度 on cold Usage, got %+v", uCold.Windows)
	}
	for _, id := range benefitModelFallback {
		alias := benefitModelID(id)
		if !slices.Contains(cw.NotModels, alias) || !slices.Contains(bw.Models, alias) || !slices.Contains(bw.Models, id) {
			t.Fatalf("cold Usage missing fallback isolation for %q: creditNot=%+v benefitModels=%+v", id, cw.NotModels, bw.Models)
		}
	}

	// 2. Cold restart with expired persisted v3 latch (paid_resets_at <= now) fails closed before Usage.
	fxExpired := newTestHarness(t, makeMod())
	expiredAt := time.Date(2026, 11, 24, 3, 10, 0, 0, time.UTC).UnixMilli()
	expiredRaw, err := marshalPaidDownshift("2026-11-24", map[string]bool{"deepseek-v4-flash-0731": true}, expiredAt)
	if err != nil {
		t.Fatalf("marshal expired latch: %v", err)
	}
	fxExpired.mu.Lock()
	fxExpired.state[paidDownshiftStateKey] = storedEntry{version: 1, body: expiredRaw}
	fxExpired.mu.Unlock()
	eExpired, outExpired := fxExpired.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "deepseek-v4-flash-0731",
		Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
	}, &cred)
	assertAdmissionHandoff(t, "cold-restart-expired-persisted-latch", eExpired, outExpired, takeCalls())

	// 3. Cold restart with legacy persisted record lacking paid_resets_at fails closed before Usage,
	// then upgrades via StateCAS on the first confirming Usage read and admits paid execution.
	fxLegacy := newTestHarness(t, makeMod())
	fxLegacy.mu.Lock()
	fxLegacy.state[paidDownshiftStateKey] = storedEntry{
		version: 1,
		body:    json.RawMessage(`{"day":"2026-11-24","regular_models":["deepseek-v4-flash-0731"]}`),
	}
	fxLegacy.mu.Unlock()
	eLegacy, outLegacy := fxLegacy.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "deepseek-v4-flash-0731",
		Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
	}, &cred)
	assertAdmissionHandoff(t, "cold-restart-legacy-record-without-expiry", eLegacy, outLegacy, takeCalls())

	uLegacyFrame, _ := fxLegacy.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "2"}, &cred)
	if uLegacyFrame.Error != nil {
		t.Fatalf("legacy upgrade usage failed: %v", uLegacyFrame.Error)
	}
	var uLegacy sdk.UsageResult
	_ = json.Unmarshal(uLegacyFrame.Result, &uLegacy)
	applyUsageStateCAS(t, fxLegacy, uLegacy.StateCAS)
	eUpgraded, _ := fxLegacy.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "deepseek-v4-flash-0731",
		Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
	}, &cred)
	var rUpgraded sdk.ExecuteResult
	_ = json.Unmarshal(eUpgraded.Result, &rUpgraded)
	if eUpgraded.Error != nil || rUpgraded.Status != 200 || !slices.Equal(takeCalls(), []string{""}) {
		t.Fatalf("expected paid execution after confirming legacy record, err=%v res=%+v", eUpgraded.Error, rUpgraded)
	}
}

func TestCodeArtsCrossMidnightSupersededUsageC33(t *testing.T) {
	var (
		mu          sync.Mutex
		now         = time.Date(2026, 11, 24, 15, 59, 58, 0, time.UTC) // 23:59:58 Beijing (Day D)
		statsSeq    int
		balanceUsed = int64(1000)
		chatCalls   []string
	)
	aInStats := make(chan struct{})
	bEnteredStats := make(chan struct{})
	aDone := make(chan struct{})
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				switch {
				case strings.Contains(u, "/api/v1/gateway/config"):
					return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/benefit/claim"):
					return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/model/builtin"):
					return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`, "application/json", nil), nil
				case strings.Contains(u, "/v1/agents"):
					return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
				case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
					mu.Lock()
					statsSeq++
					seq := statsSeq
					mu.Unlock()
					if seq == 1 {
						// Reader A starts on Day D, then clock crosses 00:00 Beijing before Reader B begins.
						mu.Lock()
						now = time.Date(2026, 11, 24, 16, 0, 2, 0, time.UTC) // 00:00:02 Beijing (Day D+1)
						balanceUsed = 100
						mu.Unlock()
						close(aInStats)
						<-bEnteredStats
						return makeResponse(200, `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
					}
					// Reader B supersedes st.dailyRead on Day D+1 and waits for Reader A to finish first.
					close(bEnteredStats)
					<-aDone
					return makeResponse(200, `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v1/user/tokens/balance"):
					mu.Lock()
					used := balanceUsed
					mu.Unlock()
					return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_tokens_used":%d,"daily_token_limit":1000}}`, used), "application/json", nil), nil
				case strings.Contains(u, "/api/v2/chat/completions"):
					mu.Lock()
					chatCalls = append(chatCalls, req.Header.Get("maas_type"))
					mu.Unlock()
					return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-midnight-superseded", Generation: 1}
	if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
		t.Fatalf("models failed: %v", mFrame.Error)
	}

	resA, resB := fx.invokeTwoUsage(scope, "1", "2", &cred, aInStats, aDone, nil)
	if !resA.ReadDeferred || resA.StateCAS != nil || len(resA.Windows) != 0 || resA.Revision != "1" {
		t.Fatalf("cross-midnight superseded Reader A must defer with no windows or CAS, got %+v", resA)
	}
	if resB.ReadDeferred || resB.StateCAS != nil || resB.Revision != "2" {
		t.Fatalf("Day D+1 Reader B must remain primary without deferred error, got %+v", resB)
	}
	bwB, ok := findUsageWindow(resB.Windows, BenefitWindowLabel)
	if !ok || bwB.Used != 10 || !slices.Contains(bwB.Models, "deepseek-v4-flash-0731") {
		t.Fatalf("Day D+1 Reader B must publish fresh benefit window with bare model, got %+v", resB.Windows)
	}
	eFrame, _ := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "deepseek-v4-flash-0731",
		Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
	}, &cred)
	var eRes sdk.ExecuteResult
	_ = json.Unmarshal(eFrame.Result, &eRes)
	mu.Lock()
	calls := append([]string(nil), chatCalls...)
	mu.Unlock()
	if eFrame.Error != nil || eRes.Status != 200 || !slices.Equal(calls, []string{"benefit"}) {
		t.Fatalf("Day D+1 execute should proceed on benefit lane, err=%v res=%+v calls=%v", eFrame.Error, eRes, calls)
	}
}

func TestCodeArtsInternationalFallbackPaidOnlyBeforeModelsC33(t *testing.T) {
	var (
		mu        sync.Mutex
		chatCalls []string
		usageHits int
	)
	mod := NewModule(ModuleOptions{
		Endpoints: testEndpoints(),
		Now:       func() time.Time { return time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) },
		HTTPFactory: func(string) (Doer, func(), error) {
			return testDoer(func(req *http.Request) (*http.Response, error) {
				u := req.URL.String()
				switch {
				case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
					mu.Lock()
					usageHits++
					mu.Unlock()
					return makeResponse(200, `{"code":0,"data":{"package":{"name":"Intl"},"metrics":[]}}`, "application/json", nil), nil
				case strings.Contains(u, "/api/v2/chat/completions"):
					mt := req.Header.Get("maas_type")
					mu.Lock()
					chatCalls = append(chatCalls, mt)
					mu.Unlock()
					if mt == "benefit" {
						return makeResponse(404, `{"error_code":"InferHub.APIG.0101.404","error_msg":"group not found"}`, "application/json", nil), nil
					}
					return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
				default:
					return makeResponse(404, `{}`, "application/json", nil), nil
				}
			}), func() {}, nil
		},
	})
	fx := newTestHarness(t, mod)
	cred := sampleSTSCred(t, "international")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-intl-cold", Generation: 1}

	// Bare fallback model on international (OpenGW == "") before Models/Usage dispatches paid-only directly.
	eBare, _ := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "deepseek-v4-flash-0731",
		Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
	}, &cred)
	var rBare sdk.ExecuteResult
	_ = json.Unmarshal(eBare.Result, &rBare)
	mu.Lock()
	bareCalls := append([]string(nil), chatCalls...)
	chatCalls = nil
	hits := usageHits
	mu.Unlock()
	if eBare.Error != nil || rBare.Status != 200 || !slices.Equal(bareCalls, []string{""}) || hits != 0 {
		t.Fatalf("international fallback ID must dispatch paid-only without benefit or Usage RPC, err=%v res=%+v calls=%v usageHits=%d",
			eBare.Error, rBare, bareCalls, hits)
	}

	// Strict :benefit alias on international still hands off locally with zero POSTs.
	eAlias, aliasOut := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
		Protocol: "chat",
		Model:    "deepseek-v4-flash-0731:benefit",
		Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731:benefit", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
	}, &cred)
	mu.Lock()
	aliasCalls := append([]string(nil), chatCalls...)
	mu.Unlock()
	assertAdmissionHandoff(t, "international-strict-benefit-alias", eAlias, aliasOut, aliasCalls)
}

func TestCodeArtsGatedPaidRecheckedAfterStateGetAndBeforeDoC33(t *testing.T) {
	runCase := func(t *testing.T, triggerMethod string) {
		t.Helper()
		var (
			mu        sync.Mutex
			now       = time.Date(2026, 11, 24, 3, 9, 59, 0, time.UTC)
			chatCalls []string
		)
		mod := NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/api/v1/gateway/config"):
						return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/benefit/claim"):
						return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/model/builtin"):
						return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/agents"):
						return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						return makeResponse(200, `{"code":0,"data":{"end_date":"2026-11-24T03:10:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						return makeResponse(200, `{"error_code":"0000","result":{"daily_tokens_used":1000,"daily_token_limit":1000}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", "text/event-stream", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
		fx := newTestHarness(t, mod)
		cred := sampleSTSCred(t, "mainland")
		scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-recheck-" + triggerMethod, Generation: 1}
		if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models failed: %v", mFrame.Error)
		}
		uFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "1"}, &cred)
		if uFrame.Error != nil {
			t.Fatalf("usage failed: %v", uFrame.Error)
		}
		var uRes sdk.UsageResult
		_ = json.Unmarshal(uFrame.Result, &uRes)
		applyUsageStateCAS(t, fx, uRes.StateCAS)

		// Advance clock past paid window end_date (03:10:00Z) while Execute is blocked inside the target HostCall.
		fx.mu.Lock()
		fx.onHostCall = func(method string) {
			if method == triggerMethod {
				mu.Lock()
				now = time.Date(2026, 11, 24, 3, 10, 5, 0, time.UTC)
				mu.Unlock()
			}
		}
		fx.mu.Unlock()

		eFrame, out := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    "deepseek-v4-flash-0731",
			Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
		mu.Lock()
		calls := append([]string(nil), chatCalls...)
		mu.Unlock()
		assertAdmissionHandoff(t, "expired-during-"+triggerMethod, eFrame, out, calls)
	}

	t.Run("expired-during-state-get", func(t *testing.T) {
		runCase(t, sdk.MethodStateGet)
	})
	t.Run("expired-during-network-proxy-before-do", func(t *testing.T) {
		runCase(t, sdk.MethodNetworkProxy)
	})
}

func TestCodeArtsTotalCreditsFullRevokesPaidAdmissionAndCASRetryC33(t *testing.T) {
	var (
		mu          sync.Mutex
		now         = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
		statsBody   = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
		balanceUsed = int64(1000)
		balanceFail = false
		chatCalls   []string
	)
	makeMod := func() sdk.Module {
		return NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/api/v1/gateway/config"):
						return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"custom-flash-2026","model_name":"Custom Flash"}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/benefit/claim"):
						return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/model/builtin"):
						return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"custom-flash-2026","model_name":"Custom Flash"}]}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/agents"):
						return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						mu.Lock()
						body := statsBody
						mu.Unlock()
						return makeResponse(200, body, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						mu.Lock()
						fail := balanceFail
						used := balanceUsed
						mu.Unlock()
						if fail {
							return makeResponse(500, `{"error":"unavailable"}`, "application/json", nil), nil
						}
						return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_token_limit":1000,"daily_tokens_used":%d}}`, used), "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, `{"choices":[{"message":{"content":"ok"}}]}`, "application/json", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
	}

	cred := sampleSTSCred(t, "mainland")
	scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-c33-v5-revoke", Generation: 1}
	readUsage := func(fx *testHarness, rev string) sdk.UsageResult {
		t.Helper()
		frame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: rev}, &cred)
		if frame.Error != nil {
			t.Fatalf("usage rev %s failed: %v", rev, frame.Error)
		}
		var res sdk.UsageResult
		if err := json.Unmarshal(frame.Result, &res); err != nil {
			t.Fatalf("unmarshal usage rev %s: %v", rev, err)
		}
		return res
	}
	execModel := func(fx *testHarness, model string) (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    model,
			Body:     rawJSON(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
	}
	takeCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), chatCalls...)
		chatCalls = nil
		return out
	}
	copyState := func(dst, src *testHarness) {
		src.mu.Lock()
		defer src.mu.Unlock()
		dst.mu.Lock()
		defer dst.mu.Unlock()
		for k, v := range src.state {
			dst.state[k] = storedEntry{version: v.version, body: append(json.RawMessage(nil), v.body...)}
		}
	}

	// 1. Commit paid downshift while total credits have headroom (20% used) and benefit is 100%.
	fx := newTestHarness(t, makeMod())
	if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
		t.Fatalf("models failed: %v", mFrame.Error)
	}
	uCommit := readUsage(fx, "1")
	applyUsageStateCAS(t, fx, uCommit.StateCAS)
	eInitialPaid, _ := execModel(fx, "deepseek-v4-flash-0731")
	if eInitialPaid.Error != nil {
		t.Fatalf("initial paid execute RPC error: %v", eInitialPaid.Error)
	}
	var initialPaidRes sdk.ExecuteResult
	_ = json.Unmarshal(eInitialPaid.Result, &initialPaidRes)
	if calls := takeCalls(); initialPaidRes.Status != 200 || !slices.Equal(calls, []string{""}) {
		t.Fatalf("expected initial paid POST, status=%d calls=%v", initialPaidRes.Status, calls)
	}

	// 2. Fresh valid billing total credits 100% must emit a revocation CAS that clears paid_resets_at
	// while preserving closed benefit models. Simulate a host CAS conflict and verify safe retry.
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`
	mu.Unlock()
	uFull1 := readUsage(fx, "2")
	if uFull1.ReadDeferred || uFull1.StateCAS == nil || uFull1.StateCAS.Version != "1" {
		t.Fatalf("expected non-deferred revocation StateCAS at version 1, got %+v", uFull1)
	}
	var revoked1 paidDownshiftRecord
	if err := json.Unmarshal(uFull1.StateCAS.Value, &revoked1); err != nil {
		t.Fatalf("unmarshal revocation payload: %v", err)
	}
	if revoked1.Day != "2026-11-24" || revoked1.PaidResetsAt != nil || !slices.Equal(revoked1.RegularModels, []string{"custom-flash-2026", "deepseek-v4-flash-0731"}) {
		t.Fatalf("unexpected revocation payload: %+v", revoked1)
	}

	// Simulate concurrent writer bumping stored state to version 2 (still with unexpired paid_resets_at),
	// so uFull1.StateCAS (expected version 1) conflicts in the host and is not committed.
	futureResetsAt := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).UnixMilli()
	conflictBody, err := marshalPaidDownshift("2026-11-24", map[string]bool{
		"custom-flash-2026":      true,
		"deepseek-v4-flash-0731": true,
		"extra-flash-2026":       true,
	}, futureResetsAt)
	if err != nil {
		t.Fatalf("marshal conflict state: %v", err)
	}
	fx.mu.Lock()
	fx.state[paidDownshiftStateKey] = storedEntry{version: 2, body: conflictBody}
	fx.mu.Unlock()

	// Even before retry commits CAS, the current worker is already fail-closed (0 paid POSTs).
	eDuringConflict, outDuringConflict := execModel(fx, "deepseek-v4-flash-0731")
	assertAdmissionHandoff(t, "in-worker-fail-closed-before-cas-retry", eDuringConflict, outDuringConflict, takeCalls())

	// Retry Usage reads version 2 and emits revocation CAS at version 2 preserving all closed models.
	uFullRetry := readUsage(fx, "3")
	if uFullRetry.ReadDeferred || uFullRetry.StateCAS == nil || uFullRetry.StateCAS.Version != "2" {
		t.Fatalf("expected retry revocation StateCAS at version 2, got %+v", uFullRetry)
	}
	var revoked2 paidDownshiftRecord
	if err := json.Unmarshal(uFullRetry.StateCAS.Value, &revoked2); err != nil {
		t.Fatalf("unmarshal retry revocation payload: %v", err)
	}
	if revoked2.Day != "2026-11-24" || revoked2.PaidResetsAt != nil || !slices.Equal(revoked2.RegularModels, []string{"custom-flash-2026", "deepseek-v4-flash-0731", "extra-flash-2026"}) {
		t.Fatalf("unexpected retry revocation payload: %+v", revoked2)
	}
	applyUsageStateCAS(t, fx, uFullRetry.StateCAS)

	// Subsequent confirmed 100% read renews the byte-equal denial CAS to bump version and gate stale readmits.
	uFullRenew := readUsage(fx, "4")
	if uFullRenew.ReadDeferred || uFullRenew.StateCAS == nil || uFullRenew.StateCAS.Version != "3" ||
		!bytes.Equal(uFullRenew.StateCAS.Value, uFullRetry.StateCAS.Value) {
		t.Fatalf("expected byte-equal denial renewal StateCAS at version 3, got %+v", uFullRenew)
	}
	applyUsageStateCAS(t, fx, uFullRenew.StateCAS)

	// 3. Reconstruct worker: 0 paid POST and 0 benefit POST (closed benefit models preserved).
	fxCold := newTestHarness(t, makeMod())
	copyState(fxCold, fx)
	eColdBlocked, outColdBlocked := execModel(fxCold, "deepseek-v4-flash-0731")
	assertAdmissionHandoff(t, "cold-restart-after-total-credits-100", eColdBlocked, outColdBlocked, takeCalls())

	// 4. Fresh headroom on reconstructed worker re-admits paid via CAS and sends paid POST.
	mu.Lock()
	statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	balanceUsed = 500
	mu.Unlock()
	uHeadroom := readUsage(fxCold, "5")
	if uHeadroom.ReadDeferred || uHeadroom.StateCAS == nil || uHeadroom.StateCAS.Version != "4" {
		t.Fatalf("expected fresh headroom to re-admit paid via StateCAS v4, got %+v", uHeadroom)
	}
	var readmitted paidDownshiftRecord
	if err := json.Unmarshal(uHeadroom.StateCAS.Value, &readmitted); err != nil {
		t.Fatalf("unmarshal readmitted payload: %v", err)
	}
	if readmitted.PaidResetsAt == nil || *readmitted.PaidResetsAt != futureResetsAt || !slices.Contains(readmitted.RegularModels, "deepseek-v4-flash-0731") {
		t.Fatalf("unexpected readmitted payload: %+v", readmitted)
	}
	applyUsageStateCAS(t, fxCold, uHeadroom.StateCAS)
	ePaidAfterHeadroom, _ := execModel(fxCold, "deepseek-v4-flash-0731")
	if ePaidAfterHeadroom.Error != nil {
		t.Fatalf("paid execute after fresh headroom RPC error: %v", ePaidAfterHeadroom.Error)
	}
	var paidAfterRes sdk.ExecuteResult
	_ = json.Unmarshal(ePaidAfterHeadroom.Result, &paidAfterRes)
	if calls := takeCalls(); paidAfterRes.Status != 200 || !slices.Equal(calls, []string{""}) {
		t.Fatalf("expected paid POST after fresh headroom, status=%d calls=%v", paidAfterRes.Status, calls)
	}

	// 5. When revocation is required but the usage result is non-authoritative (no fresh non-Aside window),
	// return ReadDeferred=true with nil StateCAS rather than publishing without durable revocation.
	mu.Lock()
	statsBody = `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`
	balanceFail = true
	mu.Unlock()
	uDeferred := readUsage(fxCold, "6")
	if !uDeferred.ReadDeferred || uDeferred.StateCAS != nil || len(uDeferred.Windows) != 0 || uDeferred.Revision != "6" {
		t.Fatalf("expected ReadDeferred=true without StateCAS or windows on non-authoritative revocation, got %+v", uDeferred)
	}
	eAfterDeferred, outAfterDeferred := execModel(fxCold, "deepseek-v4-flash-0731")
	assertAdmissionHandoff(t, "fail-closed-after-deferred-revocation", eAfterDeferred, outAfterDeferred, takeCalls())
}

func TestCodeArtsTransientStateGetOnFullBillingDeniesWarmExecuteAndRetriesCASC33(t *testing.T) {
	t.Run("transient-state-get-on-100-denies-warm-execute-and-retries-cas", func(t *testing.T) {
		var (
			mu        sync.Mutex
			now       = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
			statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
			chatCalls []string
		)
		makeMod := func() sdk.Module {
			return NewModule(ModuleOptions{
				Endpoints: testEndpoints(),
				Now: func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return now
				},
				HTTPFactory: func(string) (Doer, func(), error) {
					return testDoer(func(req *http.Request) (*http.Response, error) {
						u := req.URL.String()
						switch {
						case strings.Contains(u, "/api/v1/gateway/config"):
							return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
						case strings.Contains(u, "/api/v1/benefit/claim"):
							return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
						case strings.Contains(u, "/v1/model/builtin"):
							return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`, "application/json", nil), nil
						case strings.Contains(u, "/v1/agents"):
							return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
						case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
							mu.Lock()
							body := statsBody
							mu.Unlock()
							return makeResponse(200, body, "application/json", nil), nil
						case strings.Contains(u, "/api/v1/user/tokens/balance"):
							return makeResponse(200, `{"error_code":"0000","result":{"daily_token_limit":1000,"daily_tokens_used":1000}}`, "application/json", nil), nil
						case strings.Contains(u, "/api/v2/chat/completions"):
							mu.Lock()
							chatCalls = append(chatCalls, req.Header.Get("maas_type"))
							mu.Unlock()
							return makeResponse(200, `{"choices":[{"message":{"content":"ok"}}]}`, "application/json", nil), nil
						default:
							return makeResponse(404, `{}`, "application/json", nil), nil
						}
					}), func() {}, nil
				},
			})
		}

		cred := sampleSTSCred(t, "mainland")
		scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-c33-v6-transient", Generation: 1}
		readUsage := func(fx *testHarness, rev string) sdk.UsageResult {
			t.Helper()
			frame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: rev}, &cred)
			if frame.Error != nil {
				t.Fatalf("usage rev %s failed: %v", rev, frame.Error)
			}
			var res sdk.UsageResult
			if err := json.Unmarshal(frame.Result, &res); err != nil {
				t.Fatalf("unmarshal usage rev %s: %v", rev, err)
			}
			return res
		}
		execModel := func(fx *testHarness, model string) (sdk.Frame, []byte) {
			return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
				Protocol: "chat",
				Model:    model,
				Body:     rawJSON(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
			}, &cred)
		}
		takeCalls := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := append([]string(nil), chatCalls...)
			chatCalls = nil
			return out
		}

		// 1. Warm worker commits paid downshift at 20% total credits and executes paid POST.
		fx := newTestHarness(t, makeMod())
		if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models failed: %v", mFrame.Error)
		}
		uCommit := readUsage(fx, "1")
		applyUsageStateCAS(t, fx, uCommit.StateCAS)
		eWarm, _ := execModel(fx, "deepseek-v4-flash-0731")
		if eWarm.Error != nil {
			t.Fatalf("warm paid execute RPC error: %v", eWarm.Error)
		}
		var warmRes sdk.ExecuteResult
		_ = json.Unmarshal(eWarm.Result, &warmRes)
		if calls := takeCalls(); warmRes.Status != 200 || !slices.Equal(calls, []string{""}) {
			t.Fatalf("expected warm paid POST, status=%d calls=%v", warmRes.Status, calls)
		}

		// 2. Fresh valid 100% billing + one transient StateGet failure during Usage must defer
		// while publishing the latest same-day denial in memory.
		mu.Lock()
		statsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`
		mu.Unlock()
		var stateGetFails atomic.Int32
		fx.mu.Lock()
		fx.failStateGet = func(key string) *sdk.Error {
			if key == paidDownshiftStateKey && stateGetFails.Add(1) == 1 {
				return &sdk.Error{Code: "unavailable", Message: "transient state.get failure"}
			}
			return nil
		}
		fx.mu.Unlock()

		uTransient := readUsage(fx, "2")
		if !uTransient.ReadDeferred || uTransient.StateCAS != nil || len(uTransient.Windows) != 0 || uTransient.Revision != "2" || uTransient.Error == "" {
			t.Fatalf("expected ReadDeferred on transient StateGet failure, got %+v", uTransient)
		}

		// 3. StateGet recovers on the very next Execute: must still send 0 paid/benefit POSTs.
		eAfterTransient, outAfterTransient := execModel(fx, "deepseek-v4-flash-0731")
		assertAdmissionHandoff(t, "execute-after-transient-state-get-on-100", eAfterTransient, outAfterTransient, takeCalls())

		// 4. Retry Usage succeeds and emits durable revocation CAS preserving closed benefit models.
		uRetry := readUsage(fx, "3")
		if uRetry.ReadDeferred || uRetry.StateCAS == nil || uRetry.StateCAS.Version != "1" {
			t.Fatalf("expected retry revocation StateCAS at version 1, got %+v", uRetry)
		}
		var revoked paidDownshiftRecord
		if err := json.Unmarshal(uRetry.StateCAS.Value, &revoked); err != nil {
			t.Fatalf("unmarshal retry revocation payload: %v", err)
		}
		if revoked.Day != "2026-11-24" || revoked.PaidResetsAt != nil || !slices.Equal(revoked.RegularModels, []string{"deepseek-v4-flash-0731"}) {
			t.Fatalf("unexpected retry revocation payload: %+v", revoked)
		}
		applyUsageStateCAS(t, fx, uRetry.StateCAS)

		// 5. Reconstructed worker with committed revocation also sends 0 POSTs.
		fxCold := newTestHarness(t, makeMod())
		fx.mu.Lock()
		for k, v := range fx.state {
			fxCold.state[k] = storedEntry{version: v.version, body: append(json.RawMessage(nil), v.body...)}
		}
		fx.mu.Unlock()
		eCold, outCold := execModel(fxCold, "deepseek-v4-flash-0731")
		assertAdmissionHandoff(t, "cold-restart-after-retry-revocation", eCold, outCold, takeCalls())
	})

	t.Run("stale-100-reader-with-state-get-failure-never-overwrites-newer-headroom", func(t *testing.T) {
		var (
			mu        sync.Mutex
			now       = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
			statsSeq  int
			chatCalls []string
		)
		aInStats := make(chan struct{})
		bDone := make(chan struct{})
		mod := NewModule(ModuleOptions{
			Endpoints: testEndpoints(),
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
			HTTPFactory: func(string) (Doer, func(), error) {
				return testDoer(func(req *http.Request) (*http.Response, error) {
					u := req.URL.String()
					switch {
					case strings.Contains(u, "/api/v1/gateway/config"):
						return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v1/benefit/claim"):
						return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/model/builtin"):
						return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`, "application/json", nil), nil
					case strings.Contains(u, "/v1/agents"):
						return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
					case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
						mu.Lock()
						statsSeq++
						seq := statsSeq
						mu.Unlock()
						switch seq {
						case 1:
							return makeResponse(200, `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
						case 2:
							// Stale Reader A: observes 100%, waits until newer Reader B finishes with 20% headroom.
							close(aInStats)
							<-bDone
							return makeResponse(200, `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`, "application/json", nil), nil
						default:
							// Newer Reader B: observes fresh 20% headroom and finishes first.
							return makeResponse(200, `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`, "application/json", nil), nil
						}
					case strings.Contains(u, "/api/v1/user/tokens/balance"):
						return makeResponse(200, `{"error_code":"0000","result":{"daily_token_limit":1000,"daily_tokens_used":1000}}`, "application/json", nil), nil
					case strings.Contains(u, "/api/v2/chat/completions"):
						mu.Lock()
						chatCalls = append(chatCalls, req.Header.Get("maas_type"))
						mu.Unlock()
						return makeResponse(200, `{"choices":[{"message":{"content":"ok"}}]}`, "application/json", nil), nil
					default:
						return makeResponse(404, `{}`, "application/json", nil), nil
					}
				}), func() {}, nil
			},
		})
		fx := newTestHarness(t, mod)
		cred := sampleSTSCred(t, "mainland")
		scope := sdk.Scope{Provider: CodeArtsProvider, Account: "acc-c33-v6-stale", Generation: 1}
		if mFrame, _ := fx.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models failed: %v", mFrame.Error)
		}
		uPrimeFrame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: "1"}, &cred)
		if uPrimeFrame.Error != nil {
			t.Fatalf("prime usage failed: %v", uPrimeFrame.Error)
		}
		var uPrime sdk.UsageResult
		_ = json.Unmarshal(uPrimeFrame.Result, &uPrime)
		applyUsageStateCAS(t, fx, uPrime.StateCAS)

		var stateGetCalls atomic.Int32
		fx.mu.Lock()
		fx.failStateGet = func(key string) *sdk.Error {
			// Stale Reader A calls StateGet first before stats (fails transiently); newer Reader B calls StateGet second (succeeds).
			if key == paidDownshiftStateKey && stateGetCalls.Add(1) == 1 {
				return &sdk.Error{Code: "unavailable", Message: "transient state.get failure on stale reader"}
			}
			return nil
		}
		fx.mu.Unlock()

		resA, resB := fx.invokeTwoUsage(scope, "2", "3", &cred, aInStats, nil, bDone)
		if !resA.ReadDeferred || resA.StateCAS != nil || len(resA.Windows) != 0 || resA.Revision != "2" {
			t.Fatalf("stale Reader A must defer without StateCAS or windows, got %+v", resA)
		}
		if resB.ReadDeferred || resB.StateCAS != nil || resB.Revision != "3" {
			t.Fatalf("newer Reader B must succeed without StateCAS, got %+v", resB)
		}

		ePaid, _ := fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    "deepseek-v4-flash-0731",
			Body:     rawJSON(map[string]any{"model": "deepseek-v4-flash-0731", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, &cred)
		if ePaid.Error != nil {
			t.Fatalf("execute after stale deferred reader RPC error: %v", ePaid.Error)
		}
		var paidRes sdk.ExecuteResult
		_ = json.Unmarshal(ePaid.Result, &paidRes)
		mu.Lock()
		calls := append([]string(nil), chatCalls...)
		mu.Unlock()
		if paidRes.Status != 200 || !slices.Equal(calls, []string{""}) {
			t.Fatalf("stale 100%% reader with StateGet failure must not overwrite newer headroom, status=%d calls=%v", paidRes.Status, calls)
		}
	})
}

func TestCodeArtsSharedStoreRevocationC33(t *testing.T) {
	const headroomBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
	newSharedFixture := func(t *testing.T, account string, nowA func() time.Time) (
		store *sharedStateStore,
		fxA *testHarness,
		fxB *testHarness,
		cred CodeArtsCredential,
		scope sdk.Scope,
		setBilling func(stats string, used int64),
		makeModule func(nowFn func() time.Time) sdk.Module,
		takeCalls func() []string,
	) {
		t.Helper()
		var (
			mu          sync.Mutex
			now         = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
			statsBody   = headroomBody
			balanceUsed = int64(1000)
			chatCalls   []string
		)
		baseNow := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		makeModule = func(nowFn func() time.Time) sdk.Module {
			if nowFn == nil {
				nowFn = baseNow
			}
			return NewModule(ModuleOptions{
				Endpoints: testEndpoints(),
				Now:       nowFn,
				HTTPFactory: func(string) (Doer, func(), error) {
					return testDoer(func(req *http.Request) (*http.Response, error) {
						u := req.URL.String()
						switch {
						case strings.Contains(u, "/api/v1/gateway/config"):
							return makeResponse(200, `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`, "application/json", nil), nil
						case strings.Contains(u, "/api/v1/benefit/claim"):
							return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
						case strings.Contains(u, "/v1/model/builtin"):
							return makeResponse(200, `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"paid-only-model","model_name":"Paid Only"}]}`, "application/json", nil), nil
						case strings.Contains(u, "/v1/agents"):
							return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
						case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
							mu.Lock()
							body := statsBody
							mu.Unlock()
							return makeResponse(200, body, "application/json", nil), nil
						case strings.Contains(u, "/api/v1/user/tokens/balance"):
							mu.Lock()
							used := balanceUsed
							mu.Unlock()
							return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_token_limit":1000,"daily_tokens_used":%d}}`, used), "application/json", nil), nil
						case strings.Contains(u, "/api/v2/chat/completions"):
							mu.Lock()
							chatCalls = append(chatCalls, req.Header.Get("maas_type"))
							mu.Unlock()
							return makeResponse(200, `{"choices":[{"message":{"content":"ok"}}]}`, "application/json", nil), nil
						default:
							return makeResponse(404, `{}`, "application/json", nil), nil
						}
					}), func() {}, nil
				},
			})
		}
		store = newSharedStateStore()
		fxA = newTestHarnessWithStore(t, makeModule(nowA), store)
		fxB = newTestHarnessWithStore(t, makeModule(nil), store)
		cred = sampleSTSCred(t, "mainland")
		scope = sdk.Scope{Provider: CodeArtsProvider, Account: account, Generation: 1}
		setBilling = func(stats string, used int64) {
			mu.Lock()
			statsBody = stats
			balanceUsed = used
			mu.Unlock()
		}
		takeCalls = func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := append([]string(nil), chatCalls...)
			chatCalls = nil
			return out
		}
		return store, fxA, fxB, cred, scope, setBilling, makeModule, takeCalls
	}

	readUsage := func(t *testing.T, fx *testHarness, scope sdk.Scope, cred *CodeArtsCredential, rev string) sdk.UsageResult {
		t.Helper()
		frame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: rev}, cred)
		if frame.Error != nil {
			t.Fatalf("usage rev %s failed: %v", rev, frame.Error)
		}
		var res sdk.UsageResult
		if err := json.Unmarshal(frame.Result, &res); err != nil {
			t.Fatalf("unmarshal usage rev %s: %v", rev, err)
		}
		return res
	}

	execModel := func(fx *testHarness, scope sdk.Scope, cred *CodeArtsCredential, model string) (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    model,
			Body:     rawJSON(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, cred)
	}

	const fullCreditsBody = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`
	const newerHeadroomBody = `{"code":0,"data":{"end_date":"2026-12-25T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`

	t.Run("warm-A-admits-paid-B-commits-revocation-A-execute-hands-off", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, makeModule, takeCalls := newSharedFixture(t, "acc-c33-shared-revoke", nil)
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA := readUsage(t, fxA, scope, &cred, "1")
		store.applyUsageCAS(t, uA.StateCAS)

		eWarm, _ := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		if eWarm.Error != nil {
			t.Fatalf("warm A initial paid execute RPC error: %v", eWarm.Error)
		}
		var warmRes sdk.ExecuteResult
		_ = json.Unmarshal(eWarm.Result, &warmRes)
		if calls := takeCalls(); warmRes.Status != 200 || !slices.Equal(calls, []string{""}) {
			t.Fatalf("expected warm A initial paid POST, status=%d calls=%v", warmRes.Status, calls)
		}

		setBilling(fullCreditsBody, 1000)
		uB := readUsage(t, fxB, scope, &cred, "2")
		if uB.ReadDeferred || uB.StateCAS == nil || uB.StateCAS.Version != "1" {
			t.Fatalf("expected B revocation StateCAS at version 1, got %+v", uB)
		}
		var revoked paidDownshiftRecord
		if err := json.Unmarshal(uB.StateCAS.Value, &revoked); err != nil {
			t.Fatalf("unmarshal B revocation payload: %v", err)
		}
		if revoked.Day != "2026-11-24" || revoked.PaidResetsAt != nil || !slices.Equal(revoked.RegularModels, []string{"deepseek-v4-flash-0731"}) {
			t.Fatalf("unexpected B revocation payload: %+v", revoked)
		}
		store.applyUsageCAS(t, uB.StateCAS)

		eAfterRevoke, outAfterRevoke := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		assertAdmissionHandoff(t, "warm-A-after-B-revocation", eAfterRevoke, outAfterRevoke, takeCalls())

		// Preserved boundaries on the same revoked store: paid-only dispatch, auth/scope guards, cold catalog isolation.
		ePaidOnly, _ := execModel(fxA, scope, &cred, "paid-only-model")
		var paidOnlyRes sdk.ExecuteResult
		_ = json.Unmarshal(ePaidOnly.Result, &paidOnlyRes)
		if ePaidOnly.Error != nil || paidOnlyRes.Status != 200 || !slices.Equal(takeCalls(), []string{""}) {
			t.Fatalf("paid-only model must still dispatch after revocation, err=%v res=%+v", ePaidOnly.Error, paidOnlyRes)
		}
		badScope := scope
		badScope.Generation = 0
		if eBadScope, _ := execModel(fxA, badScope, &cred, "deepseek-v4-flash-0731"); eBadScope.Error == nil || eBadScope.Error.Code != "permission_denied" || len(takeCalls()) != 0 {
			t.Fatalf("missing generation must still fail permission_denied, got %+v", eBadScope.Error)
		}
		badCred := cred
		badCred.AccessKeyID = ""
		if eBadCred, _ := execModel(fxA, scope, &badCred, "deepseek-v4-flash-0731"); eBadCred.Error == nil || eBadCred.Error.Code != "permission_denied" || len(takeCalls()) != 0 {
			t.Fatalf("invalid STS credentials must still fail permission_denied, got %+v", eBadCred.Error)
		}

		fxCold := newTestHarnessWithStore(t, makeModule(nil), store)
		eCold, outCold := execModel(fxCold, scope, &cred, "deepseek-v4-flash-0731")
		assertAdmissionHandoff(t, "cold-C-after-B-revocation", eCold, outCold, takeCalls())
		uCold := readUsage(t, fxCold, scope, &cred, "3")
		if uCold.ReadDeferred || uCold.StateCAS == nil || uCold.StateCAS.Version != "2" ||
			!bytes.Equal(uCold.StateCAS.Value, uB.StateCAS.Value) {
			t.Fatalf("cold Usage on already-revoked 100%% paid must renew byte-equal denial CAS at version 2, got %+v", uCold)
		}
		store.applyUsageCAS(t, uCold.StateCAS)
		cw, okCW := findUsageWindow(uCold.Windows, creditMetricLabels[totalCreditMetric])
		bw, okBW := findUsageWindow(uCold.Windows, BenefitWindowLabel)
		if !okCW || !okBW {
			t.Fatalf("cold Usage missing credit or benefit window: %+v", uCold.Windows)
		}
		for _, id := range benefitModelFallback {
			alias := benefitModelID(id)
			if !slices.Contains(cw.NotModels, alias) || !slices.Contains(bw.Models, alias) || !slices.Contains(bw.Models, id) {
				t.Fatalf("cold Usage broke fallback isolation for %q: creditNot=%+v benefitModels=%+v", id, cw.NotModels, bw.Models)
			}
		}
	})

	t.Run("defer-usage-after-execute-observes-newer-denial", func(t *testing.T) {
		store, _, fxB, cred, scope, setBilling, makeModule, takeCalls := newSharedFixture(t, "acc-c33-stale-usage-display", nil)
		worker := makeModule(nil)
		fxUsage := newTestHarnessWithStore(t, worker, store)
		fxExecute := newTestHarnessWithStore(t, worker, store)
		if frame, _ := fxUsage.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); frame.Error != nil {
			t.Fatalf("models failed: %v", frame.Error)
		}
		first := readUsage(t, fxUsage, scope, &cred, "1")
		store.applyUsageCAS(t, first.StateCAS)

		var denialObserved bool
		fxUsage.onHostCall = func(method string) {
			if method != sdk.MethodNetworkProxy || denialObserved {
				return
			}
			// Usage has read v1 but has not received its billing response.
			// A peer commits the denial and Execute on this worker reads v2.
			setBilling(fullCreditsBody, 1000)
			denial := readUsage(t, fxB, scope, &cred, "2")
			store.applyUsageCAS(t, denial.StateCAS)
			frame, body := execModel(fxExecute, scope, &cred, "deepseek-v4-flash-0731")
			assertAdmissionHandoff(t, "execute-observes-newer-denial", frame, body, takeCalls())
			setBilling(headroomBody, 1000)
			denialObserved = true
		}
		stale := readUsage(t, fxUsage, scope, &cred, "3")
		if !denialObserved {
			t.Fatal("fixture did not interleave the denial with the Usage read")
		}
		if !stale.ReadDeferred || stale.StateCAS != nil || len(stale.Windows) != 0 || stale.Revision != "3" {
			t.Fatalf("returned billing windows after observing newer denial: %+v", stale)
		}

		fresh := readUsage(t, fxUsage, scope, &cred, "4")
		if fresh.ReadDeferred || fresh.StateCAS == nil || fresh.StateCAS.Version != "2" {
			t.Fatalf("fresh Usage did not re-admit using the current version: %+v", fresh)
		}
		store.applyUsageCAS(t, fresh.StateCAS)
	})

	t.Run("deferred-exhaustion-preserves-newer-admission", func(t *testing.T) {
		store, _, fxB, cred, scope, setBilling, makeModule, takeCalls := newSharedFixture(t, "acc-c33-stale-exhaustion", nil)
		worker := makeModule(nil)
		fxUsage := newTestHarnessWithStore(t, worker, store)
		fxExecute := newTestHarnessWithStore(t, worker, store)
		if frame, _ := fxUsage.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); frame.Error != nil {
			t.Fatalf("models failed: %v", frame.Error)
		}
		first := readUsage(t, fxUsage, scope, &cred, "1")
		store.applyUsageCAS(t, first.StateCAS)
		setBilling(fullCreditsBody, 1000)
		denial := readUsage(t, fxB, scope, &cred, "2")
		store.applyUsageCAS(t, denial.StateCAS)

		assertPaid := func(label string) {
			t.Helper()
			frame, _ := execModel(fxExecute, scope, &cred, "deepseek-v4-flash-0731")
			var result sdk.ExecuteResult
			if frame.Error != nil {
				t.Fatalf("%s: execute failed: %v", label, frame.Error)
			}
			if err := json.Unmarshal(frame.Result, &result); err != nil {
				t.Fatalf("%s: unmarshal execute: %v", label, err)
			}
			if calls := takeCalls(); result.Status != 200 || !slices.Equal(calls, []string{""}) {
				t.Fatalf("%s: paid admission lost: status=%d calls=%q", label, result.Status, calls)
			}
		}
		var admissionObserved bool
		fxUsage.onHostCall = func(method string) {
			if method != sdk.MethodNetworkProxy || admissionObserved {
				return
			}
			// The stale read holds v2. A peer readmits paid at v3, and
			// Execute on the same worker sees v3 before Usage completes.
			setBilling(headroomBody, 1000)
			admission := readUsage(t, fxB, scope, &cred, "3")
			store.applyUsageCAS(t, admission.StateCAS)
			assertPaid("execute observes newer admission")
			setBilling(fullCreditsBody, 1000)
			admissionObserved = true
		}
		stale := readUsage(t, fxUsage, scope, &cred, "4")
		if !admissionObserved {
			t.Fatal("fixture did not interleave newer admission with the Usage read")
		}
		assertPaid("stale exhaustion must preserve newer admission")
		if !stale.ReadDeferred || stale.StateCAS != nil || len(stale.Windows) != 0 || stale.Revision != "4" {
			t.Fatalf("stale exhausted Usage must defer: %+v", stale)
		}
	})

	t.Run("quiet-usage-carries-the-version-read-before-peer-denial", func(t *testing.T) {
		for _, version := range []string{"0", "1"} {
			t.Run("version-"+version, func(t *testing.T) {
				store, fxA, fxB, cred, scope, setBilling, _, _ := newSharedFixture(t, "acc-c33-quiet-usage-"+version, nil)
				if version == "1" {
					if frame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); frame.Error != nil {
						t.Fatalf("models failed: %v", frame.Error)
					}
					first := readUsage(t, fxA, scope, &cred, "1")
					store.applyUsageCAS(t, first.StateCAS)
				}

				var denialCommitted bool
				fxA.onHostCall = func(method string) {
					if method != sdk.MethodNetworkProxy || denialCommitted {
						return
					}
					// Only the peer sees the new version before A returns.
					setBilling(fullCreditsBody, 1000)
					denial := readUsage(t, fxB, scope, &cred, "2")
					if denial.StateCAS == nil || denial.StateCAS.Version != version || denial.StateCheck != nil {
						t.Fatalf("peer did not return an exclusive versioned denial: %+v", denial)
					}
					store.applyUsageCAS(t, denial.StateCAS)
					setBilling(headroomBody, 1000)
					denialCommitted = true
				}
				quiet := readUsage(t, fxA, scope, &cred, "3")
				if !denialCommitted {
					t.Fatal("fixture did not commit peer denial during Usage")
				}
				want := sdk.StateVersionCheck{Key: paidDownshiftStateKey, Version: version}
				if quiet.ReadDeferred || quiet.StateCAS != nil || quiet.StateCheck == nil || *quiet.StateCheck != want {
					t.Fatalf("quiet Usage did not carry the originally read state version: %+v", quiet)
				}
				paid, ok := findUsageWindow(quiet.Windows, creditMetricLabels[totalCreditMetric])
				if !ok || paid.Used != 20 {
					t.Fatalf("fixture did not return old billing headroom: %+v", quiet.Windows)
				}
			})
		}
	})

	t.Run("B-commits-revocation-while-A-waits-for-signing", func(t *testing.T) {
		var (
			armSigning           atomic.Bool
			stateGetSeen         atomic.Bool
			afterStateGetNow     atomic.Int32
			revokedDuringSigning atomic.Bool
			signingCASMu         sync.Mutex
			signingCAS           sdk.StateCASResult
			pendingRevokeCAS     sdk.StateCASRequest
			sharedRef            *sharedStateStore
		)
		fixedNow := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
		nowA := func() time.Time {
			if armSigning.Load() && stateGetSeen.Load() && afterStateGetNow.Add(1) == 2 {
				res := sharedRef.cas(pendingRevokeCAS)
				signingCASMu.Lock()
				signingCAS = res
				signingCASMu.Unlock()
				revokedDuringSigning.Store(true)
			}
			return fixedNow
		}
		store, fxA, fxB, cred, scope, setBilling, _, takeCalls := newSharedFixture(t, "acc-c33-shared-signing", nowA)
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA := readUsage(t, fxA, scope, &cred, "1")
		store.applyUsageCAS(t, uA.StateCAS)

		setBilling(fullCreditsBody, 1000)
		uB := readUsage(t, fxB, scope, &cred, "2")
		if uB.ReadDeferred || uB.StateCAS == nil || uB.StateCAS.Version != "1" {
			t.Fatalf("expected B revocation StateCAS at version 1, got %+v", uB)
		}
		sharedRef = store
		pendingRevokeCAS = *uB.StateCAS
		fxA.mu.Lock()
		fxA.onHostCall = func(method string) {
			if armSigning.Load() && method == sdk.MethodStateGet {
				stateGetSeen.Store(true)
			}
		}
		fxA.mu.Unlock()
		armSigning.Store(true)

		eFrame, out := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		signingCASMu.Lock()
		gotCAS := signingCAS
		signingCASMu.Unlock()
		if !revokedDuringSigning.Load() || !gotCAS.Swapped || gotCAS.Version != "2" {
			t.Fatalf("fixture did not commit B revocation during A signing: triggered=%v cas=%+v", revokedDuringSigning.Load(), gotCAS)
		}
		assertAdmissionHandoff(t, "B-revoked-during-A-signing", eFrame, out, takeCalls())
	})

	t.Run("B-commits-revocation-while-A-waits-for-network-proxy", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, _, takeCalls := newSharedFixture(t, "acc-c33-shared-proxy", nil)
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA := readUsage(t, fxA, scope, &cred, "1")
		store.applyUsageCAS(t, uA.StateCAS)

		setBilling(fullCreditsBody, 1000)
		var revokedDuringProxy atomic.Bool
		fxA.mu.Lock()
		fxA.onHostCall = func(method string) {
			if method == sdk.MethodNetworkProxy && revokedDuringProxy.CompareAndSwap(false, true) {
				uB := readUsage(t, fxB, scope, &cred, "2")
				store.applyUsageCAS(t, uB.StateCAS)
			}
		}
		fxA.mu.Unlock()

		eFrame, out := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		if !revokedDuringProxy.Load() {
			t.Fatal("fixture did not trigger B revocation during A network.proxy")
		}
		assertAdmissionHandoff(t, "B-revoked-during-A-network-proxy", eFrame, out, takeCalls())
	})

	t.Run("warm-A-same-day-denial-preserved-despite-newer-durable-positive-from-B", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, _, takeCalls := newSharedFixture(t, "acc-c33-shared-warm-denial", nil)
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA1 := readUsage(t, fxA, scope, &cred, "1")
		store.applyUsageCAS(t, uA1.StateCAS)

		// A observes 100% total credits and records warm same-day denial, while its revocation CAS is not committed.
		setBilling(fullCreditsBody, 1000)
		uADeny := readUsage(t, fxA, scope, &cred, "2")
		if uADeny.ReadDeferred || uADeny.StateCAS == nil || uADeny.StateCAS.Version != "1" {
			t.Fatalf("expected A revocation StateCAS at version 1, got %+v", uADeny)
		}

		// B commits a newer durable positive record at version 2 (updated paid_resets_at).
		setBilling(newerHeadroomBody, 1000)
		uBPos := readUsage(t, fxB, scope, &cred, "3")
		if uBPos.ReadDeferred || uBPos.StateCAS == nil || uBPos.StateCAS.Version != "1" {
			t.Fatalf("expected B positive StateCAS at version 1, got %+v", uBPos)
		}
		store.applyUsageCAS(t, uBPos.StateCAS)
		ent, ok := store.get(paidDownshiftStateKey)
		if !ok || ent.version != 2 {
			t.Fatalf("expected shared store at version 2 after B positive commit, got ok=%v ver=%d", ok, ent.version)
		}

		eA, outA := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		assertAdmissionHandoff(t, "warm-A-denial-over-newer-durable-positive", eA, outA, takeCalls())
	})

	t.Run("benefit-only-preserved-after-B-commits-revocation", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, _, takeCalls := newSharedFixture(t, "acc-c33-shared-benefit-only", nil)
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA := readUsage(t, fxA, scope, &cred, "1")
		store.applyUsageCAS(t, uA.StateCAS)

		setBilling(fullCreditsBody, 1000)
		uB := readUsage(t, fxB, scope, &cred, "2")
		store.applyUsageCAS(t, uB.StateCAS)

		// Refresh A with fresh benefit headroom while paid credits stay exhausted.
		setBilling(fullCreditsBody, 100)
		uARefresh := readUsage(t, fxA, scope, &cred, "3")
		if uARefresh.ReadDeferred || uARefresh.StateCAS == nil || uARefresh.StateCAS.Version != "2" ||
			!bytes.Equal(uARefresh.StateCAS.Value, uB.StateCAS.Value) {
			t.Fatalf("expected byte-equal denial renewal StateCAS at version 2 on confirmed 100%% paid, got %+v", uARefresh)
		}
		store.applyUsageCAS(t, uARefresh.StateCAS)
		eBen, _ := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731:benefit")
		var benRes sdk.ExecuteResult
		_ = json.Unmarshal(eBen.Result, &benRes)
		if eBen.Error != nil || benRes.Status != 200 || !slices.Equal(takeCalls(), []string{"benefit"}) {
			t.Fatalf(":benefit alias must remain usable on fresh benefit balance after paid revocation, err=%v res=%+v", eBen.Error, benRes)
		}
		eAuto, outAuto := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		assertAdmissionHandoff(t, "latched-auto-still-blocked-after-revocation", eAuto, outAuto, takeCalls())
	})
}

func TestCodeArtsSharedStoreNoRecordDenialC33(t *testing.T) {
	const (
		headroomBody        = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
		tighterHeadroomBody = `{"code":0,"data":{"end_date":"2026-11-24T03:10:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`
		fullCreditsBody     = `{"code":0,"data":{"end_date":"2026-12-24T00:00:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`
	)
	headroomResetsAt := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).UnixMilli()
	tighterResetsAt := time.Date(2026, 11, 24, 3, 10, 0, 0, time.UTC).UnixMilli()

	newFixture := func(t *testing.T, account string) (
		store *sharedStateStore,
		fxA *testHarness,
		fxB *testHarness,
		cred CodeArtsCredential,
		scope sdk.Scope,
		setBilling func(stats string, used int64, balFail bool),
		setCatalog func(gatewayBody, builtinBody string),
		setOnStats func(fn func() string),
		setRefuse func(code string),
		makeModule func() sdk.Module,
		takeCalls func() []string,
	) {
		t.Helper()
		var (
			mu                sync.Mutex
			now               = time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC) // 11:00 Beijing
			statsBody         = headroomBody
			balanceUsed       = int64(100)
			balanceFail       = false
			gatewayBody       = `{"result":{"models":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"glm-5.3-flash","model_name":"GLM 5.3 Flash"}]}}`
			builtinBody       = `{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"},{"model_id":"glm-5.3-flash","model_name":"GLM 5.3 Flash"},{"model_id":"paid-only-model","model_name":"Paid Only"}]}`
			onStats           func() string
			refuseBenefitCode = ""
			chatCalls         []string
		)
		makeModule = func() sdk.Module {
			return NewModule(ModuleOptions{
				Endpoints: testEndpoints(),
				Now: func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return now
				},
				HTTPFactory: func(string) (Doer, func(), error) {
					return testDoer(func(req *http.Request) (*http.Response, error) {
						u := req.URL.String()
						switch {
						case strings.Contains(u, "/api/v1/gateway/config"):
							mu.Lock()
							body := gatewayBody
							mu.Unlock()
							return makeResponse(200, body, "application/json", nil), nil
						case strings.Contains(u, "/api/v1/benefit/claim"):
							return makeResponse(200, `{"error_code":"0000","error_msg":"ok"}`, "application/json", nil), nil
						case strings.Contains(u, "/v1/model/builtin"):
							mu.Lock()
							body := builtinBody
							mu.Unlock()
							return makeResponse(200, body, "application/json", nil), nil
						case strings.Contains(u, "/v1/agents"):
							return makeResponse(200, `{"agents":[]}`, "application/json", nil), nil
						case strings.Contains(u, "/snap-manager/v1/statistics/plugin"):
							mu.Lock()
							hook := onStats
							body := statsBody
							mu.Unlock()
							if hook != nil {
								body = hook()
							}
							return makeResponse(200, body, "application/json", nil), nil
						case strings.Contains(u, "/api/v1/user/tokens/balance"):
							mu.Lock()
							used := balanceUsed
							fail := balanceFail
							mu.Unlock()
							if fail {
								return makeResponse(500, `{"error_code":"5000"}`, "application/json", nil), nil
							}
							return makeResponse(200, fmt.Sprintf(`{"error_code":"0000","result":{"daily_token_limit":1000,"daily_tokens_used":%d}}`, used), "application/json", nil), nil
						case strings.Contains(u, "/api/v2/chat/completions"):
							mt := req.Header.Get("maas_type")
							mu.Lock()
							chatCalls = append(chatCalls, mt)
							refuse := refuseBenefitCode
							mu.Unlock()
							if mt == "benefit" && refuse != "" {
								return makeResponse(404, fmt.Sprintf(`{"error_code":%q,"error_msg":"benefit not found"}`, refuse), "application/json", nil), nil
							}
							return makeResponse(200, `{"choices":[{"message":{"content":"ok"}}]}`, "application/json", nil), nil
						default:
							return makeResponse(404, `{}`, "application/json", nil), nil
						}
					}), func() {}, nil
				},
			})
		}
		store = newSharedStateStore()
		fxA = newTestHarnessWithStore(t, makeModule(), store)
		fxB = newTestHarnessWithStore(t, makeModule(), store)
		cred = sampleSTSCred(t, "mainland")
		scope = sdk.Scope{Provider: CodeArtsProvider, Account: account, Generation: 1}
		setBilling = func(stats string, used int64, balFail bool) {
			mu.Lock()
			statsBody = stats
			balanceUsed = used
			balanceFail = balFail
			mu.Unlock()
		}
		setCatalog = func(gw, bi string) {
			mu.Lock()
			gatewayBody = gw
			builtinBody = bi
			mu.Unlock()
		}
		setOnStats = func(fn func() string) {
			mu.Lock()
			onStats = fn
			mu.Unlock()
		}
		setRefuse = func(code string) {
			mu.Lock()
			refuseBenefitCode = code
			mu.Unlock()
		}
		takeCalls = func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := append([]string(nil), chatCalls...)
			chatCalls = nil
			return out
		}
		return store, fxA, fxB, cred, scope, setBilling, setCatalog, setOnStats, setRefuse, makeModule, takeCalls
	}

	readUsage := func(t *testing.T, fx *testHarness, scope sdk.Scope, cred *CodeArtsCredential, rev string) sdk.UsageResult {
		t.Helper()
		frame, _ := fx.invoke(sdk.MethodProviderUsage, scope, sdk.UsageRequest{Revision: rev}, cred)
		if frame.Error != nil {
			t.Fatalf("usage rev %s failed: %v", rev, frame.Error)
		}
		var res sdk.UsageResult
		if err := json.Unmarshal(frame.Result, &res); err != nil {
			t.Fatalf("unmarshal usage rev %s: %v", rev, err)
		}
		return res
	}

	execModel := func(fx *testHarness, scope sdk.Scope, cred *CodeArtsCredential, model string) (sdk.Frame, []byte) {
		return fx.invoke(sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{
			Protocol: "chat",
			Model:    model,
			Body:     rawJSON(map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}),
		}, cred)
	}

	assertEmptyDenialCAS := func(t *testing.T, label string, res sdk.UsageResult, wantVersion string) {
		t.Helper()
		if res.ReadDeferred || res.StateCAS == nil || res.StateCAS.Key != paidDownshiftStateKey || res.StateCAS.Version != wantVersion {
			t.Fatalf("%s: expected non-deferred denial StateCAS at version %q, got %+v", label, wantVersion, res)
		}
		var rec paidDownshiftRecord
		if err := json.Unmarshal(res.StateCAS.Value, &rec); err != nil {
			t.Fatalf("%s: unmarshal denial payload: %v", label, err)
		}
		if rec.Day != "2026-11-24" || rec.PaidResetsAt != nil || len(rec.RegularModels) != 0 {
			t.Fatalf("%s: unexpected denial payload: %+v", label, rec)
		}
	}

	assertAdmitCAS := func(t *testing.T, label string, res sdk.UsageResult, wantVersion string, wantResetsAt int64, wantModels []string) {
		t.Helper()
		if res.ReadDeferred || res.StateCAS == nil || res.StateCAS.Key != paidDownshiftStateKey || res.StateCAS.Version != wantVersion {
			t.Fatalf("%s: expected non-deferred readmission StateCAS at version %q, got %+v", label, wantVersion, res)
		}
		var rec paidDownshiftRecord
		if err := json.Unmarshal(res.StateCAS.Value, &rec); err != nil {
			t.Fatalf("%s: unmarshal readmission payload: %v", label, err)
		}
		if rec.Day != "2026-11-24" || rec.PaidResetsAt == nil || *rec.PaidResetsAt != wantResetsAt || !slices.Equal(rec.RegularModels, wantModels) {
			t.Fatalf("%s: unexpected readmission payload: %+v (want models=%v)", label, rec, wantModels)
		}
	}

	t.Run("no-record-B-confirms-100-denies-warm-A-noBenefit-and-forcedPaid", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, _, _, setRefuse, makeModule, takeCalls := newFixture(t, "acc-c33-no-record-denial")
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		// Warm A confirms paid headroom with fresh benefit (10%): no quota.paid-downshift record is written.
		uA := readUsage(t, fxA, scope, &cred, "1")
		if uA.StateCAS != nil {
			t.Fatalf("expected nil StateCAS with fresh benefit headroom, got %+v", uA.StateCAS)
		}
		if _, ok := store.get(paidDownshiftStateKey); ok {
			t.Fatal("shared store must remain empty before exhaustion")
		}

		// Warm A memoizes st.noBenefit[glm-5.3-flash] while paid headroom is active and store stays empty.
		setRefuse("InferHub.APIG.0101.404")
		ePrime, _ := execModel(fxA, scope, &cred, "glm-5.3-flash")
		var primeRes sdk.ExecuteResult
		_ = json.Unmarshal(ePrime.Result, &primeRes)
		if calls := takeCalls(); ePrime.Error != nil || primeRes.Status != 200 || !slices.Equal(calls, []string{"benefit", ""}) {
			t.Fatalf("expected initial noBenefit paid fallback before exhaustion, err=%v status=%d calls=%v", ePrime.Error, primeRes.Status, calls)
		}

		// Cold B observes confirmed 100% paid while no quota.paid-downshift record exists.
		setBilling(fullCreditsBody, 100, false)
		uB := readUsage(t, fxB, scope, &cred, "2")
		if uB.StateCAS == nil {
			t.Errorf("expected B to publish durable denial StateCAS on confirmed 100%% paid without prior record, got nil")
		} else {
			assertEmptyDenialCAS(t, "B-no-record-100-paid", uB, "0")
			store.applyUsageCAS(t, uB.StateCAS)
		}

		// Repeated confirmed 100% reads on B and a cold worker C renew the byte-equal denial CAS to bump version.
		if uB.StateCAS != nil {
			uBRepeat := readUsage(t, fxB, scope, &cred, "3")
			assertEmptyDenialCAS(t, "B-repeat-100-paid-renew", uBRepeat, "1")
			if !bytes.Equal(uBRepeat.StateCAS.Value, uB.StateCAS.Value) {
				t.Fatalf("repeat denial CAS must be byte-equal: got %s want %s", uBRepeat.StateCAS.Value, uB.StateCAS.Value)
			}
			store.applyUsageCAS(t, uBRepeat.StateCAS)

			fxCold := newTestHarnessWithStore(t, makeModule(), store)
			uColdRepeat := readUsage(t, fxCold, scope, &cred, "4")
			assertEmptyDenialCAS(t, "cold-repeat-100-paid-renew", uColdRepeat, "2")
			if !bytes.Equal(uColdRepeat.StateCAS.Value, uB.StateCAS.Value) {
				t.Fatalf("cold repeat denial CAS must be byte-equal: got %s want %s", uColdRepeat.StateCAS.Value, uB.StateCAS.Value)
			}
			store.applyUsageCAS(t, uColdRepeat.StateCAS)
		}

		// Warm A with memoized noBenefit must hand off with 0 HTTP POSTs.
		eNoBen, outNoBen := execModel(fxA, scope, &cred, "glm-5.3-flash")
		assertAdmissionHandoff(t, "warm-A-noBenefit-after-B-denial", eNoBen, outNoBen, takeCalls())

		// Preserved lanes on the denied store: paid-only, :benefit alias, and bare benefit when benefit succeeds.
		ePaidOnly, _ := execModel(fxA, scope, &cred, "paid-only-model")
		var paidOnlyRes sdk.ExecuteResult
		_ = json.Unmarshal(ePaidOnly.Result, &paidOnlyRes)
		if calls := takeCalls(); ePaidOnly.Error != nil || paidOnlyRes.Status != 200 || !slices.Equal(calls, []string{""}) {
			t.Fatalf("paid-only model must still dispatch after no-record denial, err=%v res=%+v calls=%v", ePaidOnly.Error, paidOnlyRes, calls)
		}
		setRefuse("")
		eAlias, _ := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731:benefit")
		var aliasRes sdk.ExecuteResult
		_ = json.Unmarshal(eAlias.Result, &aliasRes)
		if calls := takeCalls(); eAlias.Error != nil || aliasRes.Status != 200 || !slices.Equal(calls, []string{"benefit"}) {
			t.Fatalf(":benefit alias must remain usable after no-record denial, err=%v res=%+v calls=%v", eAlias.Error, aliasRes, calls)
		}
		eBareBen, _ := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		var bareBenRes sdk.ExecuteResult
		_ = json.Unmarshal(eBareBen.Result, &bareBenRes)
		if calls := takeCalls(); eBareBen.Error != nil || bareBenRes.Status != 200 || !slices.Equal(calls, []string{"benefit"}) {
			t.Fatalf("bare benefit must remain unlatched after empty-model denial, err=%v res=%+v calls=%v", eBareBen.Error, bareBenRes, calls)
		}

		// Warm A with inline benefit refusal (forcedPaid) must stop after the benefit POST with 0 paid POSTs.
		setRefuse("InferHub.APIG.0101.404")
		eForced, outForced := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		var forcedRes sdk.ExecuteResult
		_ = json.Unmarshal(eForced.Result, &forcedRes)
		forcedCalls := takeCalls()
		if eForced.Error != nil || forcedRes.Outcome != "not-started" || forcedRes.Status != http.StatusTooManyRequests ||
			forcedRes.Refusal == nil || forcedRes.Refusal.Facts.Phase != "admission" || len(outForced) != 0 ||
			!slices.Equal(forcedCalls, []string{"benefit"}) {
			t.Fatalf("warm A forcedPaid after B denial must hand off without paid POST, err=%v res=%+v calls=%v emitted=%t", eForced.Error, forcedRes, forcedCalls, len(outForced) != 0)
		}

		setRefuse("")

		// Fresh paid headroom upgrades the empty-model denial once, skips repeat writes,
		// persists tightened end_date updates, restores warm A paid fallback, and keeps cold workers fail-closed.
		if uB.StateCAS != nil {
			setBilling(headroomBody, 100, false)
			uReadmit := readUsage(t, fxA, scope, &cred, "5")
			assertAdmitCAS(t, "A-readmit-empty-model-denial", uReadmit, "3", headroomResetsAt, []string{})
			store.applyUsageCAS(t, uReadmit.StateCAS)

			uReadmitRepeat := readUsage(t, fxA, scope, &cred, "6")
			if uReadmitRepeat.ReadDeferred || uReadmitRepeat.StateCAS != nil {
				t.Fatalf("repeat Usage after readmission must skip StateCAS, got %+v", uReadmitRepeat)
			}

			setBilling(tighterHeadroomBody, 100, false)
			uTighter := readUsage(t, fxA, scope, &cred, "7")
			assertAdmitCAS(t, "A-tighten-empty-model-resets-at", uTighter, "4", tighterResetsAt, []string{})
			store.applyUsageCAS(t, uTighter.StateCAS)

			eRestored, _ := execModel(fxA, scope, &cred, "glm-5.3-flash")
			var restoredRes sdk.ExecuteResult
			_ = json.Unmarshal(eRestored.Result, &restoredRes)
			if calls := takeCalls(); eRestored.Error != nil || restoredRes.Status != 200 || !slices.Equal(calls, []string{""}) {
				t.Fatalf("expected noBenefit paid fallback to succeed after readmission, err=%v res=%+v calls=%v", eRestored.Error, restoredRes, calls)
			}

			fxColdNoUsage := newTestHarnessWithStore(t, makeModule(), store)
			if mFrame, _ := fxColdNoUsage.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
				t.Fatalf("models cold D failed: %v", mFrame.Error)
			}
			setRefuse("InferHub.APIG.0101.404")
			eColdNoUsage, outColdNoUsage := execModel(fxColdNoUsage, scope, &cred, "deepseek-v4-flash-0731")
			var coldNoUsageRes sdk.ExecuteResult
			_ = json.Unmarshal(eColdNoUsage.Result, &coldNoUsageRes)
			coldNoUsageCalls := takeCalls()
			if eColdNoUsage.Error != nil || coldNoUsageRes.Outcome != "not-started" || coldNoUsageRes.Status != http.StatusTooManyRequests ||
				coldNoUsageRes.Refusal == nil || coldNoUsageRes.Refusal.Facts.Phase != "admission" || len(outColdNoUsage) != 0 ||
				!slices.Equal(coldNoUsageCalls, []string{"benefit"}) {
				t.Fatalf("cold worker without Usage must stay fail-closed after empty-model readmission, err=%v res=%+v calls=%v emitted=%t",
					eColdNoUsage.Error, coldNoUsageRes, coldNoUsageCalls, len(outColdNoUsage) != 0)
			}
		}
	})

	t.Run("no-record-B-commits-denial-during-A-forcedPaid-proxy", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, _, _, setRefuse, _, takeCalls := newFixture(t, "acc-c33-no-record-proxy")
		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA := readUsage(t, fxA, scope, &cred, "1")
		if uA.StateCAS != nil {
			t.Fatalf("expected nil StateCAS with fresh benefit headroom, got %+v", uA.StateCAS)
		}

		setBilling(fullCreditsBody, 100, false)
		setRefuse("InferHub.APIG.0101.404")
		var (
			proxyCalls  atomic.Int32
			triggered   atomic.Bool
			publishedOK atomic.Bool
		)
		fxA.mu.Lock()
		fxA.onHostCall = func(method string) {
			// 1st network.proxy is Attempt 0 (benefit); 2nd is Attempt 1 (forcedPaid) right before beforeDo.
			if method == sdk.MethodNetworkProxy && proxyCalls.Add(1) == 2 && triggered.CompareAndSwap(false, true) {
				uB := readUsage(t, fxB, scope, &cred, "2")
				if uB.StateCAS != nil {
					assertEmptyDenialCAS(t, "B-during-forcedPaid-proxy", uB, "0")
					store.applyUsageCAS(t, uB.StateCAS)
					publishedOK.Store(true)
				}
			}
		}
		fxA.mu.Unlock()

		eFrame, out := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		if !triggered.Load() {
			t.Fatal("fixture did not reach Attempt 1 forcedPaid network.proxy")
		}
		if !publishedOK.Load() {
			t.Errorf("B did not publish denial StateCAS during A forcedPaid network.proxy")
		}
		var res sdk.ExecuteResult
		_ = json.Unmarshal(eFrame.Result, &res)
		calls := takeCalls()
		if eFrame.Error != nil || res.Outcome != "not-started" || res.Status != http.StatusTooManyRequests ||
			res.Refusal == nil || res.Refusal.Facts.Phase != "admission" || len(out) != 0 ||
			!slices.Equal(calls, []string{"benefit"}) {
			t.Fatalf("B denial during A forcedPaid network.proxy must block paid POST, err=%v res=%+v calls=%v emitted=%t", eFrame.Error, res, calls, len(out) != 0)
		}
	})

	t.Run("readmit-filters-removed-catalog-models", func(t *testing.T) {
		// Case 1: all persisted models removed from catalog -> readmitPaid path writes regular_models:[].
		store, fxA, _, cred, scope, setBilling, _, _, _, makeModule, _ := newFixture(t, "acc-c33-readmit-filter-all")
		deniedAllRemoved, err := marshalPaidDownshiftRecord("2026-11-24", map[string]bool{"removed-flash-2026": true}, false, 0)
		if err != nil {
			t.Fatalf("marshal denial record: %v", err)
		}
		store.mu.Lock()
		store.entries[paidDownshiftStateKey] = storedEntry{version: 1, body: deniedAllRemoved}
		store.mu.Unlock()

		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		setBilling(headroomBody, 100, false)
		uReadmitAll := readUsage(t, fxA, scope, &cred, "1")
		assertAdmitCAS(t, "readmit-filters-all-removed-models", uReadmitAll, "1", headroomResetsAt, []string{})
		store.applyUsageCAS(t, uReadmitAll.StateCAS)

		// Cold worker loading the readmitted record must not inherit removed-flash-2026.
		fxCold := newTestHarnessWithStore(t, makeModule(), store)
		uCold := readUsage(t, fxCold, scope, &cred, "2")
		if uCold.ReadDeferred || uCold.StateCAS != nil {
			t.Fatalf("cold Usage after filtered readmit must skip redundant StateCAS, got %+v", uCold)
		}

		// Case 2: partial catalog removal (one removed from catalog, one demoted to benefit-only, one retained)
		// -> wantDownshift readmit path keeps only the currently catalog-eligible regular model.
		store2, fxA2, _, cred2, scope2, setBilling2, setCatalog2, _, _, _, _ := newFixture(t, "acc-c33-readmit-filter-partial")
		deniedPartial, err := marshalPaidDownshiftRecord("2026-11-24", map[string]bool{
			"benefit-only-flash":     true,
			"deepseek-v4-flash-0731": true,
			"removed-flash-2026":     true,
		}, false, 0)
		if err != nil {
			t.Fatalf("marshal partial denial record: %v", err)
		}
		store2.mu.Lock()
		store2.entries[paidDownshiftStateKey] = storedEntry{version: 1, body: deniedPartial}
		store2.mu.Unlock()

		setCatalog2(
			`{"result":{"models":[{"model_id":"benefit-only-flash","model_name":"Benefit Only"},{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}}`,
			`{"builtinModels":[{"model_id":"deepseek-v4-flash-0731","model_name":"DeepSeek V4 Flash"}]}`,
		)
		if mFrame, _ := fxA2.invoke(sdk.MethodProviderModels, scope2, sdk.ModelsRequest{}, &cred2); mFrame.Error != nil {
			t.Fatalf("models A2 failed: %v", mFrame.Error)
		}
		setBilling2(headroomBody, 100, false)
		uReadmitPartial := readUsage(t, fxA2, scope2, &cred2, "1")
		assertAdmitCAS(t, "readmit-filters-partial-removed-models", uReadmitPartial, "1", headroomResetsAt, []string{"deepseek-v4-flash-0731"})
	})

	t.Run("stale-readmit-at-denial-v1-blocked-by-newer-100-renewal", func(t *testing.T) {
		cases := []struct {
			name       string
			account    string
			seedModels map[string]bool
			wantModels []string
		}{
			{
				name:       "empty-model-denial-v1",
				account:    "acc-c33-cas-order-empty",
				seedModels: nil,
				wantModels: []string{},
			},
			{
				name:       "latched-model-denial-v1",
				account:    "acc-c33-cas-order-latched",
				seedModels: map[string]bool{"deepseek-v4-flash-0731": true},
				wantModels: []string{"deepseek-v4-flash-0731"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store, fxA, fxB, cred, scope, setBilling, _, _, setRefuse, makeModule, takeCalls := newFixture(t, tc.account)
				denialV1, err := marshalPaidDownshiftRecord("2026-11-24", tc.seedModels, false, 0)
				if err != nil {
					t.Fatalf("marshal denial v1: %v", err)
				}
				store.mu.Lock()
				store.entries[paidDownshiftStateKey] = storedEntry{version: 1, body: denialV1}
				store.mu.Unlock()

				if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
					t.Fatalf("models A failed: %v", mFrame.Error)
				}
				// A reads denial v1 + 20% headroom, preparing a readmit CAS against v1 (not yet committed).
				setBilling(headroomBody, 100, false)
				uA := readUsage(t, fxA, scope, &cred, "1")
				assertAdmitCAS(t, "A-stale-readmit-at-v1", uA, "1", headroomResetsAt, tc.wantModels)

				// B reads denial v1 + newer confirmed 100%, emits byte-equal denial renewal CAS at v1, and commits v1 -> v2.
				setBilling(fullCreditsBody, 100, false)
				uB := readUsage(t, fxB, scope, &cred, "2")
				if uB.ReadDeferred || uB.StateCAS == nil || uB.StateCAS.Key != paidDownshiftStateKey ||
					uB.StateCAS.Version != "1" || !bytes.Equal(uB.StateCAS.Value, denialV1) {
					t.Fatalf("B newer 100%% must emit byte-equal denial renewal CAS at v1, got %+v", uB)
				}
				casB := store.cas(*uB.StateCAS)
				if !casB.Swapped || casB.Version != "2" {
					t.Fatalf("expected B byte-equal denial renewal to bump v1->v2, got %+v", casB)
				}

				// A's stale readmit CAS expecting v1 must now conflict against v2 (matching host compareStoreState(..., false)).
				casA := store.cas(*uA.StateCAS)
				if casA.Swapped || casA.Version != "2" {
					t.Fatalf("A stale readmit at v1 must conflict after B v1->v2 denial renewal, got %+v", casA)
				}
				ent, ok := store.get(paidDownshiftStateKey)
				if !ok || ent.version != 2 || !bytes.Equal(ent.body, denialV1) {
					t.Fatalf("store must stay denied at v2, got ok=%v ver=%d body=%s", ok, ent.version, ent.body)
				}

				// Execution on warm A stays fail-closed (0 paid POSTs).
				setRefuse("InferHub.APIG.0101.404")
				eA, outA := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
				var resA sdk.ExecuteResult
				_ = json.Unmarshal(eA.Result, &resA)
				callsA := takeCalls()
				wantCalls := []string{"benefit"}
				if len(tc.seedModels) > 0 {
					wantCalls = nil
				}
				if eA.Error != nil || resA.Outcome != "not-started" || resA.Status != http.StatusTooManyRequests ||
					resA.Refusal == nil || resA.Refusal.Facts.Phase != "admission" || len(outA) != 0 ||
					!slices.Equal(callsA, wantCalls) {
					t.Fatalf("warm A must stay fail-closed after blocked readmit, err=%v res=%+v calls=%v want=%v emitted=%t",
						eA.Error, resA, callsA, wantCalls, len(outA) != 0)
				}

				// A subsequent genuinely newer headroom read on C observes v2 and readmits cleanly (v2 -> v3).
				fxC := newTestHarnessWithStore(t, makeModule(), store)
				setBilling(headroomBody, 100, false)
				uC := readUsage(t, fxC, scope, &cred, "3")
				assertAdmitCAS(t, "C-fresh-readmit-at-v2", uC, "2", headroomResetsAt, tc.wantModels)
				store.applyUsageCAS(t, uC.StateCAS)
			})
		}

		t.Run("pre-vendor-state-get-blocks-stale-20-after-B-v0-to-v1-denial", func(t *testing.T) {
			store, fxA, fxB, cred, scope, setBilling, _, setOnStats, _, _, _ := newFixture(t, "acc-c33-pre-vendor-cas")
			if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
				t.Fatalf("models A failed: %v", mFrame.Error)
			}
			setBilling(headroomBody, 1000, false)
			var triggered atomic.Bool
			setOnStats(func() string {
				if triggered.CompareAndSwap(false, true) {
					// While A is inside statistics/plugin (after A's pre-vendor StateGet at v0),
					// B observes confirmed 100% and commits v0 -> v1 denial.
					setOnStats(nil)
					setBilling(fullCreditsBody, 100, false)
					uB := readUsage(t, fxB, scope, &cred, "2")
					assertEmptyDenialCAS(t, "B-during-A-stats", uB, "0")
					store.applyUsageCAS(t, uB.StateCAS)
					setBilling(headroomBody, 1000, false)
				}
				return headroomBody
			})
			uA := readUsage(t, fxA, scope, &cred, "1")
			if !triggered.Load() {
				t.Fatal("fixture did not trigger B denial during A statistics/plugin")
			}
			if uA.StateCAS == nil || uA.StateCAS.Version != "0" {
				t.Fatalf("A must anchor StateCAS to pre-vendor version 0, got %+v", uA)
			}
			casA := store.cas(*uA.StateCAS)
			if casA.Swapped || casA.Version != "1" {
				t.Fatalf("A stale 20%% downshift at v0 must conflict against B v1 denial, got %+v", casA)
			}
		})
	})

	t.Run("unknown-free-aside-expired-and-intl-without-record-skip-CAS", func(t *testing.T) {
		store, _, fxB, cred, scope, setBilling, _, _, _, _, _ := newFixture(t, "acc-c33-no-record-unknown")
		intlCred := sampleSTSCred(t, "international")
		cases := []struct {
			name        string
			cred        *CodeArtsCredential
			stats       string
			balFail     bool
			wantError   bool
			wantUnknown string
		}{
			{
				name:    "free-unknown-benefit",
				cred:    &cred,
				stats:   `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`,
				balFail: true,
			},
			{
				name:  "free-fresh-benefit",
				cred:  &cred,
				stats: `{"code":0,"data":{"package":{"name":"Free"},"metrics":[]}}`,
			},
			{
				name:  "aside-only-100-percent",
				cred:  &cred,
				stats: `{"code":0,"data":{"package":{"name":"Basic"},"metrics":[{"name":"usageBasicPackageCredit","package_credit_amount":500,"package_credit_remain":0}]}}`,
			},
			{
				name:  "expired-dated-credit-with-headroom",
				cred:  &cred,
				stats: `{"code":0,"data":{"end_date":"2026-11-24T02:59:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":800}]}}`,
			},
			{
				name:  "expired-dated-credit-at-100",
				cred:  &cred,
				stats: `{"code":0,"data":{"end_date":"2026-11-24T02:59:00Z","package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":0}]}}`,
			},
			{
				name:        "missing-credit-remain-unknown",
				cred:        &cred,
				stats:       `{"code":0,"data":{"package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000}]}}`,
				wantUnknown: creditMetricLabels[totalCreditMetric],
			},
			{
				name:        "malformed-credit-remain-unknown",
				cred:        &cred,
				stats:       `{"code":0,"data":{"package":{"name":"Pro"},"metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":1000,"package_credit_remain":"bad"}]}}`,
				wantUnknown: creditMetricLabels[totalCreditMetric],
			},
			{
				name:        "missing-token-used-unknown",
				cred:        &cred,
				stats:       `{"code":0,"data":{"package":{"name":"Token","is_token_package":true},"metrics":[{"package_token_amount":1000}]}}`,
				wantUnknown: "Tokens",
			},
			{
				name:        "malformed-token-used-unknown",
				cred:        &cred,
				stats:       `{"code":0,"data":{"package":{"name":"Token","is_token_package":true},"metrics":[{"package_token_amount":1000,"usage_token_num":"bad"}]}}`,
				wantUnknown: "Tokens",
			},
			{
				name:      "invalid-stats-error",
				cred:      &cred,
				stats:     `{"code":500,"msg":"unknown"}`,
				wantError: true,
			},
			{
				name:  "intl-exhausted-no-benefit-channel",
				cred:  &intlCred,
				stats: fullCreditsBody,
			},
		}
		for idx, tc := range cases {
			setBilling(tc.stats, 100, tc.balFail)
			uRes := readUsage(t, fxB, scope, tc.cred, fmt.Sprintf("%d", idx+1))
			if tc.wantError && uRes.Error == "" {
				t.Fatalf("%s: expected usage error, got %+v", tc.name, uRes)
			}
			if uRes.StateCAS != nil {
				t.Fatalf("%s: expected nil StateCAS without confirmed mainland 100%% paid, got %+v", tc.name, uRes.StateCAS)
			}
			if tc.wantUnknown != "" {
				w, ok := findUsageWindow(uRes.Windows, tc.wantUnknown)
				if !ok || !w.Unknown {
					t.Fatalf("%s: expected Unknown window %q, got %+v", tc.name, tc.wantUnknown, uRes.Windows)
				}
			}
		}
		if ent, ok := store.get(paidDownshiftStateKey); ok {
			t.Fatalf("expected store to remain empty across non-confirmed cases, got %+v", ent)
		}
	})

	t.Run("prior-day-record-with-B-confirmed-100-publishes-and-renews-today-denial", func(t *testing.T) {
		store, fxA, fxB, cred, scope, setBilling, _, _, setRefuse, _, takeCalls := newFixture(t, "acc-c33-prior-day-denial")
		priorRaw, err := marshalPaidDownshift("2026-11-23", map[string]bool{"deepseek-v4-flash-0731": true}, headroomResetsAt)
		if err != nil {
			t.Fatalf("marshal prior-day record: %v", err)
		}
		store.mu.Lock()
		store.entries[paidDownshiftStateKey] = storedEntry{version: 4, body: priorRaw}
		store.mu.Unlock()

		if mFrame, _ := fxA.invoke(sdk.MethodProviderModels, scope, sdk.ModelsRequest{}, &cred); mFrame.Error != nil {
			t.Fatalf("models A failed: %v", mFrame.Error)
		}
		uA := readUsage(t, fxA, scope, &cred, "1")
		if uA.StateCAS != nil {
			t.Fatalf("expected nil StateCAS on fresh day with headroom, got %+v", uA.StateCAS)
		}

		setBilling(fullCreditsBody, 100, false)
		uB := readUsage(t, fxB, scope, &cred, "2")
		assertEmptyDenialCAS(t, "B-prior-day-100-paid", uB, "4")
		store.applyUsageCAS(t, uB.StateCAS)

		uBRepeat := readUsage(t, fxB, scope, &cred, "3")
		assertEmptyDenialCAS(t, "B-prior-day-repeat-renew", uBRepeat, "5")
		if !bytes.Equal(uBRepeat.StateCAS.Value, uB.StateCAS.Value) {
			t.Fatalf("repeat denial CAS after prior-day rollover must be byte-equal: got %s want %s", uBRepeat.StateCAS.Value, uB.StateCAS.Value)
		}
		store.applyUsageCAS(t, uBRepeat.StateCAS)

		setRefuse("InferHub.APIG.0101.404")
		eForced, outForced := execModel(fxA, scope, &cred, "deepseek-v4-flash-0731")
		var forcedRes sdk.ExecuteResult
		_ = json.Unmarshal(eForced.Result, &forcedRes)
		forcedCalls := takeCalls()
		if eForced.Error != nil || forcedRes.Outcome != "not-started" || forcedRes.Status != http.StatusTooManyRequests ||
			forcedRes.Refusal == nil || forcedRes.Refusal.Facts.Phase != "admission" || len(outForced) != 0 ||
			!slices.Equal(forcedCalls, []string{"benefit"}) {
			t.Fatalf("warm A forcedPaid after prior-day denial must hand off without paid POST, err=%v res=%+v calls=%v emitted=%t", eForced.Error, forcedRes, forcedCalls, len(outForced) != 0)
		}
	})
}

func TestRestoreToolNamesInSSELinePreservesNumericLiterals(t *testing.T) {
	line := `data: {"created":9007199254740993,"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"short"}}]}}]}`
	names := map[string]string{"short": "original"}
	out := RestoreToolNamesInSSELine(line, names)
	if !strings.Contains(out, `"name":"original"`) || !strings.Contains(out, `"created":9007199254740993`) {
		t.Fatalf("expected restored tool name and exact timestamp, got %s", out)
	}
	invalid := line + " {}"
	if out := RestoreToolNamesInSSELine(invalid, names); out != invalid {
		t.Fatalf("expected trailing JSON to prevent a rewrite, got %s", out)
	}
}

func TestExactChatUsageAccounting(t *testing.T) {
	raw := `{"usage":{"prompt_tokens":9007199254740993,"completion_tokens":3.0,"prompt_tokens_details":{"cached_tokens":9007199254740993.0}}}`
	events := parseSSEEvents("data: "+raw, decodeRewriteJSON)
	folded := CompletionFromChunks(events, nil)
	for _, usage := range []*sdk.Usage{extractChatUsage([]byte(raw)), extractSSEUsage("data: " + raw), chatUsageOf(folded)} {
		if usage == nil || usage.InputTokens != 9007199254740993 || usage.OutputTokens != 3 || usage.CachedTokens != 9007199254740993 {
			t.Errorf("unexpected usage: %+v", usage)
		}
	}
}

func TestPrepareChatBodyCapsOverRangeLimits(t *testing.T) {
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		t.Run(field, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				raw  json.Number
				want any
			}{
				{"ordinary", "42", json.Number("42")},
				{"above_cap", "65537", MaxOutputTokens},
				{"rounds_down_to_cap", "65536.000000000001", MaxOutputTokens},
				{"rounds_up_to_cap", "65535.999999999999", json.Number("65535.999999999999")},
				{"exact_cap_decimal", "65536.0", json.Number("65536.0")},
				{"positive_overflow", "1e999999999999999999999", MaxOutputTokens},
				{"negative_overflow", "-1e999999999999999999999", nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					body := map[string]any{"model": "deepseek-v4-pro-0813", "messages": []any{}, field: tc.raw}
					prepared := PrepareChatBody(body, false, "mainland")
					if tc.want == nil {
						if prepared != nil {
							t.Fatal("over-range negative limit would be forwarded")
						}
						return
					}
					if prepared == nil || prepared.Body[field] != tc.want {
						t.Fatalf("expected %v for %s, got %+v", tc.want, tc.raw, prepared)
					}
				})
			}
		})
	}
}

func TestLateInvalidSSEUsageKeepsLastValidSample(t *testing.T) {
	valid := `data: {"usage":{"prompt_tokens":9007199254740993,"completion_tokens":3.0}}`
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"fractional", `{"prompt_tokens":1.5,"completion_tokens":7}`},
		{"overflow", `{"completion_tokens":9223372036854775808}`},
		{"wrong_type", `{"cached_tokens":"10"}`},
		{"invalid_details", `{"cached_tokens":2,"prompt_tokens_details":[]}`},
		{"invalid_nested_count", `{"cached_tokens":2,"prompt_tokens_details":{"cached_tokens":1.5}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			late := `{"usage":` + tc.raw + `}`
			if usage := extractChatUsage([]byte(late)); usage != nil {
				t.Fatalf("invalid sample accepted: %+v", usage)
			}
			usage := extractSSEUsage(valid + "\n" + "data: " + late)
			if usage == nil || usage.InputTokens != 9007199254740993 || usage.OutputTokens != 3 {
				t.Fatalf("late invalid sample replaced valid usage: %+v", usage)
			}
		})
	}
}
