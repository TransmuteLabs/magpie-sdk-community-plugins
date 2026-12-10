package devin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// A request the codec cannot encode never reaches Devin. Its 400 carries the
// host's shape words and the codec's own static reason, so the host asks the
// next member. The wire message is derived from the codec's error alone.
func TestProviderPreEncodeFailureRendersHostShapeRefusal(t *testing.T) {
	for _, test := range []struct{ protocol, name, body string }{
		{"chat", "unanswered tool call", `{"model":"fixture-model","messages":[{"role":"assistant","tool_calls":[{"id":"call_1",` +
			`"type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"user","content":"pre-encode request"}]}`},
		{"anthropic", "server tool", `{"model":"fixture-model","max_tokens":16,"messages":[{"role":"user","content":"pre-encode request"}],` +
			`"tools":[{"type":"web_search_20250305","name":"search"}]}`},
		{"anthropic", "tool cache lifetime", `{"model":"fixture-model","max_tokens":16,"messages":[{"role":"user","content":"pre-encode request"}],` +
			`"tools":[{"name":"tool","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var sends atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				sends.Add(1)
				writer.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			peer, store := providerPeer(t, server.URL)
			selectAccount(peer, server.URL)
			var encodeErr error
			if test.protocol == "anthropic" {
				_, encodeErr = codec.EncodeMessagesRequest([]byte(test.body), selectedFixtureSecret, nil)
			} else {
				_, encodeErr = codec.EncodeChatRequest([]byte(test.body), selectedFixtureSecret)
			}
			reason, published := codec.RequestReason(encodeErr)
			if encodeErr == nil || !published {
				t.Fatalf("fixture is not a published codec refusal: %v", encodeErr)
			}
			if test.name == "server tool" && reason != "Messages server tools are unsupported" {
				t.Fatalf("server tool refusal = %q", reason)
			}
			request := fixtureExecute([]byte(test.body), sdk.ExecuteOptions{CallerID: "caller"})
			if test.protocol == "anthropic" {
				request.Protocol = test.protocol
				request.Options, _ = json.Marshal(sdk.ExecuteOptions{Method: "POST", Path: "/v1/messages", CallerID: "caller"})
			}
			result, events := peer.call(t, sdk.MethodProviderExecute, request)
			// nativeResult.events fails on any accepted or usage event.
			var native nativeResult
			native.events(t, events)
			want := codec.RequestShapeMessage + " (" + reason + ")"
			var rendered struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if result.Error == nil || result.Error.Code != "invalid_params" || result.Error.Outcome != "not-started" ||
				result.Error.Message != want || native.status != http.StatusBadRequest ||
				native.headers.Get("Content-Type") != "application/json" ||
				json.Unmarshal(native.body, &rendered) != nil || rendered.Error.Message != want {
				t.Fatal("pre-encode refusal lost its host shape refusal", result.Error, native.status, string(native.body))
			}
			if sends.Load() != 0 || store.writes != 0 || strings.Contains(string(native.body), "pre-encode request") ||
				strings.Contains(result.Error.Message, selectedFixtureSecret) {
				t.Fatal("unsent request was dispatched or its text was rendered", sends.Load(), string(native.body))
			}
		})
	}
}
