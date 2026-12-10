package devin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// First error terminals Devin sent for requests it never ran: the answer to
// a Codex exec_command tool description, and to an account that may not use
// the selected model.
const (
	mcpPermissionMessage  = "Unable to process request due to an MCP configuration issue."
	differentModelRefusal = "There is an issue with this request, please try a different model."
	selectedFixtureSecret = "selected-fixture-secret"
)

// hostClassify mirrors requestpolicy.ClassifyVendor for Devin's rules: each
// carries a code, so the first match in list order classifies.
func hostClassify(facts sdk.RequestFailureFacts, rules []sdk.RequestFailureRule) (class, scope, rule string) {
	for _, candidate := range rules {
		if (candidate.Code == "" || candidate.Code == facts.Code) &&
			(candidate.Contains == "" || strings.Contains(strings.ToLower(facts.Message), strings.ToLower(candidate.Contains))) {
			return candidate.Class, candidate.Scope, candidate.ID
		}
	}
	return "unknown", "request", "unknown"
}

// hostRetryMinimum mirrors requestpolicy.RetryMinimum for the typed body
// hints. The fixtures of these rules carry no timing header.
func hostRetryMinimum(facts sdk.RequestFailureFacts) time.Duration {
	var minimum time.Duration
	if facts.RetryAfterMS != nil && *facts.RetryAfterMS > 0 {
		minimum = time.Duration(*facts.RetryAfterMS) * time.Millisecond
	}
	if at, err := time.Parse(time.RFC3339Nano, facts.ResetAt); err == nil {
		minimum = max(minimum, time.Until(at))
	}
	return minimum
}

// hostFinalDisposition mirrors requestpolicy.Disposition and the Decide of
// its scheduler with the host's default limits, for a refusal the module
// proved: an auth refusal, or a quota refusal without server timing, of the
// selected account or model moves on at once; a transient refusal goes to the
// scheduler, which waits and repeats the same selection while its attempts
// remain and then moves on; a wait the server makes longer than the host's
// 8 second ceiling moves on at once; the rest end the route. again counts the
// repeats already made on that selection. The mirror stops at that decision:
// the gateway's shared budget, the request deadline and the plugin's retry
// settings can still end the route or move it on, and are not mirrored.
func hostFinalDisposition(facts sdk.RequestFailureFacts, rules []sdk.RequestFailureRule, again int) (action, reason string, retry bool) {
	class, scope, _ := hostClassify(facts, rules)
	minimum := hostRetryMinimum(facts)
	switch {
	case class == "unknown" || scope == "unknown" || class == "content-refusal" || class == "request-refusal":
		return "terminal", "not-retryable", false
	case (class == "auth-refusal" || class == "quota" && minimum == 0) && (scope == "account" || scope == "model"):
		return "next-account", "selected-scope-refused", false
	case class == "transient-rate" || class == "transient-outage" || class == "quota" && scope != "request":
	default:
		return "terminal", "not-retryable", false
	}
	limit := 2
	if class != "transient-outage" {
		limit = 3
	}
	if again >= limit {
		return "next-account", "attempt-limit", false
	}
	if minimum > 8*time.Second {
		return "next-account", "delay-limit", false
	}
	return "wait", "retry", true
}

