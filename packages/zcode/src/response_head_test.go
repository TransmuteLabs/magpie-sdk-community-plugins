package zcode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/protocol"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	headSSEStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"id\":\"msg_head\",\"model\":\"GLM-5.3\",\"content\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n"
	headSSEPing  = ": keepalive\n\n"
	headSSEBlock = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
	headSSETool  = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tool_head\",\"name\":\"ToolSearchTool\",\"input\":{}}}\n\n"
	headSSEStop  = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	headSSEError = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"private vendor message\"}}\n\n"
)

var headSSEBig = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" +
	strings.Repeat("x", 70<<10) + "\"}}\n\n"

func headResponse(status int, media, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": {media}, "X-Request-Id": {"head-request"}}}
}

// headModule serves provider execution from a scripted reply through
// streamResponse alone, so an eager and a deferred head can be compared on
// the same vendor bytes. The deferred head carries no handoff grant: it must
// then end every reply the way an eager one does.
func headModule(factory func(ModuleOptions) sdk.Module, eager bool, reply func() *http.Response, renamed, rich bool, responseModel ...string) func(ModuleOptions) sdk.Module {
	return func(options ModuleOptions) sdk.Module {
		module := factory(options)
		module.Handlers[sdk.MethodProviderExecute] = func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			head := replyHead{deferred: !eager, accepted: sdk.AcceptedEvent{OperationID: call.Scope.Operation}}
			if eager {
				if err := stream.Emit(ctx, "accepted", head.accepted); err != nil {
					return nil, err
				}
			}
			return streamResponse(ctx, reply(), stream, renamed, rich, head, responseModel...)
		}
		return module
	}
}

