package opencode

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

const refusalFixtureCatalog = `{"data":[{"id":"fixture-model","type":"chat","limit":{"context":8192,"output":4096},"cost":{"text":{"input":{"price":0},"output":{"price":0}}},"api":{"chat-completions":{"base_url":"https://opencode.ai/inference/openai/v1"},"responses":{"base_url":"https://opencode.ai/inference/openai/v1"},"generate-content":{"base_url":"https://opencode.ai/inference/google/v1beta"}}}]}`

// The OpenCode Console refusal recorded in the official composer's Go-limit fixture.
const goQuotaRefusalBody = `{"type":"error","error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded"},"metadata":{"workspace":"wrk_go_limit","limitName":"5 hour"}}`

// The refusal OpenCode Console sent a Go subscriber at its weekly limit on
// 2026-12-09, with HTTP 429 and one Retry-After of 357014 seconds. Only the
// workspace is replaced.
const consoleGoLimitRefusalBody = `{"type":"error","error":{"type":"GoUsageLimitError","message":"OpenCode Go usage limit reached (weekly, resets in 4d 3h). To keep going now, turn on Use balance at https://opencode.ai/console/wrk_go_limit/go?use_balance=1 (it switches back to your Go allowance when the limit resets), or upgrade to Go Plus at https://opencode.ai/console/wrk_go_limit/go?upgrade=1."},"metadata":{"workspace":"wrk_go_limit","limitName":"weekly","product":"go","action":{"kind":"extra_usage","url":"https://opencode.ai/console/wrk_go_limit/go?use_balance=1"},"secondary":{"kind":"upgrade","url":"https://opencode.ai/console/wrk_go_limit/go?upgrade=1"}}}`

const consoleGoLimitAction = `"action":{"kind":"extra_usage","url":"https://opencode.ai/console/wrk_go_limit/go?use_balance=1"}`
const consoleGoLimitSecondary = `"secondary":{"kind":"upgrade","url":"https://opencode.ai/console/wrk_go_limit/go?upgrade=1"}`

func TestRequestPolicyOriginalFinalRefusal(t *testing.T) {
	for _, test := range []struct {
		name       string
		retryAfter []string
		refused    bool
	}{
		{"single timing", []string{"3600"}, true},
		{"identical timing", []string{"3600", "3600"}, true},
		{"conflicting timing", []string{"3600", "7200"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sends atomic.Int32
			server := newZenFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				if serveFixtureGoCatalog(writer, request) {
					return
				}
				sends.Add(1)
				for _, value := range test.retryAfter {
					writer.Header().Add("Retry-After", value)
				}
				writer.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(writer, goQuotaRefusalBody)
			})
			defer server.Close()
			harness := newHarness(t, ModuleOptions{Endpoints: Endpoints{Console: server.URL, Inference: server.URL},
				HTTPFactory: func(string) (Doer, func(), error) { return server.Client(), nil, nil }})
			credentials := Credentials{Access: "fixture-access", Refresh: "fixture-refresh", UserID: "fixture-user", Email: "fixture@example.invalid", Expires: time.Now().Add(time.Hour)}
			frame, body := harness.invoke(sdk.MethodProviderExecute, sdk.Scope{Provider: ProviderGo, Account: credentials.AccountID(ProviderGo), Generation: 1},
				sdk.ExecuteRequest{Protocol: "chat", Model: Models()[0].ID, Body: raw(map[string]any{"model": Models()[0].ID, "messages": []any{}})}, raw(credentials))
			var final sdk.ExecuteResult
			if frame.Error != nil || json.Unmarshal(frame.Result, &final) != nil || final.Status != http.StatusTooManyRequests || sends.Load() != 1 {
				t.Fatalf("expected one inference attempt with the original status: error=%v result=%s sends=%d", frame.Error, frame.Result, sends.Load())
			}
			if !test.refused {
				if final.Refusal != nil || final.Outcome != "completed" || !harness.accepted[frame.ID] ||
					len(harness.headers) != 1 || string(body) != goQuotaRefusalBody ||
					!slices.Equal(harness.headers[0].Headers.Values("Retry-After"), test.retryAfter) {
					t.Fatalf("conflicting timing lost the acceptance fence or original reply: result=%s body=%s", frame.Result, body)
				}
				return
			}
			if final.Refusal == nil || final.Outcome != "not-started" || final.Refusal.Evidence != "rejected-before-effect" ||
				len(body) != 0 || len(harness.headers) != 0 || harness.accepted[frame.ID] {
				t.Fatalf("proved refusal crossed acceptance/output: result=%s body=%s", frame.Result, body)
			}
			facts := final.Refusal.Facts
			if !facts.Complete || facts.Type != "GoUsageLimitError" || facts.Message != "Go usage limit exceeded" ||
				len(facts.Headers) != 1 || facts.Headers["Retry-After"] != "3600" {
				t.Fatalf("refusal lost original facts or timing: %+v", facts)
			}
			for _, rule := range final.Refusal.Rules {
				if rule.ID == "opencode.go-limit" && rule.Scope == "model" {
					return
				}
			}
			t.Fatal("Go refusal did not confine the timed hold to the attempted model")
		})
	}
}