func TestDonor044AmbiguousLongRefusalNeverInventsLengthOrReplay(t *testing.T) {
	for _, protocol := range []string{"chat", "anthropic"} {
		for _, size := range []int{1000, 420000} {
			t.Run(protocol+"/"+strconv.Itoa(size), func(t *testing.T) {
				var sends atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					sends.Add(1)
					writer.Header().Set("Content-Type", "application/connect+proto")
					writer.Write(nativeFrame(2, []byte(`{"error":{"code":"invalid_argument","message":"There is an issue with this request, please try a different model."}}`)))
				}))
				defer server.Close()
				peer, store := providerPeer(t, server.URL)
				selectAccount(peer, server.URL)
				callbacks := 0
				peer.host = func(frame sdk.Frame) (any, error) {
					if frame.Method == sdk.MethodRequestRecover {
						callbacks++
						var value sdk.RequestRecoveryRequest
						if json.Unmarshal(frame.Params, &value) != nil || value.Evidence != "" ||
							value.Facts.Code != "invalid_argument" || strings.Contains(value.Facts.Message, "too long") {
							t.Fatal("ambiguous refusal acquired fabricated length/effect evidence")
						}
						// The intermediate classification may still offer a
						// wait; the module must neither replay nor shorten it.
						return sdk.RequestRecoveryResult{Step: value.Step, Retry: true, Action: "wait"}, nil
					}
					return store.host(frame)
				}
				body, _ := json.Marshal(map[string]any{"model": "fixture-model", "max_tokens": 64,
					"messages": []any{map[string]string{"role": "user", "content": strings.Repeat("x", size)}}})
				request := fixtureExecute(body, sdk.ExecuteOptions{CallerID: "caller"})
				if protocol == "anthropic" {
					request.Protocol = protocol
					request.Options, _ = json.Marshal(sdk.ExecuteOptions{Method: "POST", Path: "/v1/messages", CallerID: "caller"})
				}
				result, events := peer.call(t, sdk.MethodProviderExecute, request)
				var final sdk.ExecuteResult
				// The refusal is the first frame, so it proves nothing ran: a
				// long request gets no length verdict from its size, and the
				// same account is never asked again.
				if result.Error != nil || json.Unmarshal(result.Result, &final) != nil || final.Refusal == nil ||
					final.Outcome != "not-started" || final.Refusal.Evidence != "rejected-before-effect" ||
					final.Refusal.Facts.Code != "invalid_argument" || !strings.Contains(final.Refusal.Facts.Message, differentModelRefusal) ||
					strings.Contains(string(result.Result), "too long") || sends.Load() != 1 || callbacks != 1 {
					t.Fatal("first-frame refusal was replayed or invented a length verdict", result.Error, string(result.Result), sends.Load(), callbacks)
				}
				accepted := 0
				for _, event := range events {
					if event.Event == "accepted" {
						accepted++
					}
					if strings.Contains(string(event.Data), "too long") {
						t.Fatal("request size invented a length verdict")
					}
				}
				if accepted != 0 {
					t.Fatal("proved first-frame refusal published acceptance", accepted)
				}
			})
		}
	}
}

