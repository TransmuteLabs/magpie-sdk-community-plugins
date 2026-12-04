package commandcode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestProviderExecuteBillingInstructionScope(t *testing.T) {
	const marker = "x-anthropic-billing-header:"
	const extension = `,"extension":{"n":900719925474099312345,"literal":"x-anthropic-billing-header: ext"}`
	const block = `{"type":"text","text":"x-anthropic-billing-header: transient\nkeep","cache_control":{"type":"ephemeral"},"precision":1.2300000000000000001}`
	const only = `{"type":"text","text":"x-anthropic-billing-header: alone"}`
	const user = `{"role":"user","content":"x-anthropic-billing-header: user"}`
	const messages = `[{"role":"system","content":"x-anthropic-billing-header: alone"},{"role":"developer","content":[` + only + `,` + block + `]},` + user + `]`
	const root = `{"model":"m"` + extension
	const chat = root + `,"messages":` + messages + `}`
	const anthropic = root + `,"system":[` + only + `,` + block + `],"messages":[` + user + `]}`
	const native = `{"model":"m","messages":[{"role":"developer","content":[` +
		`{"type":"text","text":"x-anthropic-billing-header: alone","cache_control":{"type":"ephemeral"}},` +
		`{"type":"text","text":"x-anthropic-billing-header: transient\nkeep"}]},` + user + `]}`
	responses := root + `,"instructions":"x-anthropic-billing-header: alone","input":` +
		strings.ReplaceAll(messages, `"type":"text"`, `"type":"input_text"`) + `}`
	for _, tc := range []struct{ plan, protocol, path, input string }{
		{"pro", "chat", "/v1/chat/completions", chat},
		{"pro", "responses", "/v1/responses", responses},
		{"pro", "anthropic", "/v1/messages", anthropic},
		{"pro", "anthropic", "/v1/messages/count_tokens", anthropic},
		{"go", "chat", "/v1/chat/completions", native},
	} {
		t.Run(tc.plan+tc.path, func(t *testing.T) {
			var dispatched atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/alpha/billing/subscriptions" {
					io.WriteString(w, `{"data":{"planId":"individual-`+tc.plan+`","status":"active"}}`)
					return
				}
				dispatched.Add(1)
				if tc.plan == "go" {
					var body struct {
						Params struct {
							System   string
							Messages []struct{ Content []struct{ Text string } }
						}
					}
					if r.URL.Path != "/alpha/generate" || json.NewDecoder(r.Body).Decode(&body) != nil ||
						body.Params.System != "keep" || len(body.Params.Messages) != 1 || len(body.Params.Messages[0].Content) != 1 ||
						body.Params.Messages[0].Content[0].Text != marker+" user" {
						t.Errorf("unexpected native dispatch: %s %+v", r.URL.Path, body)
					}
					w.Header().Set("Content-Type", "application/x-ndjson")
					io.WriteString(w, "{\"type\":\"finish\",\"finishReason\":\"stop\",\"totalUsage\":{\"inputTokens\":1,\"outputTokens\":0}}\n")
					return
				}
				want := strings.NewReplacer(
					`{"role":"system","content":"x-anthropic-billing-header: alone"},`, "",
					only+",", "", strings.ReplaceAll(only, `"type":"text"`, `"type":"input_text"`)+",", "",
					`"instructions":"x-anthropic-billing-header: alone",`, "",
					`x-anthropic-billing-header: transient\n`, "",
				).Replace(tc.input)
				read := func(reader io.Reader) any {
					decoder := json.NewDecoder(reader)
					decoder.UseNumber()
					var value any
					if err := decoder.Decode(&value); err != nil {
						t.Error(err)
					}
					return value
				}
				if got := read(r.Body); r.URL.Path != "/provider"+tc.path || !reflect.DeepEqual(got, read(strings.NewReader(want))) {
					t.Errorf("unexpected provider dispatch to %s: %#v; want %s", r.URL.Path, got, want)
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"input_tokens":1}`)
			}))
			defer server.Close()
			worker := fixture(t, Config{APIURL: server.URL, WorkingDirectory: "/fixture"})
			options, _ := json.Marshal(sdk.ExecuteOptions{Method: "POST", Path: tc.path})
			_, _, err := worker.call(sdk.MethodProviderExecute, sdk.ExecuteRequest{Protocol: tc.protocol, Model: "m", Body: []byte(tc.input), Options: options}, testAuth())
			if err != nil || dispatched.Load() != 1 {
				t.Fatalf("dispatch count=%d error=%v", dispatched.Load(), err)
			}
		})
	}
}
