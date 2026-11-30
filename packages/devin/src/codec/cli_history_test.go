package devin

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"strings"
	"testing"
)

func TestProjectCLIHistoryRemovesProviderMetadataAndPreservesVisibleTurns(t *testing.T) {
	const selected = "fixture/selected-model"
	toolCall := join(fixtureText(1, "call-read-1"), fixtureText(2, "read_file"), fixtureText(3, `{"path":"main.go"}`))
	system := fixturePrompt(5, "system rules", fixtureText(8, string(fixtureNumber(1, 1))))
	user := fixturePrompt(1, "inspect main.go",
		fixtureNumber(4, 9), fixtureNumber(5, 0), fixtureNumber(9, 0), fixtureNumber(13, 0),
		fixtureText(15, ""), fixtureText(16, ""), fixtureText(17, ""), fixtureText(19, ""), fixtureText(22, ""))
	openaiToolTurn := fixturePrompt(2, "checking file",
		fixtureText(1, "msg-openai-1"),
		fixtureText(6, string(toolCall)),
		fixtureText(15, "resp_item_sentinel"),
		fixtureText(16, "rs_think_sentinel"),
		fixtureText(19, "commentary"),
		fixtureText(22, "prior/openai"))
	toolResult := fixturePrompt(4, "package main", fixtureText(7, "call-read-1"))
	redactedOnly := fixturePrompt(2, "",
		fixtureNumber(13, 1),
		fixtureText(12, "redacted-sig-sentinel"),
		fixtureText(18, "anthropic"),
		fixtureText(22, "prior/claude"))
	anthropicTurn := fixturePrompt(2, "anthropic answer",
		fixtureText(11, "anthropic-thought-sentinel"),
		fixtureText(12, "anthropic-sig-sentinel"),
		fixtureText(18, "anthropic"),
		fixtureText(22, "prior/claude"))
	geminiTurn := fixturePrompt(2, "gemini answer",
		fixtureText(11, "gemini-thought-sentinel"),
		fixtureText(17, "gemini-sig-sentinel"),
		fixtureText(18, "gemini"),
		fixtureText(22, "prior/gemini"))
	foreignSealedOnly := fixturePrompt(2, "",
		fixtureText(11, "foreign-sealed-thought-only"),
		fixtureText(12, "foreign-sealed-sig-only"),
		fixtureText(18, "sealed"),
		fixtureText(22, "prior/sealed"))
	foreignSealedVisible := fixturePrompt(2, "foreign sealed answer",
		fixtureText(11, "foreign-sealed-thought-sentinel"),
		fixtureText(12, "foreign-sealed-sig-sentinel"),
		fixtureText(18, "sealed"),
		fixtureText(22, "prior/sealed"))
	followUp := fixturePrompt(1, "summarize findings")

	payload := join(
		fixtureText(21, selected),
		fixtureText(3, string(system)),
		fixtureText(3, string(user)),
		fixtureText(3, string(openaiToolTurn)),
		fixtureText(3, string(toolResult)),
		fixtureText(3, string(redactedOnly)),
		fixtureText(3, string(anthropicTurn)),
		fixtureText(3, string(geminiTurn)),
		fixtureText(3, string(foreignSealedOnly)),
		fixtureText(3, string(foreignSealedVisible)),
		fixtureText(3, string(followUp)),
	)
	raw := fixtureFrame(0, payload)

	if _, err := (Adapter{}).Decode(t.Context(), fixtureHeaders(), raw); err == nil {
		t.Fatal("direct Adapter accepted raw CLI provider metadata")
	}
	if _, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), raw); err == nil {
		t.Fatal("strict DesktopChatAdapter accepted raw CLI provider metadata")
	}
	if _, _, err := DecodeDesktopChat(t.Context(), fixtureHeaders(), raw); err == nil {
		t.Fatal("strict DecodeDesktopChat accepted raw CLI provider metadata")
	}

	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	if _, err := gz.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	for name, input := range map[string][]byte{
		"plain": raw,
		"gzip":  fixtureFrame(1, zipped.Bytes()),
	} {
		t.Run(name, func(t *testing.T) {
			projected, err := ProjectCLIHistory(input)
			if err != nil {
				t.Fatalf("ProjectCLIHistory(%s) failed: %v", name, err)
			}
			for _, forbidden := range []string{
				"resp_item_sentinel", "rs_think_sentinel", "commentary",
				"redacted-sig-sentinel", "anthropic-thought-sentinel", "anthropic-sig-sentinel",
				"gemini-thought-sentinel", "gemini-sig-sentinel",
				"foreign-sealed-thought-only", "foreign-sealed-sig-only",
				"foreign-sealed-thought-sentinel", "foreign-sealed-sig-sentinel",
			} {
				if strings.Contains(string(projected), forbidden) {
					t.Fatalf("projected CLI frame retained provider-only metadata %q", forbidden)
				}
			}
			desktopReq, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), projected)
			if err != nil {
				t.Fatalf("DesktopChatAdapter rejected projected CLI history: %v", err)
			}
			req, envelope, err := DecodeDesktopChat(t.Context(), fixtureHeaders(), projected)
			if err != nil {
				t.Fatalf("DecodeDesktopChat rejected projected CLI history: %v", err)
			}
			if !bytes.Equal(desktopReq.Body, req.Body) || len(envelope.Claims) != 0 || len(envelope.Payload) != 0 {
				t.Fatalf("projected CLI history created unexpected native claims: claims=%d", len(envelope.Claims))
			}
			var canonical struct {
				Model    string `json:"model"`
				Messages []struct {
					Role       string            `json:"role"`
					Content    string            `json:"content"`
					ToolCallID string            `json:"tool_call_id"`
					Cache      map[string]string `json:"cache_control"`
					ToolCalls  []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(req.Body, &canonical); err != nil {
				t.Fatal(err)
			}
			if canonical.Model != selected || len(canonical.Messages) != 8 {
				t.Fatalf("unexpected projected conversation shape: %s", req.Body)
			}
			if canonical.Messages[0].Role != "system" || canonical.Messages[0].Content != "system rules" ||
				canonical.Messages[0].Cache["type"] != "ephemeral" ||
				canonical.Messages[1].Role != "user" || canonical.Messages[1].Content != "inspect main.go" ||
				canonical.Messages[2].Role != "assistant" || canonical.Messages[2].Content != "checking file" ||
				len(canonical.Messages[2].ToolCalls) != 1 || canonical.Messages[2].ToolCalls[0].ID != "call-read-1" ||
				canonical.Messages[2].ToolCalls[0].Function.Name != "read_file" ||
				canonical.Messages[2].ToolCalls[0].Function.Arguments != `{"path":"main.go"}` ||
				canonical.Messages[3].Role != "tool" || canonical.Messages[3].ToolCallID != "call-read-1" ||
				canonical.Messages[3].Content != "package main" ||
				canonical.Messages[4].Role != "assistant" || canonical.Messages[4].Content != "anthropic answer" ||
				canonical.Messages[5].Role != "assistant" || canonical.Messages[5].Content != "gemini answer" ||
				canonical.Messages[6].Role != "assistant" || canonical.Messages[6].Content != "foreign sealed answer" ||
				canonical.Messages[7].Role != "user" || canonical.Messages[7].Content != "summarize findings" {
				t.Fatalf("visible text or tool IDs changed after CLI projection: %s", req.Body)
			}
		})
	}
}