func TestRequestPolicyGoRefusalTimingHeaderGate(t *testing.T) {
	for _, test := range []struct {
		name     string
		header   string
		values   []string
		complete bool
	}{
		{name: "missing", header: "Retry-After", complete: true},
		{name: "single delay", header: "Retry-After", values: []string{"3600"}, complete: true},
		{name: "single HTTP date", header: "Retry-After", values: []string{"Sun, 06 Dec 2026 22:30:00 GMT"}, complete: true},
		{name: "single unparseable delay", header: "Retry-After", values: []string{"60, 120"}, complete: true},
		{name: "identical repeated delays", header: "Retry-After", values: []string{"3600", "3600"}, complete: true},
		{name: "conflicting repeated delays", header: "Retry-After", values: []string{"3600", "7200"}},
		{name: "identical reset headers", header: "X-Ratelimit-Reset-Requests", values: []string{"1h", "1h"}, complete: true},
		{name: "repeated reset headers", header: "X-Ratelimit-Reset-Requests", values: []string{"1h", "2h"}},
		{name: "third value conflicts", header: "Retry-After", values: []string{"3600", "3600", "7200"}},
		{name: "overlong delay", header: "Retry-After", values: []string{strings.Repeat("1", 257)}},
		{name: "control in delay", header: "Retry-After", values: []string{"36\t00"}},
		{name: "reflected credential", header: "Retry-After", values: []string{"fixture-access"}},
		{name: "repeated reflected credential", header: "Retry-After", values: []string{"fixture-access", "fixture-access"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := make(http.Header)
			for _, value := range test.values {
				headers.Add(test.header, value)
			}
			facts, complete := responseFailure(ProviderGo, http.StatusTooManyRequests, headers, []byte(goQuotaRefusalBody), "fixture-access")
			if complete != test.complete || facts.Complete != test.complete || facts.Type != "GoUsageLimitError" {
				t.Fatalf("wrong evidence decision for Go quota reply: complete=%v, facts complete=%v, type=%q", complete, facts.Complete, facts.Type)
			}
			got, retained := facts.Headers[test.header]
			if test.complete && len(test.values) != 0 {
				if !retained || got != test.values[0] {
					t.Fatal("admitted timing value was not preserved")
				}
			} else if retained {
				t.Fatal("absent or rejected timing header was retained")
			}
		})
	}

	headers := http.Header{"Retry-After": {"3600", "3600"}}
	for _, test := range []struct {
		name, provider, body string
		status               int
	}{
		{"wrong provider", ProviderZenPublic, goQuotaRefusalBody, 429},
		{"wrong status", ProviderGo, goQuotaRefusalBody, 503},
		{"personal credit", ProviderZen, `{"error":{"type":"CreditLimitExceeded","message":"Credit limit exceeded."}}`, 402},
		{"public free limit", ProviderZenPublic, `{"error":{"type":"FreeUsageLimitError","message":"Free usage limit reached."}}`, 429},
		{"unknown effect", ProviderGo, strings.TrimSuffix(goQuotaRefusalBody, "}") + `,"accepted":true}`, 429},
		{"truncated body", ProviderGo, strings.TrimSuffix(goQuotaRefusalBody, "}"), 429},
		{"credential in metadata", ProviderGo, strings.Replace(goQuotaRefusalBody, "wrk_go_limit", "fixture-access", 1), 429},
		{"null metadata field", ProviderGo, strings.Replace(goQuotaRefusalBody, `"wrk_go_limit"`, "null", 1), 429},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, complete := responseFailure(test.provider, test.status, headers, []byte(test.body), "fixture-access"); complete {
				t.Fatal("identical timing made an unproved reply eligible")
			}
		})
	}
}

