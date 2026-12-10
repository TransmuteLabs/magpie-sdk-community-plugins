package zcode

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/protocol"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	handoffSSEStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"id\":\"msg_handoff\",\"model\":\"GLM-5.3\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n"
	handoffSSEPing  = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	handoffSSEBlock = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
	handoffSSEDelta = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
)

// handoffRequest builds an ordinary paid Messages request. granted carries the
// option a host sends to manifests declaring request-inference-transport-handoff.
func handoffRequest(body string, granted bool) sdk.ExecuteRequest {
	request := execute(body)
	if granted {
		request.Options = raw(sdk.ExecuteOptions{InferenceHandoff: true})
	}
	return request
}

func handoffStreamRequest(stream string, granted bool) sdk.ExecuteRequest {
	return handoffRequest(`{"model":"GLM-5.3","messages":[],"stream":true}`, granted)
}

// handoffVendor answers each paid dispatch on /zai with one reply, carrying the
// response facts that rich usage would observe from the headers.
func handoffVendor(t *testing.T, reply http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/zai" {
			t.Errorf("unexpected handoff fixture target %s", request.URL.Path)
			http.NotFound(writer, request)
			return
		}
		requests.Add(1)
		writer.Header().Set("X-Request-Id", "handoff-response")
		reply(writer, request)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func handoffSSE(reply string) http.HandlerFunc {
	return func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(writer, reply)
	}
}

func eventNames(trace []string) []string {
	names := make([]string, len(trace))
	for index, event := range trace {
		names[index], _, _ = strings.Cut(event, " ")
	}
	return names
}

func requireUnpublishedHandoff(t *testing.T, frame sdk.Frame, h *harness, body []byte) {
	t.Helper()
	if frame.Error == nil || frame.Error.Code != sdk.InferenceInterruptedHandoffCode || frame.Error.Outcome != "uncertain" {
		t.Fatalf("interrupted paid reply was not handed off: %+v", frame.Error)
	}
	requireUnpublished(t, h, body)
}

// requireUnpublished asserts that an execution published no event at all.
func requireUnpublished(t *testing.T, h *harness, body []byte) {
	t.Helper()
	if h.accepted.Load() || len(h.headers) != 0 || len(h.usage) != 0 || len(body) != 0 || len(h.trace) != 0 {
		t.Fatalf("execution published events: accepted=%t headers=%d usage=%d body=%q trace=%v",
			h.accepted.Load(), len(h.headers), len(h.usage), body, eventNames(h.trace))
	}
}

// requireHandoff asserts the code, and when given the message, of an
// unpublished-inference handoff.
func requireHandoff(t *testing.T, frame sdk.Frame, code, message string) {
	t.Helper()
	if frame.Error == nil || frame.Error.Code != code || frame.Error.Outcome != "uncertain" ||
		message != "" && frame.Error.Message != message {
		t.Fatalf("reply was not handed off as %s: %+v", code, frame.Error)
	}
}

// dispatchReason names the diagnostic of a failed paid dispatch: the failure
// the plugin saw, with .refused when the host did not grant the handoff.
func dispatchReason(failure string, granted bool) string {
	if granted {
		return failure
	}
	return failure + ".refused"
}

func requireInterruptedDiagnostic(t *testing.T, h *harness, reason string, count int64, status int) {
	t.Helper()
	if len(h.diagnostics) != 2 {
		t.Fatalf("interrupted reply diagnostics = %+v", h.diagnostics)
	}
	interrupted, handler := h.diagnostics[0], h.diagnostics[1]
	if interrupted != (sdk.Diagnostic{Level: "warn", Code: "execute.interrupted." + reason, Phase: "execute",
		Status: status, Count: count}) {
		t.Fatalf("interruption diagnostic = %+v", interrupted)
	}
	if handler.Level != "warn" || handler.Phase != "execute" || handler.Code != "execute.uncertain" {
		t.Fatalf("handler diagnostic changed: %+v", handler)
	}
	for _, params := range h.diagnosticParams {
		if strings.Contains(string(params), "private") || strings.Contains(string(params), "handoff-response") {
			t.Fatalf("diagnostic copied vendor or response text: %s", params)
		}
	}
}

