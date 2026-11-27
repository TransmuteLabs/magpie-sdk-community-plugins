package devin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestDesktopSealedHistoryUsesOnlyItsOriginalDevinAuthority(t *testing.T) {
	const signature = "synthetic-sealed-thinking"
	const caller = "original-desktop-caller"
	const credential = "private-desktop-credential"
	const trajectory = "local-desktop-trajectory"
	const alias = "fixture/desktop-visible"
	const nativeUID = "fixture-native-actual"
	const previousModel = "group/previous-model"
	const previousThought = "other model's private reasoning"
	const previousAnswer = "visible reply from the previous model"
	const toolResult = "visible Desktop tool result"
	const toolID = "desktop-tool-1"
	signedPrompt := func(value, generationModel string) []byte {
		return nativeFields(nativeNumber(2, 2), nativeText(3, "first answer"), nativeText(11, "thinking"),
			nativeText(12, value), nativeText(18, "sealed"), nativeText(22, generationModel))
	}
	unsignedPrevious := nativeFields(nativeNumber(2, 2), nativeText(3, previousAnswer),
		nativeText(11, previousThought), nativeText(22, previousModel))
	callPrompt := nativeFields(nativeNumber(2, 2), nativeText(6, string(nativeFields(
		nativeText(1, toolID), nativeText(2, "read"), nativeText(3, "{}")))))
	resultPrompt := nativeFields(nativeNumber(2, 4), nativeText(3, toolResult), nativeText(7, toolID))
	type dispatch struct {
		auth   string
		signed bool
	}
	sends := make(chan dispatch, 1)
	var dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case outbound.ModelsPath:
			writer.Header().Set("Content-Type", "application/proto")
			_, _ = writer.Write(nativeText(1, string(nativeFields(nativeText(1, "fixture-model"),
				nativeText(22, "fixture-model"), nativeNumber(18, 32768)))))
		case outbound.ChatPath:
			writer.Header().Set("Content-Type", "application/connect+proto")
			if dispatches.Add(1) == 1 {
				if request.Header.Get("Authorization") != "Basic selected-fixture-secret" {
					t.Error("first native send did not use the selected account")
				}
				_, _ = writer.Write(nativeFrame(0, nativeFields(nativeText(9, "thinking"),
					nativeText(10, signature), nativeText(16, "thinking-part"), nativeText(21, "sealed"), nativeText(23, nativeUID))))
				_, _ = writer.Write(nativeFrame(0, nativeFields(nativeText(3, "first answer"), nativeNumber(5, 2))))
				_, _ = writer.Write(nativeFrame(2, []byte(`{}`)))
				return
			}
			_, payload, err := codec.ReadConnectFrame(request.Body, request.Header.Get("Connect-Content-Encoding") == "gzip")
			if err != nil {
				t.Error("invalid upstream Connect body", err)
			}
			fields, err := codec.RawFields(payload)
			signed := bytes.Contains(fields[3], signedPrompt(signature, nativeUID))
			if err != nil || fields[15] != nil || bytes.Contains(payload, []byte(trajectory)) ||
				bytes.Contains(payload, []byte(credential)) || bytes.Contains(payload, []byte(alias)) ||
				bytes.Contains(payload, []byte(previousModel)) || bytes.Contains(payload, []byte(previousThought)) ||
				!bytes.Contains(payload, []byte(previousAnswer)) || !bytes.Contains(payload, []byte(toolResult)) ||
				bytes.Count(payload, []byte(toolID)) != 2 {
				t.Error("continuation lost visible tool history or sent local authority")
			}
			if !signed && (bytes.Contains(payload, []byte("thinking")) || bytes.Contains(payload, []byte(signature)) ||
				bytes.Contains(payload, []byte("unknown-signature"))) {
				t.Error("portable continuation sent private reasoning")
			}
			select {
			case sends <- dispatch{auth: request.Header.Get("Authorization"), signed: signed}:
			default:
				t.Error("multiple continuation sends")
			}
			if signed {
				_, _ = io.WriteString(writer, string(nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"Reached free model rate limit. Your limit will reset in 42 seconds"}}`))))
				return
			}
			_, _ = writer.Write(nativeFrame(0, nativeFields(nativeText(3, "portable continuation reply"), nativeNumber(5, 2))))
			_, _ = writer.Write(nativeFrame(2, []byte(`{}`)))
		default:
			t.Errorf("unexpected native fixture method: %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	module, err := NewAgent(ModuleOptions{Server: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	peer := startSDKPeer(t, module)
	store := &stateFixture{rows: map[string]sdk.StateValue{}}
	peer.host = store.host
	selectAccount(peer, server.URL)
	first := []byte(`{"model":"fixture-model","stream":true,"messages":[{"role":"user","content":"first turn"}]}`)
	result, _ := peer.call(t, sdk.MethodProviderExecute, fixtureExecute(first, sdk.ExecuteOptions{CallerID: caller}))
	if result.Error != nil || dispatches.Load() != 1 {
		t.Fatal("could not establish the original explicit-stop origin", result.Error)
	}
	t.Run("new_public_model_uses_ordinary_routing", func(t *testing.T) {
		peer.auth, peer.scope = nil, sdk.Scope{}
		body := nativeFields(nativeText(21, "fixture/next-model"),
			nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "first turn")))),
			nativeText(3, string(signedPrompt(signature, alias))),
			nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "switch models")))))
		request, _ := peer.call(t, sdk.MethodInboundDecode, sdk.NativeRequest{
			ID: "devin.desktop-local", ResponseID: "model-switch", Headers: chatHeaders(), Body: nativeFrame(0, body),
		})
		var decoded sdk.DecodedRequest
		if request.Error != nil || json.Unmarshal(request.Result, &decoded) != nil || decoded.Executor != "" ||
			len(decoded.Metadata) != 0 || bytes.Contains(decoded.Body, []byte(signature)) ||
			bytes.Contains(decoded.Body, []byte("thinking")) || !bytes.Contains(decoded.Body, []byte("first answer")) {
			t.Fatal("explicit Desktop switch did not produce a visible-only ordinary request", request.Error)
		}
		var reply nativeResult
		for _, event := range []sdk.ResponseEvent{
			{Action: sdk.ResponseStart, Status: http.StatusOK, Headers: http.Header{"Content-Type": {"text/event-stream"}}},
			{Action: sdk.ResponseWrite, Body: []byte(`data: {"choices":[{"index":0,"delta":{"content":"next model reply"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n")},
			{Action: sdk.ResponseFinish},
		} {
			event.ID, event.ResponseID = "devin.desktop-local", "model-switch"
			result, frames := peer.call(t, sdk.MethodInboundResponse, event)
			if result.Error != nil {
				t.Fatalf("ordinary Desktop %s returned an SDK error: %v", event.Action, result.Error)
			}
			reply.events(t, frames)
		}
		if reply.status != http.StatusOK || !bytes.Contains(reply.body, nativeText(3, "next model reply")) ||
			!bytes.HasSuffix(reply.body, nativeFrame(2, []byte(`{"metadata":{}}`))) {
			t.Fatal("ordinary Desktop response did not deliver the next model's reply and clean terminal")
		}
	})

	for _, test := range []struct {
		name       string
		caller     string
		signature  string
		generation uint64
		other      bool
		native     bool
		refuse     bool
		preflight  bool
	}{
		{name: "forged_signature", caller: caller, signature: "unknown-signature", generation: 3},
		{name: "wrong_caller", caller: "different-desktop-caller", signature: signature, generation: 3},
		{name: "wrong_account_generation", caller: caller, signature: signature, generation: 4},
		{name: "wrong_account", caller: caller, signature: signature, generation: 3, other: true},
		{name: "alternate_after_preflight_refusal", caller: caller, signature: signature, generation: 3, other: true, preflight: true},
		{name: "missing_caller", signature: signature, generation: 3, refuse: true},
		{name: "selected_origin", caller: caller, signature: signature, generation: 3, native: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pathID := "devin.desktop-local"
			peer.auth, peer.scope = nil, sdk.Scope{}
			body := nativeFields(nativeText(1, string(nativeText(3, credential))), nativeText(21, alias),
				nativeText(15, string(nativeText(1, trajectory))), nativeText(28, "same-desktop-session"),
				nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "first turn")))),
				nativeText(3, string(unsignedPrevious)),
				nativeText(3, string(signedPrompt(test.signature, alias))),
				nativeText(3, string(callPrompt)), nativeText(3, string(resultPrompt)),
				nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "second turn")))))
			decodedResult, _ := peer.call(t, sdk.MethodInboundDecode, sdk.NativeRequest{
				ID: pathID, ResponseID: test.name, Headers: chatHeaders(), Body: nativeFrame(0, body),
			})
			var decoded sdk.DecodedRequest
			if decodedResult.Error != nil || json.Unmarshal(decodedResult.Result, &decoded) != nil ||
				decoded.Executor != "" || len(decoded.Metadata) == 0 ||
				decoded.Session != "same-desktop-session" {
				t.Fatal("Desktop signed history did not keep a private continuation on an ordinary route", decodedResult.Error)
			}
			for _, value := range []string{test.signature, credential, trajectory, "sealed", "reasoning_content", "thinking"} {
				if bytes.Contains(decoded.Body, []byte(value)) || bytes.Contains(decoded.Metadata, []byte(value)) {
					t.Fatal("native-only history or credentials leaked to the canonical route")
				}
			}
			selectAccount(peer, server.URL)
			admitted := bytes.Replace(decoded.Body, []byte(`"model":"`+alias+`"`), []byte(`"model":"fixture-model"`), 1)
			before := dispatches.Load()
			options := sdk.ExecuteOptions{CallerID: test.caller, Native: decoded.Metadata}
			if test.preflight {
				invalid := append(bytes.Clone(admitted[:len(admitted)-1]), []byte(`,"max_tokens":-1}`)...)
				refused, events := peer.call(t, sdk.MethodProviderExecute, fixtureExecute(invalid, options))
				if refused.Error == nil || refused.Error.Code != "invalid_params" ||
					refused.Error.Outcome != "not-started" || len(events) != 0 || dispatches.Load() != before {
					t.Fatal("original account did not refuse the invalid output limit before dispatch")
				}
			}
			peer.scope.Generation = test.generation
			key := "selected-fixture-secret"
			if test.other {
				key = "different-fixture-account-key"
				other := outbound.Credentials{Key: key}
				peer.auth, _ = json.Marshal(other)
				peer.scope.Account = other.AccountID(server.URL)
			}
			execution, events := peer.call(t, sdk.MethodProviderExecute,
				fixtureExecute(admitted, options))
			var executed sdk.ExecuteResult
			outcome := "completed"
			if test.native || test.refuse {
				outcome = "not-started"
			}
			if execution.Error != nil || json.Unmarshal(execution.Result, &executed) != nil ||
				executed.Outcome != outcome {
				t.Fatalf("want %s, got %+v (%v)", outcome, executed, execution.Error)
			}
			if !test.refuse {
				if dispatches.Load() != before+1 {
					t.Fatal("continuation did not reach the selected account once")
				}
				select {
				case received := <-sends:
					if received.auth != "Basic "+key || received.signed != test.native {
						t.Error("continuation got the wrong account or signed payload")
					}
				default:
					t.Error("continuation had no wire observation")
				}
			} else {
				if dispatches.Load() != before {
					t.Fatal("out-of-scope history reached a provider")
				}
				for _, event := range events {
					if event.Event == "accepted" {
						t.Fatal("out-of-scope history was accepted")
					}
				}
			}
			peer.auth, peer.scope = nil, sdk.Scope{}
			var reply nativeResult
			if !test.native && !test.refuse {
				var flushed bool
				for _, event := range events {
					response := sdk.ResponseEvent{ID: pathID, ResponseID: test.name}
					switch event.Event {
					case "headers":
						var headers sdk.HeadersEvent
						if err := json.Unmarshal(event.Data, &headers); err != nil {
							t.Fatal(err)
						}
						response.Action, response.Status, response.Headers = sdk.ResponseStart, headers.Status, headers.Headers
					case "data":
						response.Action = sdk.ResponseWrite
						if err := json.Unmarshal(event.Data, &response.Body); err != nil {
							t.Fatal(err)
						}
					case "flush":
						response.Action = sdk.ResponseFlush
					default:
						continue
					}
					written, frames := peer.call(t, sdk.MethodInboundResponse, response)
					if written.Error != nil {
						t.Fatalf("portable reply %s: %v", response.Action, written.Error)
					}
					for _, frame := range frames {
						if response.Action == sdk.ResponseFlush && frame.Event == "flush" {
							flushed = true
						}
					}
					reply.events(t, frames)
				}
				if reply.status != http.StatusOK || !flushed || !bytes.Contains(reply.body, nativeText(3, "portable continuation reply")) {
					t.Fatal("portable reply with a retained bridge did not stream before Finish")
				}
			}
			finished, frames := peer.call(t, sdk.MethodInboundResponse, sdk.ResponseEvent{ID: pathID, ResponseID: test.name, Action: sdk.ResponseFinish})
			reply.events(t, frames)
			if test.refuse && (finished.Error != nil || !strings.Contains(string(reply.body), "permission_denied")) {
				t.Fatal("local refusal did not preserve the signed-origin error")
			}
			if !test.native && !test.refuse && (finished.Error != nil ||
				!bytes.HasSuffix(reply.body, nativeFrame(2, []byte(`{"metadata":{}}`)))) {
				t.Fatal("portable reply did not end with one clean Connect terminal")
			}
		})
	}
}

func TestDesktopReplyEmitsSignedReasoningOnce(t *testing.T) {
	recorder := httptest.NewRecorder()
	reply := (codec.DesktopChatAdapter{}).Reply(recorder)
	renderer := outbound.NewChatRenderer(reply, "fixture-model", true)
	first := codec.NativeDelta{Thinking: "certified reasoning", Signature: "fixture-signature", SignatureType: "sealed"}
	if err := renderer.Delta(first); err != nil {
		t.Fatal(err)
	}
	if err := renderer.Delta(codec.NativeDelta{Text: "answer", Stop: 2}); err != nil {
		t.Fatal(err)
	}
	if err := renderer.Finish(codec.NativeSummary{Stop: 2}); err != nil {
		t.Fatal(err)
	}
	if err := reply.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if count := bytes.Count(recorder.Body.Bytes(), nativeText(9, first.Thinking)); count != 1 {
		t.Fatalf("Desktop received %d copies of one signed reasoning delta", count)
	}
	if count := bytes.Count(recorder.Body.Bytes(), nativeText(10, first.Signature)); count != 1 {
		t.Fatalf("Desktop received %d copies of one signature delta", count)
	}
}