// The live Console refusal names the product and the two offers its dialog
// opens. Those describe the spent limit, so they keep the refusal proved;
// a member that could report an effect still defeats proof.
func TestRequestPolicyConsoleGoLimitRefusalIsProved(t *testing.T) {
	for _, test := range []struct {
		name     string
		body     string
		complete bool // with one Retry-After
		repeated bool // with two identical copies
	}{
		{name: "console refusal", body: consoleGoLimitRefusalBody, complete: true, repeated: true},
		{name: "offer without a link", body: strings.Replace(consoleGoLimitRefusalBody, consoleGoLimitSecondary, `"secondary":{"kind":"upgrade"}`, 1), complete: true, repeated: true},
		{name: "empty offer", body: strings.Replace(consoleGoLimitRefusalBody, consoleGoLimitSecondary, `"secondary":{}`, 1), complete: true, repeated: true},
		{name: "null product", body: strings.Replace(consoleGoLimitRefusalBody, `"product":"go"`, `"product":null`, 1), complete: true},
		{name: "product of another type", body: strings.Replace(consoleGoLimitRefusalBody, `"product":"go"`, `"product":1`, 1)},
		{name: "null offer", body: strings.Replace(consoleGoLimitRefusalBody, consoleGoLimitAction, `"action":null`, 1), complete: true},
		{name: "null offer member", body: strings.Replace(consoleGoLimitRefusalBody, `"kind":"extra_usage"`, `"kind":null`, 1), complete: true},
		{name: "credential in offer", body: strings.Replace(consoleGoLimitRefusalBody, consoleGoLimitAction, `"action":{"kind":"extra_usage","url":"fixture-access"}`, 1), complete: true},
		{name: "offer is a string", body: strings.Replace(consoleGoLimitRefusalBody, consoleGoLimitAction, `"action":"extra_usage"`, 1)},
		{name: "offer member of another type", body: strings.Replace(consoleGoLimitRefusalBody, `"kind":"extra_usage"`, `"kind":1`, 1)},
		{name: "offer with an unknown member", body: strings.Replace(consoleGoLimitRefusalBody, consoleGoLimitAction, `"action":{"kind":"extra_usage","url":"https://opencode.ai/console/wrk_go_limit/go?use_balance=1","accepted":"true"}`, 1)},
		{name: "unknown metadata member", body: strings.Replace(consoleGoLimitRefusalBody, `"product":"go"`, `"product":"go","reset":"2026-12-14T00:00:00Z"`, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, repeated := range []bool{false, true} {
				headers := make(http.Header)
				headers.Add("Retry-After", "357014")
				if repeated {
					headers.Add("Retry-After", "357014")
				}
				facts, complete := responseFailure(ProviderGo, http.StatusTooManyRequests, headers, []byte(test.body), "fixture-access")
				want := test.complete && (!repeated || test.repeated)
				if complete != want {
					t.Fatalf("repeated=%v: complete=%v, want %v", repeated, complete, want)
				}
				if complete && (facts.Type != "GoUsageLimitError" || facts.Code != "" || len(facts.Headers) != 1 || facts.Headers["Retry-After"] != "357014") {
					t.Fatalf("console refusal lost its facts or timing: %+v", facts)
				}
			}
		})
	}
}