func TestReplyHeadWithoutAGrantKeepsEveryEventAndByteOfAnEagerReply(t *testing.T) {
	truncated := &sdk.Error{Code: "stream_failed", Message: "ZCode stream failed or ended before message_stop; no retry was made", Outcome: "uncertain"}
	invalid := &sdk.Error{Code: "upstream", Message: "ZCode returned an invalid Messages response", Outcome: "uncertain"}
	incomplete := &sdk.Error{Code: "upstream", Message: "ZCode returned an incomplete Messages response", Outcome: "uncertain"}
	// Restoring the reply marshals it again, and each "<" grows to six bytes.
	expanded := strings.Repeat("<", 2_800_000)
	for _, test := range []struct {
		name          string
		status        int
		media, body   string
		renamed       bool
		responseModel string
		wantError     *sdk.Error
	}{
		{"json message", 200, "application/json",
			`{"type":"message","id":"msg_json","model":"GLM-5.3","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":5,"cache_read_input_tokens":11}}`, false, "", nil},
		{"json refusal", 200, "application/json", `{"code":3008,"msg":"private vendor message"}`, false, "", nil},
		{"json invalid", 200, "application/json", `{"type":"not_a_message"}`, false, "",
			invalid},
		{"json incomplete", 200, "application/json", `{"type":"message"}`, false, "", incomplete},
		{"json content is not a list", 200, "application/json", `{"type":"message","content":"text"}`, false, "", incomplete},
		{"json repeated key", 200, "application/json", `{"type":"message","type":"message","content":[]}`, false, "", invalid},
		{"json tool content cannot be restored", 200, "application/json",
			`{"type":"message","content":[{"type":"text","text":"` + expanded + `"}]}`, true, "",
			&sdk.Error{Code: "upstream", Message: "ZCode returned invalid tool content", Outcome: "uncertain"}},
		{"unrecognised failure", 502, "application/json", "upstream exploded", false, "", nil},
		{"sse complete", 200, "text/event-stream",
			headSSEStart + headSSEPing + headSSEBlock + headSSEBig + "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" + headSSEStop, false, "", nil},
		{"sse renamed tool and model", 200, "text/event-stream", headSSEStart + headSSETool + headSSEStop, true, "GLM-5.3-Trial", nil},
		{"sse start and stop only", 200, "text/event-stream", headSSEStart + headSSEStop, false, "", nil},
		{"sse vendor error after output", 200, "text/event-stream", headSSEStart + headSSEBlock + headSSEError, false, "", truncated},
		{"sse truncated after output", 200, "text/event-stream", headSSEStart + headSSEPing + headSSEBlock, false, "", truncated},
	} {
		for _, composition := range []struct {
			name    string
			factory func(ModuleOptions) sdk.Module
			rich    bool
		}{
			{"provider-only", NewModule, false},
			{"control", NewControlModule, true},
		} {
			t.Run(composition.name+"/"+test.name, func(t *testing.T) {
				reply := func() *http.Response { return headResponse(test.status, test.media, test.body) }
				var observed [2]struct {
					trace   []string
					result  json.RawMessage
					failure *sdk.Error
				}
				for index, eager := range []bool{true, false} {
					h := newHarnessModule(t, ModuleOptions{}, moduleConfig{FreeFirst: new(false)},
						headModule(composition.factory, eager, reply, test.renamed, composition.rich, test.responseModel))
					account := fixtureCredentials("individual")
					frame, _ := h.call(sdk.MethodProviderExecute, scope(account), execute(`{"model":"GLM-5.3","messages":[]}`), raw(account))
					observed[index] = struct {
						trace   []string
						result  json.RawMessage
						failure *sdk.Error
					}{h.trace, frame.Result, frame.Error}
				}
				eager, deferred := observed[0], observed[1]
				if !slices.Equal(eager.trace, deferred.trace) {
					t.Fatalf("deferred head changed the event sequence or bytes:\n eager=%v\n deferred=%v", eager.trace, deferred.trace)
				}
				if string(eager.result) != string(deferred.result) || (eager.failure == nil) != (deferred.failure == nil) ||
					eager.failure != nil && *eager.failure != *deferred.failure {
					t.Fatalf("deferred head changed the outcome: eager=%s %+v deferred=%s %+v", eager.result, eager.failure, deferred.result, deferred.failure)
				}
				if test.wantError == nil && eager.failure != nil || test.wantError != nil && (eager.failure == nil || *eager.failure != *test.wantError) {
					t.Fatalf("scripted reply ended differently than expected: %+v", eager.failure)
				}
				if len(eager.trace) == 0 || !strings.HasPrefix(eager.trace[0], "accepted ") ||
					test.wantError == nil && !slices.Contains(eventNames(eager.trace), "headers") {
					t.Fatalf("comparison ran on an empty or headless reply: %v", eager.trace)
				}
				if strings.Contains(test.body, headSSEBig) && len(eager.trace) < 6 {
					t.Fatalf("a frame beyond the chunk limit was not split into ordered events: %v", eventNames(eager.trace))
				}
			})
		}
	}
}

// traceData decodes the chunk a traced data event carried.
func traceData(t *testing.T, event string) []byte {
	t.Helper()
	chunk, err := base64.StdEncoding.DecodeString(strings.Trim(strings.TrimPrefix(event, "data "), `"`))
	if err != nil {
		t.Fatalf("event is not a data chunk: %v", err)
	}
	return chunk
}

