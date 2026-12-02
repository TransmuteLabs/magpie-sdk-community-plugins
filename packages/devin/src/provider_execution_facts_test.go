package devin

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func executionFactsFixture() []byte {
	usage := nativeFields(nativeNumber(2, 7), nativeNumber(3, 0), nativeNumber(4, 5), nativeNumber(5, 11),
		nativeNumber(6, 4), nativeText(7, "usage-message"), nativeText(9, "usage-model"))
	cost := binary.AppendUvarint(nil, 22<<3|1)
	cost = binary.LittleEndian.AppendUint64(cost, math.Float64bits(2.5))
	return nativeFrame(0, nativeFields(nativeText(1, "native-message"), nativeText(17, "native-request"),
		nativeText(23, "served-model"), nativeNumber(18, 0), cost, nativeText(7, string(usage)),
		nativeText(3, "answer"), nativeNumber(5, 2)))
}

func TestExecutionFactsAndCodeOnlyDiagnosticsSurviveTerminalFailure(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed", true: "refused"}[refused], func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				writer.Header().Set("Content-Type", "application/connect+proto")
				writer.Write(executionFactsFixture())
				terminal := []byte(`{}`)
				if refused {
					terminal = []byte(`{"error":{"code":"permission_denied","message":"private vendor details"}}`)
				}
				writer.Write(nativeFrame(2, terminal))
			}))
			defer server.Close()
			peer, store := providerPeer(t, server.URL)
			selectAccount(peer, server.URL)
			var diagnostics []sdk.Diagnostic
			peer.host = func(frame sdk.Frame) (any, error) {
				if frame.Method != sdk.MethodDiagnosticEmit {
					return store.host(frame)
				}
				var value sdk.Diagnostic
				if json.Unmarshal(frame.Params, &value) != nil || frame.Auth != nil || frame.Scope != peer.callScope() {
					t.Fatal("diagnostic lost its host scope or exposed auth")
				}
				encoded, _ := json.Marshal(value)
				if bytes.Contains(encoded, []byte("selected-fixture-secret")) || bytes.Contains(encoded, []byte("private")) ||
					bytes.Contains(encoded, []byte("caller content")) {
					t.Fatal("diagnostic contains free text or credentials", string(encoded))
				}
				diagnostics = append(diagnostics, value)
				return nil, errors.New("synthetic diagnostic refusal")
			}
			result, events := peer.call(t, sdk.MethodProviderExecute, fixtureExecute(
				[]byte(`{"model":"fixture-model","stream":true,"messages":[{"role":"user","content":"caller content"}]}`),
				sdk.ExecuteOptions{}))
			if (result.Error != nil) != refused || requests.Load() != 1 || len(diagnostics) != 2 {
				t.Fatal("diagnostic denial changed execution or acceptance", result, requests.Load(), diagnostics)
			}
			accepted := 0
			var last sdk.Usage
			for _, event := range events {
				switch event.Event {
				case "accepted":
					accepted++
				case "usage":
					if json.Unmarshal(event.Data, &last) != nil {
						t.Fatal("malformed usage snapshot")
					}
				}
			}
			if accepted != 1 || last.Facts == nil || last.Facts.InputTokens == nil || *last.Facts.InputTokens != 7 ||
				last.Facts.OutputTokens == nil || *last.Facts.OutputTokens != 0 || last.Facts.Cost == nil ||
				last.Facts.Cost.Currency != "ACU" || last.Facts.Cost.Amount != 2.5 {
				t.Fatal("measured usage disappeared on terminal failure", last)
			}
			if refused && (last.Facts.ErrorType == nil || *last.Facts.ErrorType != "permission_denied") {
				t.Fatal("failed terminal lost its safe outcome type", last.Facts)
			}
			final := diagnostics[len(diagnostics)-1]
			suffix, level := ".completed", "info"
			if refused {
				suffix, level = ".failed", "warn"
			}
			if !strings.HasSuffix(final.Code, suffix) || final.Level != level || final.Status != 200 {
				t.Fatal("diagnostic lost actual response status and local phase", final)
			}
		})
	}
}