func TestRequestPolicyConsoleGoLimitRefusalStopsBeforeAcceptance(t *testing.T) {
	var sends atomic.Int32
	server := newZenFixture(t, func(writer http.ResponseWriter, request *http.Request) {
		if serveFixtureGoCatalog(writer, request) {
			return
		}
		sends.Add(1)
		writer.Header().Set("Retry-After", "357014")
		writer.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(writer, consoleGoLimitRefusalBody)
	})
	defer server.Close()
	harness := newHarness(t, ModuleOptions{Endpoints: Endpoints{Console: server.URL, Inference: server.URL},
		HTTPFactory: func(string) (Doer, func(), error) { return server.Client(), nil, nil }})
	credentials := Credentials{Access: "fixture-access", Refresh: "fixture-refresh", UserID: "fixture-user", Email: "fixture@example.invalid", Expires: time.Now().Add(time.Hour)}
	frame, body := harness.invoke(sdk.MethodProviderExecute, sdk.Scope{Provider: ProviderGo, Account: credentials.AccountID(ProviderGo), Generation: 1},
		sdk.ExecuteRequest{Protocol: "chat", Model: Models()[0].ID, Body: raw(map[string]any{"model": Models()[0].ID, "messages": []any{}})}, raw(credentials))
	var final sdk.ExecuteResult
	if frame.Error != nil || json.Unmarshal(frame.Result, &final) != nil || final.Status != http.StatusTooManyRequests || sends.Load() != 1 {
		t.Fatalf("expected one inference attempt with the original status: error=%v result=%s sends=%d", frame.Error, frame.Result, sends.Load())
	}
	if final.Refusal == nil || final.Outcome != "not-started" || final.Refusal.Evidence != "rejected-before-effect" ||
		len(body) != 0 || len(harness.headers) != 0 || harness.accepted[frame.ID] {
		t.Fatalf("console refusal crossed acceptance or output: result=%s body=%s", frame.Result, body)
	}
	facts := final.Refusal.Facts
	if !facts.Complete || facts.Type != "GoUsageLimitError" || facts.Message == "" ||
		len(facts.Headers) != 1 || facts.Headers["Retry-After"] != "357014" {
		t.Fatalf("console refusal lost original facts or timing: %+v", facts)
	}
	for _, rule := range final.Refusal.Rules {
		if rule.ID == "opencode.go-limit" && rule.Scope == "model" {
			return
		}
	}
	t.Fatal("console refusal did not confine the timed hold to the attempted model")
}