func TestInferenceHandoffInterruptedPaidReplyIsHandedOffBeforeAnyEvent(t *testing.T) {
	line := "data: " + strings.Repeat("a", 400<<10) + "\n"
	for _, test := range []struct {
		name, reply, reason string
		status              int
	}{
		{"truncated after zero frames", "", "truncated", 0},
		{"truncated after a comment frame", ": keepalive\n\n", "truncated", 0},
		{"truncated after an event without data", "event: ping\n\n", "truncated", 0},
		{"truncated after message_start and ping", handoffSSEStart + handoffSSEPing, "truncated", 0},
		{"vendor error with mapped status", "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"[1302][private vendor message]\"}}\n\n", "vendor_error", 429},
		{"vendor error without mapped status", "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"private vendor message\"}}\n\n", "vendor_error", 0},
		{"frame beyond the relay limit", line + line + line + "\n", "frame_too_large", 0},
		{"line beyond the scanner limit", "data: " + strings.Repeat("a", protocol.MaxEvent+1) + "\n\n", "frame_too_large", 0},
		{"invalid frame", "data: {not json\n\n", "invalid_frame", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, requests := handoffVendor(t, handoffSSE(test.reply))
			h := controlHarness(t, endpointOptions(server))
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffStreamRequest("", true), raw(account))
			requireUnpublishedHandoff(t, frame, h, body)
			requireInterruptedDiagnostic(t, h, test.reason, 0, test.status)
			if requests.Load() != 1 {
				t.Fatalf("plugin replayed an interrupted reply itself: requests=%d", requests.Load())
			}
		})
	}
}

func TestInferenceHandoffRelayedOutputKeepsUncertainStreamFailure(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		count       int64
	}{
		{"first content frames then truncation", handoffSSEStart + handoffSSEBlock + handoffSSEDelta, 2},
		{"ping after output is not output", handoffSSEDelta + handoffSSEPing, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, requests := handoffVendor(t, handoffSSE(test.reply))
			h := controlHarness(t, endpointOptions(server))
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffStreamRequest("", true), raw(account))
			if frame.Error == nil || frame.Error.Code != "stream_failed" || frame.Error.Outcome != "uncertain" {
				t.Fatalf("a reply with relayed output was handed off or completed: %+v", frame.Error)
			}
			names := eventNames(h.trace)
			if !h.accepted.Load() || len(names) == 0 || names[0] != "accepted" ||
				!slices.Contains(names, "headers") || requests.Load() != 1 {
				t.Fatalf("reply with output lost its published head: accepted=%t events=%v requests=%d",
					h.accepted.Load(), names, requests.Load())
			}
			if strings.Contains(test.reply, "partial") != strings.Contains(string(body), "partial") {
				t.Fatalf("relayed output changed: %q", body)
			}
			requireInterruptedDiagnostic(t, h, "truncated", test.count, 0)
		})
	}
}

func TestInferenceHandoffWithoutGrantKeepsPublishedUncertainReply(t *testing.T) {
	for _, granted := range []bool{false, true} {
		t.Run(map[bool]string{false: "no host grant", true: "host grant"}[granted], func(t *testing.T) {
			server, requests := handoffVendor(t, handoffSSE(handoffSSEStart+handoffSSEPing))
			h := controlHarness(t, endpointOptions(server))
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffStreamRequest("", granted), raw(account))
			if granted {
				requireUnpublishedHandoff(t, frame, h, body)
			} else {
				if frame.Error == nil || frame.Error.Code != "stream_failed" || frame.Error.Outcome != "uncertain" {
					t.Fatalf("reply without a host grant changed its error: %+v", frame.Error)
				}
				// accepted, header usage, headers, message_start usage, message_start, ping
				if names := eventNames(h.trace); !slices.Equal(names, []string{"accepted", "usage", "headers", "usage", "data", "data"}) ||
					len(h.headers) != 1 || h.headers[0].Status != 200 || !strings.Contains(string(body), "message_start") {
					t.Fatalf("reply without a host grant lost today's published events: %v headers=%+v body=%q",
						names, h.headers, body)
				}
			}
			requireInterruptedDiagnostic(t, h, "truncated", 0, 0)
			if requests.Load() != 1 {
				t.Fatalf("plugin replayed the reply itself: requests=%d", requests.Load())
			}
		})
	}
}

func TestInferenceHandoffCanceledReplyIsNotHandedOff(t *testing.T) {
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.Header().Set("X-Request-Id", "handoff-response")
		io.WriteString(writer, handoffSSEStart)
		writer.(http.Flusher).Flush()
		close(started)
		<-request.Context().Done()
		close(canceled)
	}))
	defer func() { once.Do(func() { close(release) }); server.Close() }()
	h := controlHarness(t, endpointOptions(server))
	account := fixtureCredentials("individual")
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-started:
			h.send(sdk.Frame{Kind: sdk.KindCancel, ID: "fixture-2"})
		case <-release:
		}
	}()
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffStreamRequest("", true), raw(account))
	once.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel sender did not stop")
	}
	if frame.Error == nil || frame.Error.Code == sdk.InferenceInterruptedHandoffCode ||
		frame.Error.Code == sdk.InferenceHandoffCode {
		t.Fatalf("canceled reply was handed off or completed: %+v", frame.Error)
	}
	if h.accepted.Load() || len(h.usage) != 0 || len(body) != 0 || len(h.diagnostics) != 0 {
		t.Fatalf("canceled reply published held events or diagnostics: accepted=%t usage=%d body=%q diagnostics=%+v",
			h.accepted.Load(), len(h.usage), body, h.diagnostics)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request outlived SDK cancellation")
	}
}