func TestProjectCLIHistoryPreservesSameOwnerSignedContinuation(t *testing.T) {
	const selected = "fixture/selected-model"
	for _, test := range []struct {
		name   string
		origin string
	}{
		{name: "explicit same model", origin: selected},
		{name: "ambiguous origin", origin: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			signedParts := func(content, thought, signature string) []byte {
				parts := [][]byte{fixtureText(11, thought), fixtureText(12, signature), fixtureText(18, "sealed")}
				if test.origin != "" {
					parts = append(parts, fixtureText(22, test.origin))
				}
				return fixtureText(3, string(fixturePrompt(2, content, parts...)))
			}
			pure := fixtureFrame(0, join(
				fixtureText(21, selected),
				fixtureText(3, string(fixturePrompt(1, "start"))),
				signedParts("same owner answer", "same owner thought", "same-owner-sig"),
				signedParts("", "same owner thought only", "same-owner-sig-only"),
				fixtureText(3, string(fixturePrompt(1, "continue"))),
			))
			projectedPure, err := ProjectCLIHistory(pure)
			if err != nil {
				t.Fatalf("ProjectCLIHistory failed on pure same-owner continuation: %v", err)
			}
			if len(projectedPure) != len(pure) || &projectedPure[0] != &pure[0] {
				t.Fatal("same-owner signed continuation frame was rebuilt or copied")
			}

			mixed := fixtureFrame(0, join(
				fixtureText(21, selected),
				fixtureText(3, string(fixturePrompt(1, "start"))),
				fixtureText(3, string(fixturePrompt(2, "earlier provider answer",
					fixtureText(15, "resp_prior"), fixtureText(19, "final_answer"), fixtureText(22, "prior/other")))),
				signedParts("same owner answer", "same owner thought", "same-owner-sig"),
				signedParts("", "same owner thought only", "same-owner-sig-only"),
				fixtureText(3, string(fixturePrompt(1, "continue"))),
			))
			projectedMixed, err := ProjectCLIHistory(mixed)
			if err != nil {
				t.Fatalf("ProjectCLIHistory failed on mixed history: %v", err)
			}
			if strings.Contains(string(projectedMixed), "resp_prior") || strings.Contains(string(projectedMixed), "final_answer") {
				t.Fatal("provider metadata remained on earlier turn")
			}
			req, envelope, err := DecodeDesktopChat(t.Context(), fixtureHeaders(), projectedMixed)
			if err != nil {
				t.Fatalf("DecodeDesktopChat rejected projected same-owner continuation: %v", err)
			}
			if len(envelope.Claims) != 2 ||
				envelope.Claims[0].Digest != SignatureDigest([]byte("same-owner-sig")) ||
				envelope.Claims[0].Format != "sealed" || envelope.Claims[0].Model != test.origin ||
				envelope.Claims[1].Digest != SignatureDigest([]byte("same-owner-sig-only")) ||
				!strings.Contains(string(envelope.Payload), "same-owner-sig") ||
				!strings.Contains(string(envelope.Payload), "same owner thought only") {
				t.Fatalf("same-owner signed continuation claims were altered: %+v", envelope.Claims)
			}
			if !strings.Contains(string(req.Body), "earlier provider answer") ||
				!strings.Contains(string(req.Body), "same owner answer") {
				t.Fatalf("visible history lost alongside same-owner continuation: %s", req.Body)
			}
			if _, err := (Adapter{}).Decode(t.Context(), fixtureHeaders(), projectedMixed); err == nil {
				t.Fatal("direct Adapter accepted signed continuation")
			}
		})
	}
}