func TestOpenCodeKnownContentRefusalsStopBeforeAcceptance(t *testing.T) {
	identity := ZenCredentials{Kind: "key", Key: "fixture-zen"}
	for _, test := range []struct {
		name, protocol, body, code, kind string
		status                           int
	}{
		{"OpenAI", "responses", `{"error":{"message":"Request flagged by a safeguard","type":"invalid_request_error","param":null,"code":"cyber_policy"}}`, "cyber_policy", "invalid_request_error", 400},
		{"Gemini", "gemini", `{"error":{"code":403,"message":"Request rejected in accordance with our terms of use and policies.","status":"PERMISSION_DENIED"}}`, "403", "PERMISSION_DENIED", 403},
		{"ZenWrappedGemini", "chat", `{"error":{"type":"server_error","message":"Upstream request failed: [403] Request rejected in accordance with our terms of use and policies."}}`, "", "server_error", 403},
		{"GenericPermissionDenied", "gemini", `{"error":{"code":403,"message":"Caller does not have permission","status":"PERMISSION_DENIED"}}`, "", "", 403},
		{"WrongWrappedStatus", "chat", `{"error":{"type":"server_error","message":"Upstream request failed: [500] Request rejected in accordance with our terms of use and policies."}}`, "", "", 403},
		{"QuotedWrappedRefusal", "chat", `{"error":{"type":"server_error","message":"Proxy diagnostic quoted \"Upstream request failed: [403] Request rejected in accordance with our terms of use and policies.\""}}`, "", "", 403},
		{"QuotedNativeRefusal", "gemini", `{"error":{"code":403,"message":"Proxy diagnostic quoted \"Request rejected in accordance with our terms of use and policies.\"","status":"PERMISSION_DENIED"}}`, "", "", 403},
		{"WrongStatus", "responses", `{"error":{"message":"Request flagged by a safeguard","type":"invalid_request_error","code":"cyber_policy"}}`, "", "", 500},
		{"Accepted", "responses", `{"error":{"message":"Request flagged by a safeguard","type":"invalid_request_error","code":"cyber_policy"},"accepted":true}`, "", "", 400},
		{"ReflectedCredential", "responses", `{"error":{"message":"Request uses fixture-zen","type":"invalid_request_error","code":"cyber_policy"}}`, "", "", 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sends atomic.Int32
			server := newZenFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/inference/v1/models" {
					io.WriteString(writer, refusalFixtureCatalog)
					return
				}
				sends.Add(1)
				writer.WriteHeader(test.status)
				io.WriteString(writer, test.body)
			})
			defer server.Close()
			harness := serveHarness(t, NewWindowModule(ModuleOptions{
				Endpoints: Endpoints{Console: server.URL, Inference: server.URL},
				HTTPFactory: func(string) (Doer, func(), error) {
					return server.Client(), nil, nil
				},
			}), raw(moduleConfig{ProjectID: "global"}))
			payload := map[string]any{"model": "fixture-model"}
			if test.protocol == "gemini" {
				payload["contents"] = []any{map[string]string{"role": "user"}}
			}
			frame, body := harness.invoke(sdk.MethodProviderExecute, zenScope(ProviderZen, identity),
				sdk.ExecuteRequest{Protocol: test.protocol, Model: "fixture-model", Body: raw(payload)}, raw(identity))
			var final sdk.ExecuteResult
			if frame.Error != nil || json.Unmarshal(frame.Result, &final) != nil || final.Status != test.status || sends.Load() != 1 {
				t.Fatalf("expected exactly one inference attempt and its original HTTP status: error=%v result=%s sends=%d", frame.Error, frame.Result, sends.Load())
			}
			if test.kind == "" {
				if final.Refusal != nil || !harness.accepted[frame.ID] || len(harness.headers) != 1 || string(body) != test.body {
					t.Fatalf("unproved refusal changed authority or reply: result=%s body=%s", frame.Result, body)
				}
				return
			}
			if final.Refusal == nil || final.Outcome != "not-started" || final.Refusal.Evidence != "rejected-before-effect" ||
				harness.accepted[frame.ID] || len(harness.headers) != 0 || len(body) != 0 {
				t.Fatalf("content refusal crossed the acceptance boundary: error=%v result=%s body=%s sends=%d", frame.Error, frame.Result, body, sends.Load())
			}
			facts := final.Refusal.Facts
			if !facts.Complete || facts.Code != test.code || facts.Type != test.kind || facts.Message == "" {
				t.Fatalf("content refusal lost its source fields: %+v", facts)
			}
			for _, rule := range final.Refusal.Rules {
				if rule.Class == "content-refusal" && rule.Scope == "request" {
					return
				}
			}
			t.Fatal("content refusal lacks a request-scoped rule")
		})
	}
}

func TestOpenCodeStreamContentRefusalRetainsAcceptedFence(t *testing.T) {
	const refusal = `{"type":"error","sequence_number":1,"code":"cyber_policy","message":"Request flagged by a safeguard","param":null}`
	personal := ZenCredentials{Kind: "key", Key: "fixture-key"}
	public := ZenCredentials{Kind: "public", Key: "public"}
	for _, test := range []struct {
		name, provider, data, code string
		identity                   ZenCredentials
		stream                     bool
	}{
		{"Personal", ProviderZen, refusal, "content_refusal", personal, true},
		{"PublicStream", ProviderZenPublic, refusal, "content_refusal", public, true},
		{"PublicCollapse", ProviderZenPublic, refusal, "content_refusal", public, false},
		{"TypeConflict", ProviderZen, `{"Type":"response.completed","type":"error","code":"cyber_policy"}`, "upstream", personal, true},
		{"CodeConflict", ProviderZen, `{"type":"error","Code":"server_error","code":"cyber_policy"}`, "upstream", personal, true},
		{"TypeAliasOnly", ProviderZen, `{"Type":"error","code":"cyber_policy"}`, "upstream", personal, true},
		{"CodeAliasOnly", ProviderZen, `{"type":"error","Code":"cyber_policy"}`, "upstream", personal, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sends atomic.Int32
			server := newZenFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/inference/v1/models" {
					io.WriteString(writer, refusalFixtureCatalog)
					return
				}
				sends.Add(1)
				writer.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(writer, "event: error\ndata: "+test.data+"\n\n")
			})
			defer server.Close()
			harness := serveHarness(t, NewWindowModule(ModuleOptions{
				Endpoints: Endpoints{Console: server.URL, Inference: server.URL},
				HTTPFactory: func(string) (Doer, func(), error) {
					return server.Client(), nil, nil
				},
			}), raw(moduleConfig{ProjectID: "global"}))
			payload := map[string]any{"model": "fixture-model", "input": "hello", "stream": test.stream}
			frame, body := harness.invoke(sdk.MethodProviderExecute, zenScope(test.provider, test.identity),
				sdk.ExecuteRequest{Protocol: "responses", Model: "fixture-model", Body: raw(payload)}, raw(test.identity))
			if frame.Error == nil || frame.Error.Code != test.code || frame.Error.Outcome != "uncertain" ||
				!harness.accepted[frame.ID] || len(body) != 0 || sends.Load() != 1 {
				t.Fatalf("stream error did not retain its expected code %q and acceptance fence: error=%v result=%s body=%s sends=%d", test.code, frame.Error, frame.Result, body, sends.Load())
			}
		})
	}
}