func TestNativeRemoteErrorDiagnosticKeepsOnlyAllowlistedCode(t *testing.T) {
	for _, test := range []struct {
		name, upstream, code, diagnostic string
		terminal, reason                 string
	}{
		{name: "unavailable", upstream: "unavailable", code: "unavailable", diagnostic: "unavailable"},
		{name: "private code", upstream: "private-fixture-code", code: "upstream", diagnostic: "unknown"},
		{name: "unverified rate limit", reason: "unrecognized_limit"},
		{name: "invalid envelope", reason: "invalid_envelope",
			terminal: `{"error":{"code":"resource_exhausted","message":"Reached free model rate limit"},"metadata":{"trace":[null]}}`},
		{name: "structured details", reason: "unverified_details",
			terminal: `{"error":{"code":"resource_exhausted","message":"Reached free model rate limit","details":[{"note":"private vendor details"}]}}`},
		{name: "unknown timing", reason: "invalid_retry_facts",
			terminal: `{"error":{"code":"resource_exhausted","message":"Reached free model rate limit. Your limit will reset in a few seconds"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.upstream == "" {
				test.upstream, test.code, test.diagnostic = "resource_exhausted", "resource_exhausted", "resource_exhausted"
			}
			payload := []byte(test.terminal)
			if len(payload) == 0 {
				payload, _ = json.Marshal(map[string]any{"error": map[string]string{
					"code": test.upstream, "message": "private vendor details",
				}})
			}
			server, arrivals := geminiFixtureServer(t, nativeFrame(2, payload))
			peer, store := providerPeer(t, server.URL)
			selectAccount(peer, server.URL)
			var final, refusal sdk.Diagnostic
			peer.host = func(frame sdk.Frame) (any, error) {
				if frame.Method != sdk.MethodDiagnosticEmit {
					return store.host(frame)
				}
				var value sdk.Diagnostic
				if err := json.Unmarshal(frame.Params, &value); err != nil {
					return nil, err
				}
				if bytes.Contains(frame.Params, []byte("private")) || bytes.Contains(frame.Params, []byte("selected-fixture-secret")) {
					t.Fatal("diagnostic exposed a raw terminal or credentials")
				}
				switch value.Phase {
				case "native.remote_error":
					final = value
				case "native.refusal_evidence":
					refusal = value
				}
				return sdk.DiagnosticResult{Recorded: true}, nil
			}
			requestPayload := nativeFields(nativeText(21, "fixture-model"),
				nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "hello")))))
			decodedFrame, _ := peer.call(t, sdk.MethodInboundDecode, sdk.NativeRequest{
				ID: "devin", ResponseID: "terminal-code", Headers: chatHeaders(), Body: nativeFrame(0, requestPayload),
			})
			var decoded sdk.DecodedRequest
			if decodedFrame.Error != nil || json.Unmarshal(decodedFrame.Result, &decoded) != nil {
				t.Fatal("native request failed to decode", decodedFrame.Error)
			}
			defer peer.call(t, sdk.MethodInboundResponse, sdk.ResponseEvent{
				ID: "devin", ResponseID: "terminal-code", Action: sdk.ResponseFinish,
			})
			request := fixtureExecute(decoded.Body, sdk.ExecuteOptions{CallerID: "caller-one", Native: decoded.Metadata})
			result, _ := peer.call(t, sdk.MethodProviderExecute, request)
			if result.Error == nil || result.Error.Code != test.code || result.Error.Outcome != "uncertain" {
				t.Fatal("remote terminal changed its no-replay outcome", result.Error)
			}
			select {
			case <-arrivals:
			default:
				t.Fatal("native request failed before reaching the fixture")
			}
			if final.Code != "devin.execute.failed."+test.diagnostic || final.Status != 200 || final.Level != "warn" {
				t.Fatal("remote terminal lost its bounded diagnostic", final)
			}
			if test.reason == "" && refusal.Code != "" || test.reason != "" &&
				(refusal.Code != "devin.execute.refusal."+test.reason || refusal.Status != 200 || refusal.Retryable != nil) {
				t.Fatal("remote terminal lost its sanitized refusal evidence", refusal)
			}
		})
	}
}

type failingInferenceTransport struct {
	sends atomic.Int32
	err   error
}

func (transport *failingInferenceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.sends.Add(1)
	_, _ = io.Copy(io.Discard, request.Body)
	_ = request.Body.Close()
	return nil, transport.err
}

func nativeTransportRequest(t *testing.T, transport *failingInferenceTransport, grant bool) (*sdkPeer, sdk.ExecuteRequest) {
	t.Helper()
	const origin = "http://127.0.0.1:1"
	module, err := NewAgent(ModuleOptions{Server: origin, HTTPFactory: func(string) (http.RoundTripper, func(), error) {
		return transport, nil, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	peer := startSDKPeer(t, module)
	store := &stateFixture{rows: map[string]sdk.StateValue{}}
	peer.host = store.host
	selectAccount(peer, origin)
	payload := nativeFields(nativeText(21, "fixture-model"),
		nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "hello")))))
	frame, _ := peer.call(t, sdk.MethodInboundDecode, sdk.NativeRequest{
		ID: "devin", ResponseID: t.Name(), Headers: chatHeaders(), Body: nativeFrame(0, payload),
	})
	var decoded sdk.DecodedRequest
	if frame.Error != nil || json.Unmarshal(frame.Result, &decoded) != nil {
		t.Fatal("decode paired request", frame.Error)
	}
	return peer, fixtureExecute(decoded.Body, sdk.ExecuteOptions{
		CallerID: "caller-one", Native: decoded.Metadata, InferenceHandoff: grant,
	})
}

func TestNativeInferenceTimeoutPublishesNothingAndReleasesBridge(t *testing.T) {
	transport := &failingInferenceTransport{err: context.DeadlineExceeded}
	peer, request := nativeTransportRequest(t, transport, true)
	defer peer.call(t, sdk.MethodInboundResponse, sdk.ResponseEvent{
		ID: "devin", ResponseID: t.Name(), Action: sdk.ResponseFinish,
	})
	result, events := peer.call(t, sdk.MethodProviderExecute, request)
	if result.Error == nil || result.Error.Code != sdk.InferenceHandoffCode || result.Error.Outcome != "uncertain" ||
		len(events) != 0 || transport.sends.Load() != 1 {
		t.Fatalf("first attempt escaped to the caller or replayed: error=%v events=%d sends=%d", result.Error, len(events), transport.sends.Load())
	}
	result, events = peer.call(t, sdk.MethodProviderExecute, request)
	if result.Error == nil || result.Error.Code != sdk.InferenceHandoffCode || len(events) != 0 || transport.sends.Load() != 2 {
		t.Fatalf("bridge could not be reacquired: error=%v sends=%d", result.Error, transport.sends.Load())
	}
}

func TestNativeBridgeTransportFailureKeepsConnectCode(t *testing.T) {
	for _, test := range []struct {
		name  string
		err   error
		grant bool
		code  string
	}{
		{"refused_with_grant", syscall.ECONNREFUSED, true, "unavailable"},
		{"timeout_without_grant", context.DeadlineExceeded, false, "deadline_exceeded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &failingInferenceTransport{err: test.err}
			peer, request := nativeTransportRequest(t, transport, test.grant)
			result, events := peer.call(t, sdk.MethodProviderExecute, request)
			if result.Error == nil || result.Error.Code != test.code || result.Error.Outcome != "uncertain" || transport.sends.Load() != 1 {
				t.Fatalf("unexpected provider result: error=%v sends=%d", result.Error, transport.sends.Load())
			}
			wakeup := correctionData(t, events)
			if string(wakeup) != nativeWakeup {
				t.Fatalf("unexpected native wakeup: %q", wakeup)
			}
			var reply nativeResult
			for _, event := range []sdk.ResponseEvent{
				{Action: sdk.ResponseWrite, Body: wakeup}, {Action: sdk.ResponseFinish},
			} {
				event.ID, event.ResponseID = "devin", t.Name()
				written, frames := peer.call(t, sdk.MethodInboundResponse, event)
				if written.Error != nil {
					t.Fatal(written.Error)
				}
				reply.events(t, frames)
			}
			reader := bytes.NewReader(reply.body)
			flags, payload, err := codec.ReadConnectFrame(reader, false)
			if reply.status != http.StatusOK || err != nil || flags != 2 || reader.Len() != 0 {
				t.Fatalf("expected one Connect terminal, status=%d body=%q err=%v", reply.status, reply.body, err)
			}
			if failure := codec.ParseResponseFailure(payload, true); failure == nil || !failure.Complete || failure.Code != test.code {
				t.Fatalf("expected Connect code %q, got %s", test.code, payload)
			}
		})
	}
}

func TestExecutionFactsCannotLeakSelectedCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/connect+proto")
		writer.Write(nativeFrame(0, nativeFields(nativeText(17, "selected-fixture-secret"), nativeText(3, "answer"), nativeNumber(5, 2))))
		writer.Write(nativeFrame(2, []byte(`{}`)))
	}))
	defer server.Close()
	peer, _ := providerPeer(t, server.URL)
	selectAccount(peer, server.URL)
	result, events := peer.call(t, sdk.MethodProviderExecute, fixtureExecute(
		[]byte(`{"model":"fixture-model","messages":[{"role":"user","content":"hello"}]}`), sdk.ExecuteOptions{}))
	encoded, _ := json.Marshal(events)
	if result.Error == nil || bytes.Contains(encoded, []byte("selected-fixture-secret")) ||
		bytes.Contains(encoded, []byte("c2VsZWN0ZWQtZml4dHVyZS1zZWNyZXQ")) {
		t.Fatal("credential-bearing execution metadata escaped the scoped boundary", result)
	}
}

func TestExecutionFactsPreserveMeasuredNativeUnitsAndExplicitZero(t *testing.T) {
	wire := append(executionFactsFixture(), nativeFrame(2, []byte(`{}`))...)
	for _, raw := range []bool{false, true} {
		var summary codec.NativeSummary
		var err error
		if raw {
			summary, err = codec.ReadNativeRawStream(t.Context(), bytes.NewReader(wire), false, func(codec.NativeFrame) error { return nil })
		} else {
			summary, err = codec.ReadNativeStream(t.Context(), bytes.NewReader(wire), false, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		usage := executeUsage(summary)
		encoded, _ := json.Marshal(usage)
		var value struct {
			Facts map[string]json.RawMessage `json:"facts"`
		}
		json.Unmarshal(encoded, &value)
		for key, expected := range map[string]string{
			"inputTokens": "7", "outputTokens": "0", "cachedTokens": "11", "cacheWriteTokens": "5",
			"servedModel": `"served-model"`, "upstreamProvider": `"API_PROVIDER_ANTHROPIC"`,
			"requestId": `"native-request"`, "responseId": `"native-message"`, "credits": "0",
			"stop": `"STOP_PATTERN"`, "cost": `{"amount":2.5,"currency":"ACU"}`,
		} {
			if !bytes.Equal(value.Facts[key], []byte(expected)) {
				t.Fatalf("raw=%v fact %s lost measured native value: %s", raw, key, encoded)
			}
		}
		for _, absent := range []string{"reasoningTokens", "cacheWrite1hTokens", "deferred", "tier", "errorType"} {
			if _, found := value.Facts[absent]; found {
				t.Fatalf("unmeasured %s was inferred: %s", absent, encoded)
			}
		}
		if usage.InputTokens != 0 || usage.OutputTokens != 0 || usage.CachedTokens != 0 ||
			usage.CacheWriteTokens != 0 || usage.Cost != 0 || usage.Currency != "" {
			t.Fatal("facts mixed with legacy totals", string(encoded))
		}
	}
}

func TestExecutionFactsAbsentUsageDoesNotInventTokenCounts(t *testing.T) {
	wire := nativeFields(nativeFrame(0, nativeFields(nativeText(3, "answer"), nativeNumber(5, 2))),
		nativeFrame(2, []byte(`{}`)))
	summary, err := codec.ReadNativeStream(t.Context(), bytes.NewReader(wire), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(executeUsage(summary))
	var value struct {
		Facts map[string]json.RawMessage `json:"facts"`
	}
	json.Unmarshal(encoded, &value)
	if string(value.Facts["stop"]) != `"STOP_PATTERN"` {
		t.Fatal("native stop disappeared with absent usage", string(encoded))
	}
	for _, field := range []string{"inputTokens", "outputTokens", "cachedTokens", "cacheWriteTokens", "credits", "cost"} {
		if _, found := value.Facts[field]; found {
			t.Fatal("missing native fact became zero", field, string(encoded))
		}
	}
}