func TestProjectCLIHistoryNoChangeReturnsOriginalFrame(t *testing.T) {
	const selected = "fixture/selected-model"
	toolCall := join(fixtureText(1, "call-1"), fixtureText(2, "read_file"), fixtureText(3, `{"path":"main.go"}`))
	payload := join(
		fixtureText(21, selected),
		fixtureText(3, string(fixturePrompt(5, "system rules", fixtureText(8, string(fixtureNumber(1, 1)))))),
		fixtureText(3, string(fixturePrompt(1, "inspect main.go"))),
		fixtureText(3, string(fixturePrompt(2, "checking file", fixtureText(6, string(toolCall))))),
		fixtureText(3, string(fixturePrompt(4, "package main", fixtureText(7, "call-1")))),
		fixtureText(3, string(fixturePrompt(1, "continue"))),
	)
	ordinary := fixtureFrame(0, payload)
	projected, err := ProjectCLIHistory(ordinary)
	if err != nil {
		t.Fatalf("ProjectCLIHistory failed on ordinary CLI turn: %v", err)
	}
	if len(projected) != len(ordinary) || &projected[0] != &ordinary[0] {
		t.Fatal("ordinary CLI turn was rebuilt or copied")
	}

	emptyPrompts := fixtureFrame(0, fixtureText(21, selected))
	projectedEmpty, err := ProjectCLIHistory(emptyPrompts)
	if err != nil {
		t.Fatalf("ProjectCLIHistory failed on empty prompt list: %v", err)
	}
	if len(projectedEmpty) != len(emptyPrompts) || &projectedEmpty[0] != &emptyPrompts[0] {
		t.Fatal("empty prompt frame was rebuilt or copied")
	}

	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	if _, err := gz.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	projectedGzip, err := ProjectCLIHistory(fixtureFrame(1, zipped.Bytes()))
	if err != nil {
		t.Fatalf("ProjectCLIHistory failed on gzipped ordinary CLI turn: %v", err)
	}
	if !bytes.Equal(projectedGzip, ordinary) {
		t.Fatal("gzipped ordinary CLI turn did not decode to exact uncompressed frame")
	}
}