func TestInferenceHandoffIncompleteJSONBodyIsHandedOffButOversizeReplyIsNot(t *testing.T) {
	tooLarge := strings.Repeat("{", 1<<20)
	for _, test := range []struct {
		name    string
		answer  http.HandlerFunc
		handoff bool
	}{
		// An incomplete body may read differently on a sibling selection.
		{"incomplete body", func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			writer.Header().Set("Content-Length", "100")
			io.WriteString(writer, `{"type":`)
		}, true},
		// A complete reply beyond MaxBody repeats the paid work on any sibling.
		{"body beyond MaxBody", func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			io.Copy(writer, io.LimitReader(strings.NewReader(strings.Repeat(tooLarge, 17)), protocol.MaxBody+1))
		}, false},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: " without grant", true: " with grant"}[granted], func(t *testing.T) {
				server, requests := handoffVendor(t, test.answer)
				h := controlHarness(t, endpointOptions(server))
				account := fixtureCredentials("individual")
				frame, body := h.call(sdk.MethodProviderExecute, scope(account),
					handoffRequest(`{"model":"GLM-5.3","messages":[]}`, granted), raw(account))
				if granted && test.handoff {
					requireUnpublishedHandoff(t, frame, h, body)
				} else {
					if frame.Error == nil || frame.Error.Code != "upstream" || frame.Error.Outcome != "uncertain" ||
						frame.Error.Message != "ZCode response is incomplete or too large" {
						t.Fatalf("unreadable body kept neither today's error nor its handoff rule: %+v", frame.Error)
					}
					// accepted, then the usage observed from the response headers
					if names := eventNames(h.trace); !slices.Equal(names, []string{"accepted", "usage"}) {
						t.Fatalf("unreadable body without a handoff lost today's published events: %v", names)
					}
				}
				requireInterruptedDiagnostic(t, h, "body", 0, 0)
				if requests.Load() != 1 {
					t.Fatalf("plugin replayed the reply itself: requests=%d", requests.Load())
				}
			})
		}
	}
}

func TestInferenceHandoffInvalidJSONReplyIsHandedOff(t *testing.T) {
	plain := `{"model":"GLM-5.3","messages":[]}`
	const invalid, incomplete = "ZCode returned an invalid Messages response", "ZCode returned an incomplete Messages response"
	for _, test := range []struct {
		name, reply, message string
	}{
		{"wrong type", `{"type":"not_a_message"}`, invalid},
		{"not an object", `[]`, invalid},
		{"repeated key", `{"type":"message","type":"message","content":[]}`, invalid},
		{"no content", `{"type":"message"}`, incomplete},
		{"null content", `{"type":"message","content":null}`, incomplete},
		{"content is not a list", `{"type":"message","content":"text"}`, incomplete},
		{"no content but usage", `{"type":"message","usage":{"input_tokens":9}}`, incomplete},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: " without grant", true: " with grant"}[granted], func(t *testing.T) {
				server, requests := handoffVendor(t, func(writer http.ResponseWriter, _ *http.Request) {
					writer.Header().Set("Content-Type", "application/json")
					io.WriteString(writer, test.reply)
				})
				h := controlHarness(t, endpointOptions(server))
				account := fixtureCredentials("individual")
				frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffRequest(plain, granted), raw(account))
				if granted {
					requireUnpublishedHandoff(t, frame, h, body)
				} else {
					if frame.Error == nil || frame.Error.Code != "upstream" || frame.Error.Outcome != "uncertain" ||
						frame.Error.Message != test.message {
						t.Fatalf("invalid reply without a handoff changed today's error: %+v", frame.Error)
					}
					// accepted, then the response-header usage, before and after the body was read
					if names := eventNames(h.trace); !slices.Equal(names, []string{"accepted", "usage", "usage"}) || len(body) != 0 {
						t.Fatalf("invalid reply without a handoff lost today's published events: %v body=%q", names, body)
					}
				}
				requireInterruptedDiagnostic(t, h, "invalid_frame", 0, 0)
				if requests.Load() != 1 {
					t.Fatalf("plugin replayed an invalid reply itself: requests=%d", requests.Load())
				}
			})
		}
	}
}