func TestReplyHeadHoldsEveryEventUntilFlush(t *testing.T) {
	heldPing := "event: ping\ndata: {\"type\":\"ping\",\"padding\":\"" + strings.Repeat("p", 70<<10) + "\"}\n\n"
	for _, flush := range []bool{false, true} {
		t.Run(map[bool]string{false: "held", true: "flushed"}[flush], func(t *testing.T) {
			h := newHarnessModule(t, ModuleOptions{}, moduleConfig{FreeFirst: new(false)}, func(options ModuleOptions) sdk.Module {
				module := NewModule(options)
				module.Handlers[sdk.MethodProviderExecute] = func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
					head := replyHead{deferred: true, accepted: sdk.AcceptedEvent{OperationID: call.Scope.Operation},
						grant: sdk.ExecuteOptions{InferenceHandoff: true}}
					usage := &executionUsage{rich: true}
					usage.observeHeaders(http.Header{"X-Request-Id": {"held-request"}})
					if err := head.emit(ctx, stream, "usage", usage.value()); err != nil {
						return nil, err
					}
					if err := head.emit(ctx, stream, "headers", sdk.HeadersEvent{Status: 200, Headers: http.Header{"Content-Type": {"text/event-stream"}}}); err != nil {
						return nil, err
					}
					for _, frame := range []string{headSSEPing, headSSEStart, heldPing} {
						if err := head.frame(ctx, stream, []byte(frame)); err != nil {
							return nil, err
						}
					}
					if head.relayed != 0 {
						t.Errorf("frames without output were counted as relayed: %d", head.relayed)
					}
					if !flush {
						return sdk.ExecuteResult{Status: 200, Outcome: "completed"}, nil
					}
					if err := head.flush(ctx, stream); err != nil {
						return nil, err
					}
					return sdk.ExecuteResult{Status: 200, Outcome: "completed"}, nil
				}
				return module
			})
			account := fixtureCredentials("individual")
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), execute(`{"model":"GLM-5.3","messages":[]}`), raw(account))
			if frame.Error != nil {
				t.Fatalf("held head changed the result: %+v", frame.Error)
			}
			if !flush {
				if len(h.trace) != 0 {
					t.Fatalf("a held head published before its flush: %v", eventNames(h.trace))
				}
				return
			}
			if names := eventNames(h.trace); !slices.Equal(names, []string{"accepted", "usage", "headers", "data", "data", "data", "data"}) {
				t.Fatalf("flush did not publish the held events in their original order: %v", names)
			}
			if !strings.Contains(h.trace[1], "held-request") {
				t.Fatalf("flush changed the held head: %s | %s", h.trace[1], h.trace[2])
			}
			for index, frame := range map[int]string{3: headSSEPing, 4: headSSEStart} {
				if string(traceData(t, h.trace[index])) != frame {
					t.Fatalf("held frame %d was not relayed byte for byte", index)
				}
			}
			relayed := append(traceData(t, h.trace[5]), traceData(t, h.trace[6])...)
			if string(relayed) != heldPing {
				t.Fatalf("held frame was relayed as %d bytes of the original %d", len(relayed), len(heldPing))
			}
		})
	}
}

func TestReplyHeadStopsHoldingPastOneRelayFrameLimit(t *testing.T) {
	// paddedPing fills a ping frame to size bytes, the way a vendor pads its keepalives.
	paddedPing := func(size int) string {
		const frame = "event: ping\ndata: {\"type\":\"ping\",\"padding\":\"\"}\n\n"
		return frame[:len(frame)-4] + strings.Repeat("p", size-len(frame)) + frame[len(frame)-4:]
	}
	complete := headSSEStart + headSSEBlock + headSSEStop
	for _, test := range []struct {
		name, reply string
		handoff     bool
	}{
		// One frame the relay still accepts fills the whole bound and is held.
		{"one frame at the relay limit is still held", paddedPing(protocol.MaxEvent), true},
		{"frames past the limit publish the head", paddedPing(600<<10) + paddedPing(600<<10), false},
		{"frames past the limit keep relaying to a complete reply", paddedPing(600<<10) + paddedPing(600<<10) + complete, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, requests := handoffVendor(t, handoffSSE(test.reply))
			h := controlHarness(t, endpointOptions(server))
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffStreamRequest("", true), raw(account))
			if requests.Load() != 1 {
				t.Fatalf("plugin replayed the reply itself: requests=%d", requests.Load())
			}
			if test.handoff {
				requireUnpublishedHandoff(t, frame, h, body)
				requireInterruptedDiagnostic(t, h, "truncated", 0, 0)
				return
			}
			if string(body) != test.reply || !h.accepted.Load() || len(h.headers) != 1 {
				t.Fatalf("a reply the head stopped holding lost its published head or bytes: accepted=%t headers=%+v relayed=%d of %d",
					h.accepted.Load(), h.headers, len(body), len(test.reply))
			}
			if strings.HasSuffix(test.reply, complete) {
				var result sdk.ExecuteResult
				if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil || result.Status != 200 || result.Outcome != "completed" {
					t.Fatalf("a complete reply after the bound changed its result: %+v %s", frame.Error, frame.Result)
				}
				if len(h.diagnostics) != 1 || h.diagnostics[0].Code != "execution.completed" {
					t.Fatalf("a complete reply after the bound gained an interruption diagnostic: %+v", h.diagnostics)
				}
				return
			}
			if frame.Error == nil || frame.Error.Code != "stream_failed" || frame.Error.Outcome != "uncertain" {
				t.Fatalf("a truncated reply the head stopped holding was handed off or completed: %+v", frame.Error)
			}
			requireInterruptedDiagnostic(t, h, "truncated", 0, 0)
		})
	}
}