func TestRequestPolicyFinalRefusalPreservesOriginalWireFacts(t *testing.T) {
	for _, protocol := range []string{"chat", "anthropic"} {
		for _, source := range []string{"connect", "http"} {
			t.Run(protocol+"/"+source, func(t *testing.T) {
				var sends atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					sends.Add(1)
					if source == "http" {
						writer.Header().Set("Content-Type", "application/json")
						writer.Header().Set("Retry-After", "60")
						writer.WriteHeader(429)
						io.WriteString(writer, `{"code":"resource_exhausted","type":"free_limit","message":"Reached free model rate limit. Please wait before retrying. Your limit will reset in 42 seconds"}`)
					} else {
						writer.Header().Set("Content-Type", "application/connect+proto")
						writer.Write(nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"Reached free model rate limit. Please wait before retrying. Your limit will reset in 42 seconds"}}`)))
					}
				}))
				defer server.Close()
				peer, store := providerPeer(t, server.URL)
				selectAccount(peer, server.URL)
				callbacks := 0
				peer.host = func(frame sdk.Frame) (any, error) {
					if frame.Method == sdk.MethodRequestRecover {
						callbacks++
						var value sdk.RequestRecoveryRequest
						if json.Unmarshal(frame.Params, &value) != nil || value.Evidence != "" {
							t.Fatal("intermediate classification acquired replay authority", string(frame.Params))
						}
						return sdk.RequestRecoveryResult{Step: value.Step, Action: "next-account", Class: "quota", Scope: "model"}, nil
					}
					return store.host(frame)
				}
				request := fixtureExecute([]byte(`{"model":"fixture-model","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hello"}]}`), sdk.ExecuteOptions{CallerID: "caller"})
				if protocol == "anthropic" {
					request.Protocol = protocol
					request.Options, _ = json.Marshal(sdk.ExecuteOptions{Method: "POST", Path: "/v1/messages", CallerID: "caller"})
				}
				result, events := peer.call(t, sdk.MethodProviderExecute, request)
				var final sdk.ExecuteResult
				if result.Error != nil || json.Unmarshal(result.Result, &final) != nil || final.Refusal == nil {
					t.Fatal("complete pre-effect refusal lost final policy authority", result.Error, string(result.Result))
				}
				wantStatus := 200
				if source == "http" {
					wantStatus = 429
				}
				facts := final.Refusal.Facts
				if final.Outcome != "not-started" || final.Status != wantStatus || facts.Status != wantStatus ||
					!facts.Complete || facts.Code != "resource_exhausted" || !strings.Contains(facts.Message, "42 seconds") ||
					facts.Operation != sdk.MethodProviderExecute || facts.Phase != "response" ||
					facts.RetryAfterMS == nil || *facts.RetryAfterMS != 42000 ||
					final.Refusal.Evidence != "rejected-before-effect" || final.Refusal.Step != "devin.execute.chat" {
					t.Fatal("wire response was normalized or lost bounded timing/scope", final)
				}
				if source == "http" && (facts.Type != "free_limit" || facts.Headers["Retry-After"] != "60") ||
					source == "connect" && len(facts.Headers) != 0 {
					t.Fatal("original headers/type lost or synthetic HTTP timing invented", facts)
				}
				if len(final.Refusal.Windows) != 1 || len(final.Refusal.Windows[0].Models) != 1 ||
					final.Refusal.Windows[0].Models[0] != request.Model || len(final.Refusal.Windows[0].NotModels) != 0 {
					t.Fatal("free refusal inferred a shared bucket", final.Refusal.Windows)
				}
				for _, event := range events {
					switch event.Event {
					case "accepted", "headers", "data", "usage":
						t.Fatal("final refusal crossed the effect/publication fence", event)
					}
				}
				if sends.Load() != 1 || callbacks != 1 || store.writes != 0 {
					t.Fatal("module repeated work or published continuation state", sends.Load(), callbacks, store.writes)
				}
			})
		}
	}
}

// TestRequestPolicyRulesClassifyProvedFirstFrameRefusals sends each Devin
// rule's refusal as the first frame and checks the real module result: the
// host's intermediate classification and the final refused execution.
func TestRequestPolicyRulesClassifyProvedFirstFrameRefusals(t *testing.T) {
	wantClasses := map[string]string{
		"devin.free-limit": "transient-rate/model", "devin.acu-quota": "quota/model",
		"devin.client-version": "request-refusal/request", "devin.credential": "auth-refusal/account",
		"devin.model-entitlement": "auth-refusal/model", "devin.content": "content-refusal/request",
		"devin.demand": "transient-rate/request", "devin.invalid-internal": "transient-outage/request",
		"devin.model-refusal": "auth-refusal/model", "devin.invalid-request": "request-refusal/request",
		"devin.permission": "auth-refusal/model",
	}
	var order []string
	for _, rule := range devinFailureRules() {
		order = append(order, rule.ID)
		if wantClasses[rule.ID] != rule.Class+"/"+rule.Scope {
			t.Fatalf("%s classifies as %s/%s, want %s", rule.ID, rule.Class, rule.Scope, wantClasses[rule.ID])
		}
	}
	// A more specific rule must precede the rule that catches its code.
	if strings.Join(order, ",") != "devin.free-limit,devin.acu-quota,devin.client-version,devin.credential,"+
		"devin.model-entitlement,devin.content,devin.demand,devin.invalid-internal,devin.model-refusal,"+
		"devin.invalid-request,devin.permission" {
		t.Fatal("rule order changed:", order)
	}
	// waits is how many same-account waits the host's scheduler grants a
	// refusal before it moves on. Zero belongs to a rule the scheduler never
	// sees, or to a server wait longer than the host's delay ceiling. variant
	// tells apart two refusals of one rule in the test name.
	for _, test := range []struct {
		status                              int
		code, message, rule, action, reason string
		variant                             string
		waits                               int
	}{
		{http.StatusForbidden, "permission_denied", mcpPermissionMessage, "devin.permission", "next-account", "selected-scope-refused", "", 0},
		{http.StatusForbidden, "permission_denied", "This planned step is not allowed here.", "devin.permission", "next-account", "selected-scope-refused", "", 0},
		{http.StatusBadRequest, "invalid_argument", differentModelRefusal, "devin.model-refusal", "next-account", "selected-scope-refused", "", 0},
		{http.StatusForbidden, "permission_denied", "Your organization does not have access to this model", "devin.model-entitlement", "next-account", "selected-scope-refused", "", 0},
		{http.StatusForbidden, "permission_denied", "The request violates the content policy", "devin.content", "terminal", "not-retryable", "", 0},
		{http.StatusForbidden, "permission_denied", "high demand", "devin.demand", "wait", "retry", "", 3},
		{http.StatusBadRequest, "invalid_argument", "internal error", "devin.invalid-internal", "wait", "retry", "", 2},
		{http.StatusBadRequest, "invalid_argument", "A request field has a value this backend does not take.", "devin.invalid-request", "terminal", "not-retryable", "", 0},
		{http.StatusUnauthorized, "unauthenticated", "The selected credential was rejected", "devin.credential", "next-account", "selected-scope-refused", "", 0},
		{http.StatusBadRequest, "failed_precondition", "Client version 3000.1.0 is no longer supported", "devin.client-version", "terminal", "not-retryable", "", 0},
		{http.StatusBadRequest, "failed_precondition", "User monthly ACU quota exhausted (trace ID: 12345)", "devin.acu-quota", "next-account", "selected-scope-refused", "", 0},
		{http.StatusTooManyRequests, "resource_exhausted", "Reached free model rate limit. Please wait before retrying. Your limit will reset in 42 seconds", "devin.free-limit", "next-account", "delay-limit", "/long-wait", 0},
		{http.StatusTooManyRequests, "resource_exhausted", "Reached free model rate limit. Please wait before retrying. Your limit will reset in 3 seconds", "devin.free-limit", "wait", "retry", "/short-wait", 3},
	} {
		for _, protocol := range []string{"chat", "anthropic"} {
			for _, source := range []string{"connect", "http"} {
				t.Run(test.rule+test.variant+"/"+protocol+"/"+source, func(t *testing.T) {
					failure := map[string]string{"code": test.code, "message": test.message}
					var sends atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
						sends.Add(1)
						writer.Header().Set("Content-Type", "application/json")
						if source == "http" {
							body, _ := json.Marshal(failure)
							writer.WriteHeader(test.status)
							writer.Write(body)
							return
						}
						writer.Header().Set("Content-Type", "application/connect+proto")
						body, _ := json.Marshal(map[string]map[string]string{"error": failure})
						writer.Write(nativeFrame(2, body))
					}))
					defer server.Close()
					peer, store := providerPeer(t, server.URL)
					selectAccount(peer, server.URL)
					callbacks := 0
					peer.host = func(frame sdk.Frame) (any, error) {
						if frame.Method == sdk.MethodRequestRecover {
							callbacks++
							var value sdk.RequestRecoveryRequest
							if json.Unmarshal(frame.Params, &value) != nil || value.Evidence != "" || value.Step != "devin.execute.chat" ||
								value.Facts.Code != test.code || value.Facts.Message != test.message || !value.Facts.Complete ||
								strings.Contains(string(frame.Params), selectedFixtureSecret) {
								t.Fatal("intermediate classification lost the verbatim first frame", string(frame.Params))
							}
							if class, scope, rule := hostClassify(value.Facts, value.Rules); rule != test.rule ||
								class+"/"+scope != wantClasses[test.rule] {
								t.Fatalf("host classifies the first frame as %s (%s/%s), want %s (%s)", rule, class, scope, test.rule, wantClasses[test.rule])
							}
							return sdk.RequestRecoveryResult{Step: value.Step}, nil
						}
						return store.host(frame)
					}
					body, _ := json.Marshal(map[string]any{"model": "fixture-model", "max_tokens": 64,
						"messages": []any{map[string]string{"role": "user", "content": "hello"}}})
					request := fixtureExecute(body, sdk.ExecuteOptions{CallerID: "caller"})
					if protocol == "anthropic" {
						request.Protocol = protocol
						request.Options, _ = json.Marshal(sdk.ExecuteOptions{Method: "POST", Path: "/v1/messages", CallerID: "caller"})
					}
					result, events := peer.call(t, sdk.MethodProviderExecute, request)
					wantStatus := test.status
					if source == "connect" {
						wantStatus = http.StatusOK
					}
					var final sdk.ExecuteResult
					if result.Error != nil || json.Unmarshal(result.Result, &final) != nil || final.Refusal == nil ||
						final.Outcome != "not-started" || final.Status != wantStatus || final.Refusal.Evidence != "rejected-before-effect" ||
						final.Refusal.Step != "devin.execute.chat" || final.Refusal.Facts.Status != wantStatus ||
						!final.Refusal.Facts.Complete || final.Refusal.Facts.Code != test.code ||
						final.Refusal.Facts.Message != test.message || !reflect.DeepEqual(final.Refusal.Rules, devinFailureRules()) {
						t.Fatal("proved first-frame refusal lost its final result", result.Error, string(result.Result))
					}
					if action, reason, retry := hostFinalDisposition(final.Refusal.Facts, final.Refusal.Rules, 0); action != test.action ||
						reason != test.reason || retry != (test.reason == "retry") {
						t.Fatalf("host disposition = %s/%s (retry %t), want %s/%s", action, reason, retry, test.action, test.reason)
					}
					// The scheduler repeats the same selection while attempts
					// remain and hands the route to the next account at its limit.
					for again := 1; again <= test.waits; again++ {
						wantAction, wantReason, wantRetry := "wait", "retry", true
						if again == test.waits {
							wantAction, wantReason, wantRetry = "next-account", "attempt-limit", false
						}
						if action, reason, retry := hostFinalDisposition(final.Refusal.Facts, final.Refusal.Rules, again); action != wantAction ||
							reason != wantReason || retry != wantRetry {
							t.Fatalf("repeat %d of %s: host disposition = %s/%s (retry %t), want %s/%s (retry %t)",
								again, test.rule, action, reason, retry, wantAction, wantReason, wantRetry)
						}
					}
					for _, event := range events {
						switch event.Event {
						case "accepted", "headers", "data", "usage":
							t.Fatal("final refusal crossed the effect/publication fence", event)
						}
					}
					if sends.Load() != 1 || callbacks != 1 || store.writes != 0 {
						t.Fatal("module repeated work or published continuation state", sends.Load(), callbacks, store.writes)
					}
				})
			}
		}
	}
}

func TestRequestPolicyPriorFrameOrAmbiguityNeverBecomesFinalRefusal(t *testing.T) {
	refusal := nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"Reached free model rate limit. Your limit will reset in 42 seconds"}}`))
	for name, reply := range map[string][]byte{
		"empty frame":           append(nativeFrame(0, nil), refusal...),
		"measured zero":         append(nativeFrame(0, nativeText(7, string(nativeNumber(2, 0)))), refusal...),
		"output":                append(nativeFrame(0, nativeText(3, "paid answer")), refusal...),
		"trailing bytes":        append(bytes.Clone(refusal), 0),
		"truncated":             refusal[:len(refusal)-1],
		"unknown reason":        nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"private server failure"}}`)),
		"conflicting output":    nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"Reached free model rate limit"},"output":"already billed"}`)),
		"nested duplicate code": nativeFrame(2, []byte(`{"error":{"code":"unavailable","code":"resource_exhausted","message":"Reached free model rate limit"}}`)),
		"nested null type":      nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","type":null,"message":"Reached free model rate limit"}}`)),
		"nested null message":   nativeFrame(2, []byte(`{"error":{"code":"unauthenticated","message":null}}`)),
		"duplicate metadata":    nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"Reached free model rate limit"},"metadata":{"trace":["first"],"trace":["second"]}}`)),
	} {
		t.Run(name, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				sends.Add(1)
				writer.Header().Set("Content-Type", "application/connect+proto")
				writer.Write(reply)
			}))
			defer server.Close()
			peer, _ := providerPeer(t, server.URL)
			selectAccount(peer, server.URL)
			result, events := peer.call(t, sdk.MethodProviderExecute, fixtureExecute(
				[]byte(`{"model":"fixture-model","stream":true,"messages":[{"role":"user","content":"hello"}]}`), sdk.ExecuteOptions{}))
			if result.Error == nil || result.Error.Outcome != "uncertain" || sends.Load() != 1 {
				t.Fatal("ambiguous or already started work became replayable", result.Error, string(result.Result), sends.Load())
			}
			accepted := 0
			for _, event := range events {
				if event.Event == "accepted" {
					accepted++
				}
			}
			if accepted != 1 {
				t.Fatal("uncertain execution lost its accepted fence", accepted)
			}
		})
	}
}