func TestInferenceHandoffReplyRestoredPastTheBodyLimitIsNotHandedOff(t *testing.T) {
	// Restoring tool names marshals the reply again, and each "<" grows to six bytes.
	expanded := strings.Repeat("<", 2_800_000)
	renaming := `{"model":"GLM-5.3","messages":[],"tools":[{"name":"ToolSearch","description":"search","input_schema":{"type":"object"}}]}`
	for _, granted := range []bool{false, true} {
		t.Run(map[bool]string{false: "without grant", true: "with grant"}[granted], func(t *testing.T) {
			server, requests := handoffVendor(t, func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				io.WriteString(writer, `{"type":"message","content":[{"type":"text","text":"`+expanded+`"}]}`)
			})
			h := controlHarness(t, endpointOptions(server))
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffRequest(renaming, granted), raw(account))
			if frame.Error == nil || frame.Error.Code != "upstream" || frame.Error.Outcome != "uncertain" ||
				frame.Error.Message != "ZCode returned invalid tool content" {
				t.Fatalf("a delivered reply restored past the body limit was handed off or changed today's error: %+v", frame.Error)
			}
			// accepted, then the response-header usage, before and after the body was read
			if names := eventNames(h.trace); !slices.Equal(names, []string{"accepted", "usage", "usage"}) || len(body) != 0 {
				t.Fatalf("a delivered reply restored past the body limit lost today's published events: %v body=%q", names, body)
			}
			requireInterruptedDiagnostic(t, h, "body", 0, 0)
			if requests.Load() != 1 {
				t.Fatalf("plugin replayed the reply itself: requests=%d", requests.Load())
			}
		})
	}
}

func TestInferenceHandoffUnrecognisedFailureKeepsItsPublishedReply(t *testing.T) {
	for _, test := range []struct {
		name, media, reply string
		status             int
	}{
		{"not JSON", "application/json", "upstream exploded", http.StatusBadGateway},
		{"unrecognised object", "application/json", `{"foo":"bar"}`, http.StatusInternalServerError},
		{"HTML", "text/html", "<html>not found</html>", http.StatusNotFound},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: " without grant", true: " with grant"}[granted], func(t *testing.T) {
				server, requests := handoffVendor(t, func(writer http.ResponseWriter, _ *http.Request) {
					writer.Header().Set("Content-Type", test.media)
					writer.WriteHeader(test.status)
					io.WriteString(writer, test.reply)
				})
				h := controlHarness(t, endpointOptions(server))
				account := fixtureCredentials("individual")
				frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffRequest(`{"model":"GLM-5.3","messages":[]}`, granted), raw(account))
				var result sdk.ExecuteResult
				if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil ||
					result.Status != test.status || result.Outcome != "completed" {
					t.Fatalf("an unrecognised failure was handed off or changed: %+v %s", frame.Error, frame.Result)
				}
				if names := eventNames(h.trace); !slices.Equal(names, []string{"accepted", "usage", "usage", "headers", "data"}) ||
					len(h.headers) != 1 || h.headers[0].Status != test.status || string(body) != test.reply {
					t.Fatalf("an unrecognised failure lost its published reply: %v headers=%+v body=%q", names, h.headers, body)
				}
				if len(h.diagnostics) != 1 || h.diagnostics[0].Code != "execution.rejected" || requests.Load() != 1 {
					t.Fatalf("an unrecognised failure gained an interruption diagnostic or a replay: %+v requests=%d",
						h.diagnostics, requests.Load())
				}
			})
		}
	}
}

// timeoutHTTPFactory keeps the production header timeout shape with a fixture
// deadline, so a vendor that never answers produces a real transport timeout.
func timeoutHTTPFactory() HTTPFactory {
	return func(string) (Doer, func(), error) {
		transport := &http.Transport{ResponseHeaderTimeout: 250 * time.Millisecond}
		return &http.Client{Transport: transport}, transport.CloseIdleConnections, nil
	}
}

type failingDoer struct{ err error }

func (doer failingDoer) Do(*http.Request) (*http.Response, error) {
	return nil, doer.err
}

func failingHTTPFactory(err error) HTTPFactory {
	return func(string) (Doer, func(), error) {
		return failingDoer{err: err}, func() {}, nil
	}
}

type paidTimeoutDoer struct{ Doer }

func (doer paidTimeoutDoer) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/zai" {
		return nil, &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}
	}
	return doer.Doer.Do(request)
}

// paidTimeoutHTTPFactory serves every request through the production client
// except the paid dispatch itself, which fails like a transport that timed out
// before any response header.
func paidTimeoutHTTPFactory() HTTPFactory {
	return func(proxy string) (Doer, func(), error) {
		client, cleanup, err := defaultHTTP(proxy)
		if err != nil {
			return nil, nil, err
		}
		return paidTimeoutDoer{client}, cleanup, nil
	}
}

func silentVendor(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	// A header timeout on the client side does not cancel the server's request
	// context, so the handler also stops on the fixture's own signal.
	stop := make(chan struct{})
	server, requests := handoffVendor(t, func(_ http.ResponseWriter, request *http.Request) {
		select {
		case <-request.Context().Done():
		case <-stop:
		}
	})
	t.Cleanup(func() { close(stop) })
	return server, requests
}