func TestFrameKindKeepsNonOutputFramesOutOfTheRelayCount(t *testing.T) {
	for _, test := range []struct {
		name, frame, kind string
		output            bool
	}{
		{"comment frame", ": keepalive\n\n", "", false},
		{"event without data", "event: ping\n\n", "", false},
		{"message start", headSSEStart, "message_start", false},
		{"ping", "event: ping\ndata: {\"type\":\"ping\"}\n\n", "ping", false},
		{"vendor error", "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n", "error", false},
		{"content block", headSSEBlock, "content_block_start", true},
		{"message stop", headSSEStop, "message_stop", true},
		{"data without a space", "event: message_stop\ndata:{\"type\":\"message_stop\"}\n\n", "message_stop", true},
		{"several data lines", "event: x\ndata: {\"type\":\"content_block_delta\",\ndata: \"index\":0}\n\n", "content_block_delta", true},
		{"unparsable data", "data: {not json\n\n", "", true},
		{"data without a type", "data: {\"index\":0}\n\n", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			kind, output := frameKind(frameData([]byte(test.frame)))
			if kind != test.kind || output != test.output {
				t.Fatalf("frame classified as kind %q output %t", kind, output)
			}
		})
	}
}

func TestReplyHeadNeverHandsOffAfterPublishing(t *testing.T) {
	h := newHarnessModule(t, ModuleOptions{}, moduleConfig{FreeFirst: new(false)}, func(options ModuleOptions) sdk.Module {
		module := NewModule(options)
		module.Handlers[sdk.MethodProviderExecute] = func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			head := replyHead{deferred: true, accepted: sdk.AcceptedEvent{OperationID: call.Scope.Operation},
				grant: sdk.ExecuteOptions{InferenceHandoff: true}}
			if err := head.flush(ctx, stream); err != nil {
				return nil, err
			}
			if handoff := head.interrupt(ctx, stream, "truncated"); handoff != nil {
				return nil, handoff
			}
			return sdk.ExecuteResult{Status: 200, Outcome: "completed"}, nil
		}
		return module
	})
	account := fixtureCredentials("individual")
	frame, _ := h.call(sdk.MethodProviderExecute, scope(account), execute(`{"model":"GLM-5.3","messages":[]}`), raw(account))
	if frame.Error != nil || len(h.trace) != 1 || !strings.HasPrefix(h.trace[0], "accepted ") {
		t.Fatalf("a published head was handed off or lost its receipt: %+v %v", frame.Error, eventNames(h.trace))
	}
	if len(h.diagnostics) != 1 || h.diagnostics[0] != (sdk.Diagnostic{Level: "warn", Code: "execute.interrupted.truncated", Phase: "execute"}) {
		t.Fatalf("published head lost its interruption diagnostic: %+v", h.diagnostics)
	}
}