func TestProjectCLIHistoryRejectsMalformedUnsupportedAndAmbiguousRole(t *testing.T) {
	const selected = "fixture/selected-model"
	toolCall := join(fixtureText(1, "call-1"), fixtureText(2, "read"), fixtureText(3, "{}"))
	image := join(fixtureText(1, "aW1hZ2U="), fixtureText(2, "image/png"))
	wrap := func(prompts ...[]byte) []byte {
		parts := append([][]byte{fixtureText(21, selected)}, prompts...)
		return fixtureFrame(0, join(parts...))
	}
	prompt := func(raw []byte) []byte {
		return fixtureText(3, string(raw))
	}

	for name, body := range map[string][]byte{
		"invalid connect frame":      {0, 0, 0, 0, 9, 1},
		"malformed protobuf":         fixtureFrame(0, []byte{0x1a, 0x05, 0x80}),
		"invalid model newline":      fixtureFrame(0, join(fixtureText(21, "model\nbad"), prompt(fixturePrompt(1, "hi")))),
		"missing role":               wrap(prompt(fixtureText(3, "no role"))),
		"zero role":                  wrap(prompt(fixturePrompt(0, "zero role"))),
		"unknown role":               wrap(prompt(fixturePrompt(3, "unknown role"))),
		"ambiguous duplicate role":   wrap(prompt(join(fixtureNumber(2, 1), fixtureNumber(2, 2), fixtureText(3, "both")))),
		"unknown prompt field 14":    wrap(prompt(fixturePrompt(2, "answer", fixtureText(14, "opaque-sentinel")))),
		"unknown prompt field 20":    wrap(prompt(fixturePrompt(2, "answer", fixtureText(20, "opaque-sentinel")))),
		"unknown prompt field 21":    wrap(prompt(fixturePrompt(2, "answer", fixtureText(21, "opaque-sentinel")))),
		"unknown prompt field 99":    wrap(prompt(fixturePrompt(2, "answer", fixtureText(99, "opaque-sentinel")))),
		"tool result error":          wrap(prompt(fixturePrompt(1, "hi")), prompt(fixturePrompt(2, "", fixtureText(6, string(toolCall)))), prompt(fixturePrompt(4, "failed", fixtureText(7, "call-1"), fixtureNumber(9, 1)))),
		"assistant tool error":       wrap(prompt(fixturePrompt(2, "answer", fixtureNumber(9, 1)))),
		"tool missing call id":       wrap(prompt(fixturePrompt(4, "output"))),
		"user tool call id":          wrap(prompt(fixturePrompt(1, "hi", fixtureText(7, "call-1")))),
		"user output id":             wrap(prompt(fixturePrompt(1, "hi", fixtureText(15, "opaque-sentinel")))),
		"user thinking id":           wrap(prompt(fixturePrompt(1, "hi", fixtureText(16, "opaque-sentinel")))),
		"user gemini signature":      wrap(prompt(fixturePrompt(1, "hi", fixtureText(17, "opaque-sentinel")))),
		"user phase":                 wrap(prompt(fixturePrompt(1, "hi", fixtureText(19, "commentary")))),
		"user generation model":      wrap(prompt(fixturePrompt(1, "hi", fixtureText(22, "prior/model")))),
		"user redacted thinking":     wrap(prompt(fixturePrompt(1, "hi", fixtureNumber(13, 1)))),
		"user signature":             wrap(prompt(fixturePrompt(1, "hi", fixtureText(12, "opaque-sentinel")))),
		"tool output id":             wrap(prompt(fixturePrompt(4, "ok", fixtureText(7, "call-1"), fixtureText(15, "opaque-sentinel")))),
		"system phase":               wrap(prompt(fixturePrompt(5, "sys", fixtureText(19, "commentary")))),
		"assistant image":            wrap(prompt(fixturePrompt(2, "answer", fixtureText(10, string(image))))),
		"token count overflow":       wrap(prompt(fixturePrompt(2, "answer", fixtureNumber(4, 1<<32)))),
		"invalid telemetry bool":     wrap(prompt(fixturePrompt(2, "answer", fixtureNumber(5, 2)))),
		"invalid redacted bool":      wrap(prompt(fixturePrompt(2, "answer", fixtureNumber(13, 2)))),
		"malformed generation":       wrap(prompt(fixturePrompt(2, "answer", fixtureText(22, "bad\nmodel")))),
		"oversized generation":       wrap(prompt(fixturePrompt(2, "answer", fixtureText(22, strings.Repeat("x", 513))))),
		"malformed output id":        wrap(prompt(fixturePrompt(2, "answer", fixtureText(15, "resp\nid")))),
		"malformed phase":            wrap(prompt(fixturePrompt(2, "answer", fixtureText(19, " commentary ")))),
		"stray signature format":     wrap(prompt(fixturePrompt(2, "answer", fixtureText(18, "anthropic")))),
		"sealed missing thinking":    wrap(prompt(fixturePrompt(2, "answer", fixtureText(12, "sig"), fixtureText(18, "sealed")))),
		"sealed missing signature":   wrap(prompt(fixturePrompt(2, "answer", fixtureText(11, "thought"), fixtureText(18, "sealed")))),
		"sealed blank signature":     wrap(prompt(fixturePrompt(2, "answer", fixtureText(11, "thought"), fixtureText(12, "   "), fixtureText(18, "sealed")))),
		"sealed conflicting output":  wrap(prompt(fixturePrompt(2, "answer", fixtureText(11, "thought"), fixtureText(12, "sig"), fixtureText(18, "sealed"), fixtureText(15, "resp_1"), fixtureText(22, selected)))),
		"sealed conflicting gemini":  wrap(prompt(fixturePrompt(2, "answer", fixtureText(11, "thought"), fixtureText(12, "sig"), fixtureText(18, "sealed"), fixtureText(17, "gem"), fixtureText(22, selected)))),
		"late system after omitted":  wrap(prompt(fixturePrompt(2, "", fixtureNumber(13, 1))), prompt(fixturePrompt(5, "late system")), prompt(fixturePrompt(1, "hi"))),
		"all prompts metadata only":  wrap(prompt(fixturePrompt(2, "", fixtureNumber(13, 1)))),
		"bad cache on metadata turn": wrap(prompt(fixturePrompt(2, "", fixtureNumber(13, 1), fixtureText(8, string(fixtureNumber(1, 9))))), prompt(fixturePrompt(1, "hi"))),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ProjectCLIHistory(body); err == nil {
				t.Fatalf("ProjectCLIHistory accepted %s", name)
			} else if strings.Contains(err.Error(), "opaque-sentinel") {
				t.Fatalf("ProjectCLIHistory error leaked payload content: %v", err)
			}
		})
	}
}