func TestInferenceHandoffTransportTimeoutIsHandedOffOnlyWithGrant(t *testing.T) {
	for _, granted := range []bool{false, true} {
		t.Run(map[bool]string{false: "without grant", true: "with grant"}[granted], func(t *testing.T) {
			server, requests := silentVendor(t)
			options := endpointOptions(server)
			options.HTTPFactory = timeoutHTTPFactory()
			h := controlHarness(t, options)
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffRequest(`{"model":"GLM-5.3","messages":[]}`, granted), raw(account))
			if requests.Load() != 1 || h.accepted.Load() || len(h.headers) != 0 || len(body) != 0 || len(h.usage) != 0 {
				t.Fatalf("transport timeout published or replayed: requests=%d accepted=%t headers=%d usage=%d body=%q",
					requests.Load(), h.accepted.Load(), len(h.headers), len(h.usage), body)
			}
			if granted {
				if frame.Error == nil || frame.Error.Code != sdk.InferenceHandoffCode || frame.Error.Outcome != "uncertain" ||
					frame.Error.Message != "inference transport timed out before response headers" {
					t.Fatalf("marked transport timeout lost its handoff on the way through request policy: %+v", frame.Error)
				}
			} else if frame.Error == nil || frame.Error.Code != "upstream" || frame.Error.Outcome != "uncertain" ||
				frame.Error.Message != "ZCode transport failed after dispatch; no retry was made" {
				t.Fatalf("transport timeout without a host grant changed its error: %+v", frame.Error)
			}
			requireInterruptedDiagnostic(t, h, dispatchReason("transport", granted), 0, 0)
		})
	}
}

func TestInferenceHandoffEveryUnpublishedPaidTransportFailureIsHandedOff(t *testing.T) {
	timeout := &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	dropping := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		io.Copy(io.Discard, request.Body)
		if connection, _, err := writer.(http.Hijacker).Hijack(); err == nil {
			connection.Close()
		}
	}))
	t.Cleanup(dropping.Close)
	for _, test := range []struct {
		name     string
		endpoint string
		factory  HTTPFactory
		code     string
	}{
		{"synthetic transport timeout", "", failingHTTPFactory(timeout), sdk.InferenceHandoffCode},
		{"synthetic broken connection", "", failingHTTPFactory(io.ErrUnexpectedEOF), sdk.InferenceInterruptedHandoffCode},
		{"connection refused", "http://" + address + "/zai", nil, sdk.InferenceInterruptedHandoffCode},
		{"connection closed before the response", dropping.URL + "/zai", nil, sdk.InferenceInterruptedHandoffCode},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: " without grant", true: " with grant"}[granted], func(t *testing.T) {
				server, requests := silentVendor(t)
				options := endpointOptions(server)
				if test.endpoint != "" {
					options.Endpoints.Zai = test.endpoint
				} else {
					options.HTTPFactory = test.factory
				}
				h := controlHarness(t, options)
				account := fixtureCredentials("individual")
				frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffRequest(`{"model":"GLM-5.3","messages":[]}`, granted), raw(account))
				if h.accepted.Load() || len(h.headers) != 0 || len(h.usage) != 0 || len(body) != 0 || len(h.trace) != 0 || requests.Load() > 1 {
					t.Fatalf("transport failure published or replayed: accepted=%t headers=%d body=%q requests=%d",
						h.accepted.Load(), len(h.headers), body, requests.Load())
				}
				if granted {
					requireHandoff(t, frame, test.code, "")
				} else if frame.Error == nil || frame.Error.Code != "upstream" || frame.Error.Outcome != "uncertain" ||
					frame.Error.Message != "ZCode transport failed after dispatch; no retry was made" {
					t.Fatalf("transport failure without a host grant changed its error: %+v", frame.Error)
				}
				requireInterruptedDiagnostic(t, h, dispatchReason("transport", granted), 0, 0)
			})
		}
	}
}

func TestInferenceHandoffFailedRecoveryPermitIsHandedOff(t *testing.T) {
	for _, granted := range []bool{false, true} {
		t.Run(map[bool]string{false: "without grant", true: "with grant"}[granted], func(t *testing.T) {
			server, requests := handoffVendor(t, func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(writer, `{"code":3008,"msg":"user concurrency limit exceeded"}`)
			})
			h := controlHarness(t, endpointOptions(server))
			h.recoverFailure = &sdk.Error{Code: "fixture", Message: "Synthetic request.recover failure", Outcome: "uncertain"}
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffRequest(`{"model":"GLM-5.3","messages":[]}`, granted), raw(account))
			requireUnpublished(t, h, body)
			if requests.Load() != 1 || len(h.recoveries) != 1 {
				t.Fatalf("the refusal did not reach the host's request.recover once: requests=%d recoveries=%d",
					requests.Load(), len(h.recoveries))
			}
			if granted {
				requireHandoff(t, frame, sdk.InferenceInterruptedHandoffCode, "")
			} else if frame.Error == nil || *frame.Error != *h.recoverFailure {
				t.Fatalf("a failed recovery call without a host grant changed its error: %+v", frame.Error)
			}
			requireInterruptedDiagnostic(t, h, dispatchReason("recovery", granted), 0, 0)
		})
	}
}