func TestReplyHeadDoesNotReportAHostChannelFailureAsAnInterruption(t *testing.T) {
	h := newHarnessModule(t, ModuleOptions{}, moduleConfig{FreeFirst: new(false)}, func(options ModuleOptions) sdk.Module {
		module := NewModule(options)
		module.Handlers[sdk.MethodProviderExecute] = func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			head := replyHead{deferred: true, accepted: sdk.AcceptedEvent{OperationID: call.Scope.Operation},
				grant: sdk.ExecuteOptions{InferenceHandoff: true}, sink: errors.New("host channel failed")}
			if handoff := head.interrupt(ctx, stream, "truncated"); handoff != nil {
				return nil, handoff
			}
			return sdk.ExecuteResult{Status: 200, Outcome: "completed"}, nil
		}
		return module
	})
	account := fixtureCredentials("individual")
	frame, _ := h.call(sdk.MethodProviderExecute, scope(account), execute(`{"model":"GLM-5.3","messages":[]}`), raw(account))
	if frame.Error != nil || len(h.trace) != 0 || len(h.diagnostics) != 0 {
		t.Fatalf("a failed host channel was reported as an interrupted reply: %+v events=%v diagnostics=%+v",
			frame.Error, eventNames(h.trace), h.diagnostics)
	}
}

func TestReplyHeadNeverHandsOffAfterCountingOutput(t *testing.T) {
	h := newHarnessModule(t, ModuleOptions{}, moduleConfig{FreeFirst: new(false)}, func(options ModuleOptions) sdk.Module {
		module := NewModule(options)
		module.Handlers[sdk.MethodProviderExecute] = func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			head := replyHead{deferred: true, accepted: sdk.AcceptedEvent{OperationID: call.Scope.Operation},
				grant: sdk.ExecuteOptions{InferenceHandoff: true}, relayed: 2}
			if handoff := head.interrupt(ctx, stream, "truncated"); handoff != nil {
				return nil, handoff
			}
			return sdk.ExecuteResult{Status: 200, Outcome: "completed"}, nil
		}
		return module
	})
	account := fixtureCredentials("individual")
	frame, _ := h.call(sdk.MethodProviderExecute, scope(account), execute(`{"model":"GLM-5.3","messages":[]}`), raw(account))
	if frame.Error != nil || len(h.trace) != 0 {
		t.Fatalf("a head that counted output frames was handed off or published: %+v %v", frame.Error, eventNames(h.trace))
	}
	if len(h.diagnostics) != 1 || h.diagnostics[0].Count != 2 || h.diagnostics[0].Code != "execute.interrupted.truncated" {
		t.Fatalf("interruption diagnostic lost the relayed output count: %+v", h.diagnostics)
	}
}

func TestPolicyDispatchMarksOnlyPaidTransportTimeouts(t *testing.T) {
	for _, test := range []struct {
		step   string
		marked bool
	}{
		{"paid-messages", true},
		{"start-messages", false},
	} {
		t.Run(test.step, func(t *testing.T) {
			server, requests := silentVendor(t)
			options := endpointOptions(server)
			options.HTTPFactory = timeoutHTTPFactory()
			h := newHarnessModule(t, options, moduleConfig{FreeFirst: new(false)}, func(moduleOptions ModuleOptions) sdk.Module {
				served := NewModule(moduleOptions)
				owner := &module{options: moduleOptions}
				served.Handlers[sdk.MethodProviderExecute] = func(ctx context.Context, _ sdk.Call, stream *sdk.Stream) (any, error) {
					outbound, err := http.NewRequestWithContext(ctx, http.MethodPost, moduleOptions.Endpoints.Zai, strings.NewReader(`{}`))
					if err != nil {
						return nil, err
					}
					_, err = owner.policyDispatch(ctx, stream, "", outbound, test.step, nil, nil)
					if err == nil {
						return nil, errors.New("dispatch returned no error")
					}
					// The transport error text travels in an ordinary result
					// field; a provider execution result is validated.
					return sdk.ExecuteResult{SentModel: err.Error()}, nil
				}
				return served
			})
			account := fixtureCredentials("individual")
			frame, _ := h.call(sdk.MethodProviderExecute, scope(account), execute(`{"model":"GLM-5.3","messages":[]}`), raw(account))
			if frame.Error != nil || requests.Load() != 1 {
				t.Fatalf("dispatch did not reach the vendor once: %+v requests=%d", frame.Error, requests.Load())
			}
			marked := strings.Contains(string(frame.Result), "inference transport timed out before response headers")
			if marked != test.marked {
				t.Fatalf("transport error for %s came back as %s", test.step, frame.Result)
			}
		})
	}
}

