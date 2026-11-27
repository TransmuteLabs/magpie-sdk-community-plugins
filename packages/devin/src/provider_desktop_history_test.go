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
	"github.com/yetone/magpie/pkg/protocolext"
)

func TestDesktopSealedHistoryUsesOnlyItsOriginalDevinAuthority(t *testing.T) {
	const signature = "synthetic-sealed-thinking"
	const caller = "original-desktop-caller"
	const credential = "private-desktop-credential"
	const trajectory = "local-desktop-trajectory"
	const alias = "fixture/desktop-visible"
	const nativeUID = "fixture-native-actual"
	signedPrompt := func(value, generationModel string) []byte {
		return nativeFields(nativeNumber(2, 2), nativeText(3, "first answer"), nativeText(11, "thinking"),
			nativeText(12, value), nativeText(18, "sealed"), nativeText(22, generationModel))
	}
	var dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case outbound.ModelsPath:
			writer.Header().Set("Content-Type", "application/proto")
			_, _ = writer.Write(nativeText(1, string(nativeFields(nativeText(1, "fixture-model"),
				nativeText(22, "fixture-model"), nativeNumber(18, 32768)))))
		case outbound.ChatPath:
			writer.Header().Set("Content-Type", "application/connect+proto")
			if request.Header.Get("Authorization") != "Basic selected-fixture-secret" {
				t.Error("native send did not use the selected account")
			}
			if dispatches.Add(1) == 1 {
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
			if err != nil || fields[15] != nil || bytes.Contains(payload, []byte(trajectory)) ||
				bytes.Contains(payload, []byte(credential)) || bytes.Contains(payload, []byte(alias)) ||
				!bytes.Contains(fields[3], signedPrompt(signature, nativeUID)) {
				t.Error("native continuation changed the sealed prompt or sent local authority")
			}
			_, _ = io.WriteString(writer, string(nativeFrame(2, []byte(`{"error":{"code":"resource_exhausted","message":"Reached free model rate limit. Your limit will reset in 42 seconds"}}`))))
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

	for _, test := range []struct {
		name       string
		caller     string
		signature  string
		generation uint64
		other      bool
		wantSend   bool
	}{
		{name: "forged_signature", caller: caller, signature: "unknown-signature", generation: 3},
		{name: "wrong_caller", caller: "different-desktop-caller", signature: signature, generation: 3},
		{name: "wrong_account_generation", caller: caller, signature: signature, generation: 4},
		{name: "wrong_account", caller: caller, signature: signature, generation: 3, other: true},
		{name: "selected_origin", caller: caller, signature: signature, generation: 3, wantSend: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pathID := "devin.desktop-local"
			peer.auth, peer.scope = nil, sdk.Scope{}
			body := nativeFields(nativeText(1, string(nativeText(3, credential))), nativeText(21, alias),
				nativeText(15, string(nativeText(1, trajectory))), nativeText(28, "same-desktop-session"),
				nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "first turn")))),
				nativeText(3, string(signedPrompt(test.signature, alias))),
				nativeText(3, string(nativeFields(nativeNumber(2, 1), nativeText(3, "second turn")))))
			decodedResult, _ := peer.call(t, sdk.MethodInboundDecode, sdk.NativeRequest{
				ID: pathID, ResponseID: test.name, Headers: chatHeaders(), Body: nativeFrame(0, body),
			})
			var decoded sdk.DecodedRequest
			if decodedResult.Error != nil || json.Unmarshal(decodedResult.Result, &decoded) != nil ||
				decoded.Executor != protocolext.SameModuleExecutor || len(decoded.Metadata) == 0 ||
				decoded.Session != "same-desktop-session" {
				t.Fatal("Desktop signed history did not obtain its own executor", decodedResult.Error)
			}
			for _, value := range []string{test.signature, credential, trajectory, "sealed"} {
				if bytes.Contains(decoded.Body, []byte(value)) || bytes.Contains(decoded.Metadata, []byte(value)) {
					t.Fatal("native-only history or credentials leaked to the canonical route")
				}
			}
			selectAccount(peer, server.URL)
			peer.scope.Generation = test.generation
			if test.other {
				other := outbound.Credentials{Key: "different-fixture-account-key"}
				peer.auth, _ = json.Marshal(other)
				peer.scope.Account = other.AccountID(server.URL)
			}
			before := dispatches.Load()
			admitted := bytes.Replace(decoded.Body, []byte(`"model":"`+alias+`"`), []byte(`"model":"fixture-model"`), 1)
			execution, events := peer.call(t, sdk.MethodProviderExecute,
				fixtureExecute(admitted, sdk.ExecuteOptions{CallerID: test.caller, Native: decoded.Metadata}))
			var executed sdk.ExecuteResult
			if execution.Error != nil || json.Unmarshal(execution.Result, &executed) != nil ||
				executed.Outcome != "not-started" {
				t.Fatal("expected a pre-output refusal, not a successful completion", execution.Error)
			}
			if test.wantSend {
				if dispatches.Load() != before+1 {
					t.Fatal("verified native continuation never reached the selected account")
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
			finished, frames := peer.call(t, sdk.MethodInboundResponse, sdk.ResponseEvent{ID: pathID, ResponseID: test.name, Action: sdk.ResponseFinish})
			var reply nativeResult
			reply.events(t, frames)
			if !test.wantSend && (finished.Error != nil || !strings.Contains(string(reply.body), "permission_denied")) {
				t.Fatal("local refusal did not preserve the signed-origin error")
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