// giftControlHarness serves the gift-first route through the full composition,
// whose execution handler also reports how each execution ended.
func giftControlHarness(t *testing.T, options ModuleOptions) *harness {
	t.Helper()
	return newHarnessModule(t, options, moduleConfig{FreeFirst: new(true)}, NewControlModule)
}

func TestInferenceHandoffGiftPaidReplayHandsOffAnInterruptedReply(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		paid         http.HandlerFunc
		status       int
	}{
		{"truncated paid stream", "truncated", func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(writer, handoffSSEStart)
		}, 0},
		{"vendor error before output", "vendor_error", handoffSSE("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"private vendor message\"}}\n\n"),
			http.StatusServiceUnavailable},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: " without grant", true: " with grant"}[granted], func(t *testing.T) {
				fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
				fixture.quota.Store(20)
				fixture.paidReply = test.paid
				h := giftControlHarness(t, endpointOptions(server))
				account := giftAccount()
				request := giftRequest("GLM-5.3")
				if granted {
					request.Options = raw(sdk.ExecuteOptions{InferenceHandoff: true})
				}
				frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
				if fixture.start.Load() != 1 || fixture.paid.Load() != 1 {
					t.Fatalf("the spent gift did not reach exactly one paid replay: start=%d paid=%d",
						fixture.start.Load(), fixture.paid.Load())
				}
				if granted {
					requireHandoff(t, frame, sdk.InferenceInterruptedHandoffCode, "")
					requireUnpublished(t, h, body)
				} else {
					if frame.Error == nil || frame.Error.Code != "stream_failed" || frame.Error.Outcome != "uncertain" {
						t.Fatalf("an interrupted paid replay without a host grant changed its error: %+v", frame.Error)
					}
					if !h.accepted.Load() || len(h.headers) != 1 || !strings.Contains(string(body), "event: ") {
						t.Fatalf("an interrupted paid replay without a host grant lost its published head: accepted=%t headers=%+v body=%q",
							h.accepted.Load(), h.headers, body)
					}
				}
				requireInterruptedDiagnostic(t, h, test.reason, 0, test.status)
			})
		}
	}
}

func TestInferenceHandoffGiftPaidReplayHandsOffAFailedDispatch(t *testing.T) {
	for _, test := range []struct {
		name, code string
		paid       http.HandlerFunc
		factory    HTTPFactory
		paidCalls  int32
	}{
		{"paid dispatch fails", sdk.InferenceInterruptedHandoffCode, func(writer http.ResponseWriter, request *http.Request) {
			io.Copy(io.Discard, request.Body)
			if connection, _, err := writer.(http.Hijacker).Hijack(); err == nil {
				connection.Close()
			}
		}, nil, 1},
		// The paid dispatch never reaches the vendor: its transport fails first.
		{"paid dispatch times out", sdk.InferenceHandoffCode, func(http.ResponseWriter, *http.Request) {}, paidTimeoutHTTPFactory(), 0},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: " without grant", true: " with grant"}[granted], func(t *testing.T) {
				fixture, server := newGiftFixture(t, `{"code":1005,"msg":"exceed quota limit"}`, http.StatusOK)
				fixture.quota.Store(20)
				fixture.paidReply = test.paid
				options := endpointOptions(server)
				if test.factory != nil {
					options.HTTPFactory = test.factory
				}
				h := giftControlHarness(t, options)
				account := giftAccount()
				request := giftRequest("GLM-5.3")
				if granted {
					request.Options = raw(sdk.ExecuteOptions{InferenceHandoff: true})
				}
				frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
				if fixture.start.Load() != 1 || fixture.paid.Load() != test.paidCalls {
					t.Fatalf("the spent gift did not take its paid route: start=%d paid=%d want paid=%d",
						fixture.start.Load(), fixture.paid.Load(), test.paidCalls)
				}
				requireUnpublished(t, h, body)
				if granted {
					requireHandoff(t, frame, test.code, "")
				} else if frame.Error == nil || frame.Error.Code != "operation_uncertain" || frame.Error.Outcome != "uncertain" ||
					frame.Error.Message != "Paid dispatch after a definitive unused gift refusal is unconfirmed; no further replay was made" {
					t.Fatalf("a failed paid replay without a host grant changed its error: %+v", frame.Error)
				}
				requireInterruptedDiagnostic(t, h, dispatchReason("transport", granted), 0, 0)
			})
		}
	}
}

