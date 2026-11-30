package devin

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestProviderChatFinalAnswerMarker(t *testing.T) {
	text := nativeText(3, "fixture final answer")
	marker := nativeText(25, "final_answer")
	measured := nativeText(7, string(nativeFields(nativeNumber(2, 17), nativeNumber(3, 2))))
	signed := nativeFields(nativeText(10, "synthetic-origin-signature"), nativeText(21, "fixture-format"))
	tool := nativeText(6, string(nativeFields(nativeText(1, "call"), nativeText(2, "read"), nativeText(3, "{}"))))
	for _, test := range []struct {
		name       string
		parts      [][]byte
		end        string
		gzip       bool
		trailing   bool
		wantFinish bool
		vendorStop string
	}{
		{name: "captured_order", parts: [][]byte{text, marker, measured}, end: "{}", wantFinish: true},
		{name: "captured_order_gzip", parts: [][]byte{text, marker, measured}, end: "{}", gzip: true, wantFinish: true},
		{name: "signature_does_not_grant_origin", parts: [][]byte{text, marker, signed, measured}, end: "{}", wantFinish: true},
		{name: "explicit_stop_control", parts: [][]byte{text, nativeNumber(5, 2), measured}, end: "{}", wantFinish: true, vendorStop: "STOP_PATTERN"},
		{name: "no_marker", parts: [][]byte{text, measured}, end: "{}"},
		{name: "unknown_marker", parts: [][]byte{text, nativeText(25, "unrecognized"), measured}, end: "{}"},
		{name: "unmarked_explicit_zero", parts: [][]byte{text, nativeNumber(5, 0), marker, measured}, end: "{}"},
		{name: "explicit_partial", parts: [][]byte{text, nativeNumber(5, 9), marker, measured}, end: "{}"},
		{name: "marked_before_text", parts: [][]byte{marker, text, measured}, end: "{}"},
		{name: "duplicate_marker", parts: [][]byte{text, marker, marker, measured}, end: "{}"},
		{name: "text_after_marker", parts: [][]byte{text, marker, text, measured}, end: "{}"},
		{name: "tool_after_marker", parts: [][]byte{text, marker, tool, measured}, end: "{}"},
		{name: "usage_before_marker_only", parts: [][]byte{text, measured, marker}, end: "{}"},
		{name: "usage_missing_output", parts: [][]byte{text, marker, nativeText(7, string(nativeNumber(2, 17)))}, end: "{}"},
		{name: "truncated", parts: [][]byte{text, marker, measured}},
		{name: "error_terminal", parts: [][]byte{text, marker, measured}, end: `{"error":{"code":"resource_exhausted","message":"fixture limit"}}`},
		{name: "trailing", parts: [][]byte{text, marker, measured}, end: "{}", trailing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var fixture []byte
			for _, part := range test.parts {
				fixture = append(fixture, nativeFrame(0, part)...)
			}
			if test.end != "" {
				payload := []byte(test.end)
				flag := byte(2)
				if test.gzip {
					var buffer bytes.Buffer
					writer := gzip.NewWriter(&buffer)
					if _, err := writer.Write(payload); err != nil {
						t.Fatal(err)
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					payload, flag = buffer.Bytes(), 3
				}
				fixture = append(fixture, nativeFrame(flag, payload)...)
			}
			if test.trailing {
				fixture = append(fixture, 0)
			}
			var dispatches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case outbound.ModelsPath:
					writer.Header().Set("Content-Type", "application/proto")
					if _, err := writer.Write(nativeText(1, string(nativeFields(nativeText(1, "fixture-model"),
						nativeText(22, "fixture-model"), nativeNumber(18, 32768))))); err != nil {
						t.Error(err)
					}
				case outbound.ChatPath:
					dispatches.Add(1)
					if request.Header.Get("Authorization") != "Basic selected-fixture-secret" {
						t.Error("selected account missing")
					}
					writer.Header().Set("Content-Type", "application/connect+proto")
					if test.gzip {
						writer.Header().Set("Connect-Content-Encoding", "gzip")
					}
					if _, err := writer.Write(fixture); err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unexpected route: %s", request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			peer, store := providerPeer(t, server.URL)
			selectAccount(peer, server.URL)
			body := []byte(`{"model":"fixture-model","store":false,"stream":true,"messages":[{"role":"user","content":"hello"}]}`)
			terminal, events := peer.call(t, sdk.MethodProviderExecute, fixtureExecute(body, sdk.ExecuteOptions{CallerID: "fixture-caller"}))
			var rendered bytes.Buffer
			var accepted int
			for _, event := range events {
				switch event.Event {
				case "accepted":
					accepted++
				case "data":
					var data []byte
					if err := json.Unmarshal(event.Data, &data); err != nil {
						t.Fatal(err)
					}
					rendered.Write(data)
				}
			}
			if dispatches.Load() != 1 || accepted != 1 {
				t.Fatalf("unexpected dispatch or acceptance count: %d/%d", dispatches.Load(), accepted)
			}
			resultBody := rendered.String()
			if !test.wantFinish {
				if terminal.Error == nil || strings.Contains(resultBody, "[DONE]") ||
					strings.Contains(resultBody, `"finish_reason":"stop"`) {
					t.Fatal("invalid native terminal became successful Chat")
				}
				return
			}
			var result sdk.ExecuteResult
			if terminal.Error != nil || json.Unmarshal(terminal.Result, &result) != nil || result.Outcome != "completed" ||
				!strings.Contains(resultBody, "fixture final answer") || !strings.Contains(resultBody, `"finish_reason":"stop"`) ||
				strings.Count(resultBody, "data: [DONE]") != 1 {
				t.Fatalf("canonical final_answer did not complete: %v", terminal.Error)
			}
			if result.Usage == nil || result.Usage.Facts == nil {
				t.Fatal("verified Usage missing")
			}
			facts := result.Usage.Facts
			if facts.InputTokens == nil || *facts.InputTokens != 17 || facts.OutputTokens == nil || *facts.OutputTokens != 2 ||
				(test.vendorStop == "" && facts.Stop != nil) ||
				(test.vendorStop != "" && (facts.Stop == nil || *facts.Stop != test.vendorStop)) {
				t.Fatal("Usage changed or synthesized a vendor stop")
			}
			if test.name == "signature_does_not_grant_origin" {
				if !strings.Contains(resultBody, "synthetic-origin-signature") {
					t.Fatal("canonical signature delta was discarded")
				}
				store.mu.Lock()
				defer store.mu.Unlock()
				for key := range store.rows {
					if strings.Contains(key, "/origin.") {
						t.Fatal("transport completion authorized origin persistence")
					}
				}
			}
		})
	}
}