func TestInterruptedVendorErrorStatusFollowsTheRelayMapping(t *testing.T) {
	for _, test := range []struct {
		name, frame string
		status      int
	}{
		{"provider rate limit code", `{"type":"error","error":{"message":"[1302][private vendor message]"}}`, 429},
		{"overloaded error type", `{"type":"error","error":{"type":"overloaded_error","message":"private vendor message"}}`, 503},
		{"authentication error type", `{"type":"error","error":{"type":"authentication_error"}}`, 401},
		{"invalid request error type", `{"type":"error","error":{"type":"invalid_request_error"}}`, 400},
		{"permission error type", `{"type":"error","error":{"type":"permission_error"}}`, 403},
		{"provider code without mapping", `{"type":"error","code":"9999","message":"private vendor message"}`, 0},
		{"message without mapping", `{"type":"error","error":{"message":"private vendor message"}}`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, requests := handoffVendor(t, handoffSSE("event: error\ndata: "+test.frame+"\n\n"))
			h := controlHarness(t, endpointOptions(server))
			account := fixtureCredentials("individual")
			frame, body := h.call(sdk.MethodProviderExecute, scope(account), handoffStreamRequest("", true), raw(account))
			requireUnpublishedHandoff(t, frame, h, body)
			requireInterruptedDiagnostic(t, h, "vendor_error", 0, test.status)
			if requests.Load() != 1 {
				t.Fatalf("plugin replayed an interrupted reply itself: requests=%d", requests.Load())
			}
		})
	}
}

func TestExecuteOptionsKeepStrictDecoding(t *testing.T) {
	full := sdk.ExecuteOptions{Method: "POST", Path: "/v1/messages", EscapedPath: "/v1/messages", Proxy: "system",
		CallerID: "fixture-agent", RequestID: "fixture-request", Native: json.RawMessage("null"),
		InferenceHandoff: true, FreeInferenceHandoff: true}
	var options executeOptions
	if err := decode(raw(full), &options); err != nil {
		t.Fatalf("the public execute options no longer decode: %v", err)
	}
	if !options.InferenceHandoff || !options.FreeInferenceHandoff || options.Method != full.Method || options.Path != full.Path ||
		options.EscapedPath != full.EscapedPath || options.CallerID != full.CallerID || options.RequestID != full.RequestID ||
		string(options.Proxy) != `"system"` || string(options.Native) != "null" {
		t.Fatalf("decoded options lost or changed a public field: %+v", options)
	}
	var fields map[string]any
	if json.Unmarshal(raw(full), &fields) != nil {
		t.Fatal("public execute options are not an object")
	}
	for name, value := range map[string]any{"inference_handoff": true, "unknown": true} {
		fields[name] = value
		if err := decode(raw(fields), &options); err == nil {
			t.Fatalf("caller options admitted an undeclared field: %s", name)
		}
		delete(fields, name)
	}
	var granted executeOptions
	if decode(json.RawMessage(`{"inferenceHandoff":true,"freeInferenceHandoff":true}`), &granted) != nil ||
		!granted.InferenceHandoff || !granted.FreeInferenceHandoff {
		t.Fatalf("host grant names are not the public ones: %+v", granted)
	}
}