func TestInferenceHandoffGiftReplyItselfKeepsItsEagerAcceptedEvent(t *testing.T) {
	fixture, server := newGiftFixture(t, handoffSSEStart, http.StatusOK)
	fixture.media = "text/event-stream"
	fixture.quota.Store(20)
	h := giftControlHarness(t, endpointOptions(server))
	account := giftAccount()
	request := giftRequest("GLM-5.3")
	request.Options = raw(sdk.ExecuteOptions{InferenceHandoff: true})
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
	if frame.Error == nil || frame.Error.Code != "stream_failed" || frame.Error.Outcome != "uncertain" ||
		!h.accepted.Load() || len(h.headers) != 1 || !strings.Contains(string(body), "message_start") ||
		fixture.start.Load() != 1 || fixture.paid.Load() != 0 {
		t.Fatalf("an interrupted gift reply lost its eager head or today's error: %+v accepted=%t headers=%+v body=%q start=%d paid=%d",
			frame.Error, h.accepted.Load(), h.headers, body, fixture.start.Load(), fixture.paid.Load())
	}
	if len(h.diagnostics) != 1 || h.diagnostics[0].Code != "execute.uncertain" {
		t.Fatalf("an interrupted gift reply gained an interruption diagnostic: %+v", h.diagnostics)
	}
}