func TestRequestPolicyAmbiguityRetainsAcceptedFence(t *testing.T) {
	for name, body := range map[string]string{
		"unknown":            `{"error":{"type":"server_error","message":"Go usage limit exceeded"}}`,
		"accepted":           `{"error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded"},"accepted":true}`,
		"usage":              `{"error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded"},"usage":{"input_tokens":0}}`,
		"nested effects":     `{"error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded","accepted":true}}`,
		"metadata effects":   `{"error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded"},"metadata":{"accepted":"true"}}`,
		"duplicate":          `{"error":{"type":"server_error","type":"GoUsageLimitError","message":"Go usage limit exceeded"}}`,
		"null type":          `{"error":{"type":null,"message":"Go usage limit exceeded"}}`,
		"wrong type":         `{"error":{"type":["GoUsageLimitError"],"message":"Go usage limit exceeded"}}`,
		"code contradiction": `{"error":{"code":"accepted","type":"GoUsageLimitError","message":"Go usage limit exceeded"}}`,
		"credential":         `{"error":{"type":"GoUsageLimitError","message":"fixture-access"}}`,
		"truncated":          `{"error":{"type":"GoUsageLimitError","message":"Go usage limit exceeded"`,
		"oversized":          `{"error":{"type":"GoUsageLimitError","message":"` + strings.Repeat("x", 65536) + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var sends atomic.Int32
			server := newZenFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				if serveFixtureGoCatalog(writer, request) {
					return
				}
				sends.Add(1)
				writer.WriteHeader(429)
				io.WriteString(writer, body)
			})
			defer server.Close()
			harness := newHarness(t, ModuleOptions{Endpoints: Endpoints{Console: server.URL, Inference: server.URL},
				HTTPFactory: func(string) (Doer, func(), error) { return server.Client(), nil, nil }})
			credentials := Credentials{Access: "fixture-access", Refresh: "fixture-refresh", UserID: "fixture-user", Email: "fixture@example.invalid", Expires: time.Now().Add(time.Hour)}
			frame, _ := harness.invoke(sdk.MethodProviderExecute,
				sdk.Scope{Provider: ProviderGo, Account: credentials.AccountID(ProviderGo), Generation: 1},
				sdk.ExecuteRequest{Protocol: "chat", Model: Models()[0].ID, Body: raw(map[string]any{"model": Models()[0].ID, "messages": []any{}})}, raw(credentials))
			var final sdk.ExecuteResult
			if frame.Error != nil || json.Unmarshal(frame.Result, &final) != nil || final.Refusal != nil ||
				!harness.accepted[frame.ID] || sends.Load() != 1 {
				t.Fatal("ambiguous execution acquired routing authority or lost fence", frame.Error, string(frame.Result), sends.Load())
			}
		})
	}
}

func TestRequestPolicyAllConstructorsDeclareActualFloor(t *testing.T) {
	for _, manifest := range []sdk.Manifest{Manifest(), AgentManifest(), WindowManifest(), API8WindowManifest()} {
		if manifest.Contract.Version.Minor != 12 || manifest.Compatibility.HostAPI != "^1.12" ||
			!manifest.Contract.Has(sdk.RequestPolicy) {
			t.Fatal("variant understates the runtime capability", manifest.ID, manifest.Contract)
		}
	}
}