func TestInferenceHandoffStartDispatchKeepsItsTransportError(t *testing.T) {
	var dispatches atomic.Int32
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/zcode-plan/billing/balance":
			writer.Header().Set("Content-Type", "application/json")
			io.WriteString(writer, confirmedStartGLM52)
		case "/start":
			dispatches.Add(1)
			select {
			case <-request.Context().Done():
			case <-stop:
			}
		default:
			t.Errorf("unexpected Start handoff fixture target %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) })
	options := endpointOptions(server)
	options.HTTPFactory = timeoutHTTPFactory()
	h := controlHarness(t, options)
	account := fixtureCredentials("start")
	request := handoffRequest(`{"model":"GLM-5.2","messages":[]}`, true)
	request.Model = "GLM-5.2"
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
	if frame.Error == nil || frame.Error.Code != "upstream" || frame.Error.Outcome != "uncertain" ||
		frame.Error.Message != "ZCode transport failed after dispatch; no retry was made" || len(body) != 0 ||
		h.accepted.Load() || dispatches.Load() != 1 {
		t.Fatalf("Start dispatch changed its transport failure: %+v %q accepted=%t dispatches=%d",
			frame.Error, body, h.accepted.Load(), dispatches.Load())
	}
	if len(h.diagnostics) != 1 || h.diagnostics[0].Code != "execute.uncertain" {
		t.Fatalf("Start dispatch gained an interruption diagnostic: %+v", h.diagnostics)
	}
}

func TestInferenceHandoffStartRefusalWithAnUnreadableBodyKeepsItsUncertainError(t *testing.T) {
	var dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/zcode-plan/billing/balance":
			writer.Header().Set("Content-Type", "application/json")
			io.WriteString(writer, confirmedStartGLM52)
		case "/start":
			dispatches.Add(1)
			// A refusal that is not JSON and ends before its declared length.
			writer.Header().Set("Content-Type", "text/plain")
			writer.Header().Set("Content-Length", "100")
			writer.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(writer, "busy")
		default:
			t.Errorf("unexpected Start handoff fixture target %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	h := controlHarness(t, endpointOptions(server))
	account := fixtureCredentials("start")
	request := handoffRequest(`{"model":"GLM-5.2","messages":[]}`, true)
	request.Model = "GLM-5.2"
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
	if frame.Error == nil || frame.Error.Code != "operation_uncertain" || frame.Error.Outcome != "uncertain" ||
		frame.Error.Message != "Start refusal was incomplete; no retry was made" || len(body) != 0 ||
		h.accepted.Load() || dispatches.Load() != 1 {
		t.Fatalf("an answered Start refusal with an unreadable body changed its failure: %+v %q accepted=%t dispatches=%d",
			frame.Error, body, h.accepted.Load(), dispatches.Load())
	}
	if len(h.diagnostics) != 1 || h.diagnostics[0].Code != "execute.uncertain" {
		t.Fatalf("an answered Start refusal gained an interruption diagnostic: %+v", h.diagnostics)
	}
}

func TestInferenceHandoffGiftDispatchKeepsItsEagerAcceptedEvent(t *testing.T) {
	vendor, options := newCompletionVendor(t)
	vendor.media = "text/event-stream"
	vendor.answer = handoffSSEStart
	h := controlHarness(t, options)
	account := giftAccount()
	request := giftRequest("GLM-5.3-Trial")
	request.Options = raw(sdk.ExecuteOptions{InferenceHandoff: true})
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
	if frame.Error == nil || frame.Error.Code != "stream_failed" || frame.Error.Outcome != "uncertain" ||
		!h.accepted.Load() || len(h.headers) != 1 || !strings.Contains(string(body), "message_start") {
		t.Fatalf("gift dispatch changed its eager head or uncertain error: %+v accepted=%t headers=%+v body=%q",
			frame.Error, h.accepted.Load(), h.headers, body)
	}
	if vendor.startCalls.Load() != 1 || vendor.paidCalls.Load() != 0 || len(h.usage) == 0 {
		t.Fatalf("gift dispatch route changed: start=%d paid=%d usage=%d",
			vendor.startCalls.Load(), vendor.paidCalls.Load(), len(h.usage))
	}
	if len(h.diagnostics) != 1 || h.diagnostics[0].Code != "execute.uncertain" {
		t.Fatalf("gift dispatch gained an interruption diagnostic: %+v", h.diagnostics)
	}
}

func TestInferenceHandoffNativeLaneKeepsItsEagerAcceptedEvent(t *testing.T) {
	var inferences atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/oauth/profile":
			profile(writer, request, "fixture-user")
		case "/api/v1/off-peak/ticket":
			io.WriteString(writer, `{"ticket_id":"ticket","task_id":"fixture-session","state":"ready"}`)
		case "/api/v1/off-peak/anthropic/v1/messages":
			inferences.Add(1)
			handoffSSE(handoffSSEStart)(writer, request)
		default:
			t.Errorf("unexpected native handoff fixture target %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	h := newHarnessConfigured(t, endpointOptions(server), moduleConfig{DataDir: filepath.Join(t.TempDir(), "state")})
	account := nativeCredentials()
	request := giftRequest("GLM-5.3-OffPeak")
	request.Body = []byte(`{"model":"GLM-5.3-OffPeak","messages":[{"role":"user","content":"first"}]}`)
	request.Options = raw(sdk.ExecuteOptions{InferenceHandoff: true})
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
	if frame.Error == nil || frame.Error.Outcome != "uncertain" ||
		frame.Error.Code == sdk.InferenceInterruptedHandoffCode || frame.Error.Code == sdk.InferenceHandoffCode ||
		!h.accepted.Load() || !strings.Contains(string(body), "message_start") || inferences.Load() != 1 {
		t.Fatalf("native lane changed its eager head or uncertain error: %+v accepted=%t body=%q inferences=%d",
			frame.Error, h.accepted.Load(), body, inferences.Load())
	}
	if len(h.diagnostics) != 0 {
		t.Fatalf("native lane gained an interruption diagnostic: %+v", h.diagnostics)
	}
}

func TestInferenceHandoffManifestAndOptionDecoding(t *testing.T) {
	base := []sdk.Capability{sdk.AccountAuth, sdk.ModelDiscovery, sdk.OutboundExecutor, sdk.UsageReporter, sdk.OperationControl,
		sdk.ModuleRPC, sdk.ToolProvider, sdk.SessionMigration, sdk.RequestPolicy, sdk.RequestHandoff, sdk.RequestInferenceTransportHandoff}
	for _, test := range []struct {
		name     string
		manifest sdk.Manifest
		want     []sdk.Capability
	}{
		{"provider-only", Manifest(), base},
		{"full", ControlManifest(), append(slices.Clone(base), sdk.AgentWiring, sdk.StorageSource, sdk.AgentProcess,
			sdk.ProviderSignIn, sdk.ProviderSavedSignIn)},
	} {
		if err := test.manifest.Validate(); err != nil {
			t.Fatalf("%s manifest: %v", test.name, err)
		}
		if !slices.Equal(test.manifest.Contract.Capabilities, test.want) {
			t.Fatalf("%s manifest lost a capability or gained an undeclared one: %v", test.name, test.manifest.Contract.Capabilities)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		io.WriteString(writer, `{"type":"message","content":[{"type":"text","text":"ok"}]}`)
	}))
	defer server.Close()
	h := newHarness(t, endpointOptions(server))
	account := fixtureCredentials("individual")
	request := execute(`{"model":"GLM-5.3","messages":[]}`)
	request.Options = raw(sdk.ExecuteOptions{Method: "POST", Path: "/v1/messages", EscapedPath: "/v1/messages", Proxy: "system",
		CallerID: "fixture-agent", InferenceHandoff: true, FreeInferenceHandoff: true})
	frame, body := h.call(sdk.MethodProviderExecute, scope(account), request, raw(account))
	if frame.Error != nil || !strings.Contains(string(body), `"text":"ok"`) {
		t.Fatalf("host handoff options blocked an ordinary execution: %+v %q", frame.Error, body)
	}
}
