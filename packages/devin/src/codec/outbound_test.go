package devin

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestOutboundRequestPreservesCanonicalSemantics(t *testing.T) {
	key := "synthetic-outbound-key"
	body := []byte(`{"model":"swe-2-high","stream":true,"messages":[
		{"role":"system","content":"system","cache_control":{"type":"ephemeral"}},
		{"role":"user","content":"inspect"},
		{"role":"assistant","content":null,"reasoning_content":"thinking","tool_calls":[{"id":"call-1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}]},
		{"role":"tool","tool_call_id":"call-1","content":[{"type":"text","text":"result"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aW1hZ2U="}}]}],
		"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"},"strict":true}}],
		"tool_choice":{"type":"function","function":{"name":"read"}},"parallel_tool_calls":false,
		"max_tokens":1234,"temperature":0,"top_p":0,"stop":["stop1","stop2"],"seed":42,"prompt_cache_key":"cache"}`)
	result, err := EncodeChatRequest(body, key)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Stream || result.Model != "swe-2-high" {
		t.Fatal("canonical model or stream mode changed")
	}
	fields, err := readMessage(result.Payload, nil)
	if err != nil || fields.number(7) != 5 || fields.text(21) != "swe-2-high" || len(fields[3]) != 4 || fields.text(27) != "cache" {
		t.Fatal("native request fields differ:", err)
	}
	if fields.number(20) != 1 {
		t.Fatalf("native planner mode = %d, want 1", fields.number(20))
	}
	metadata, err := readMessage(fields.data(1), nil)
	if err != nil || metadata.text(3) != key || metadata.text(12) != "chisel" || metadata.text(28) != "chisel" {
		t.Fatal("credential metadata differed")
	}
	configuration, err := readMessage(fields.data(8), nil)
	if err != nil || configuration.number(2) != 1234 || configuration.number(3) != 400 || configuration.number(7) != 40 ||
		!bytes.Equal(configuration.data(5), make([]byte, 8)) || !bytes.Equal(configuration.data(8), make([]byte, 8)) {
		t.Fatal("caller zero sampling or native defaults changed")
	}
	for index, native := range fields[3] {
		prompt, err := decodePrompt(native.b)
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 && prompt["role"] != "system" || index == 2 && prompt["reasoning_content"] != "thinking" ||
			index == 3 && prompt["tool_call_id"] != "call-1" {
			t.Fatal("history changed")
		}
	}
	if !bytes.Contains(fields[3][3].b, []byte("aW1hZ2U=")) || bytes.Contains(fields[3][3].b, []byte("no output")) {
		t.Fatal("tool-result image lost or output fabricated")
	}
}

func TestOutboundImageOnlyToolResultUsesNativePlaceholder(t *testing.T) {
	for _, next := range []struct {
		name string
		turn string
	}{
		{"trailing result", ""},
		{"before user text", `,{"role":"user","content":"describe the image"}`},
	} {
		t.Run(next.name, func(t *testing.T) {
			body := []byte(`{"model":"swe-2","messages":[
				{"role":"user","content":"read an image"},
				{"role":"assistant","tool_calls":[{"id":"call_read1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"call_read1","content":[{"type":"text","text":""},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}}]}` + next.turn + `]}`)
			encoded, err := EncodeChatRequest(body, "fixture-key")
			if err != nil {
				t.Fatal(err)
			}
			request, err := readMessage(encoded.Payload, nil)
			wantPrompts := 3
			if next.turn != "" {
				wantPrompts++
			}
			if err != nil || len(request[3]) != wantPrompts {
				t.Fatalf("unexpected native prompt count: %d, %v", len(request[3]), err)
			}
			tool, err := readMessage(request[3][2].b, nil)
			if err != nil || tool.number(2) != 4 || tool.text(7) != NativeToolID("call_read1") ||
				tool.text(3) != "(no output)" || len(tool[10]) != 1 {
				t.Fatalf("image-only tool prompt changed: %v, %v", tool, err)
			}
			image, err := readMessage(tool[10][0].b, nil)
			if err != nil || image.text(1) != "aGk=" || image.text(2) != "image/png" {
				t.Fatalf("image payload changed: %v, %v", image, err)
			}
			if next.turn != "" {
				user, err := readMessage(request[3][3].b, nil)
				if err != nil || user.number(2) != 1 || user.text(3) != "describe the image" || len(user[10]) != 0 {
					t.Fatalf("user prompt inherited the tool image: %v, %v", user, err)
				}
			}
		})
	}
}

func TestOutboundChatPreservesTextAfterUserImages(t *testing.T) {
	body := []byte(`{"model":"swe-2-1","stream":true,"store":false,"messages":[
		{"role":"user","cache_control":{"type":"ephemeral"},"content":[
			{"type":"text","text":"before"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,AQ=="}},
			{"type":"text","text":"between"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,Ag=="}},
			{"type":"text","text":"after"}]},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call-1","content":"result"}]}`)
	encoded, err := EncodeChatRequest(body, "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	fields, err := readMessage(encoded.Payload, nil)
	if err != nil || len(fields[3]) != 5 {
		t.Fatalf("expected three user prompts and the unchanged tool exchange: %v", err)
	}
	for index, want := range []struct {
		text   string
		images []string
	}{
		{"before", []string{"AA==", "AQ=="}},
		{"between", []string{"Ag=="}},
		{"after", nil},
	} {
		prompt, err := readMessage(fields[3][index].b, chatPromptSchema)
		if err != nil || prompt.number(2) != 1 || prompt.text(3) != want.text || len(prompt[10]) != len(want.images) ||
			(len(prompt[8]) != 0) != (index == 2) {
			t.Fatalf("user prompt %d lost its role, order, content or cache boundary: %v", index, err)
		}
		for imageIndex, wantImage := range want.images {
			image, err := readMessage(prompt[10][imageIndex].b, nil)
			if err != nil || image.text(1) != wantImage {
				t.Fatalf("user prompt %d image %d changed: %v", index, imageIndex, err)
			}
		}
	}
	result, err := decodePrompt(fields[3][4].b)
	if err != nil || result["role"] != "tool" || result["tool_call_id"] != "call-1" || result["content"] != "result" {
		t.Fatalf("tool result changed: %v", err)
	}
}

func TestOutboundRefusesLossyCanonicalInputs(t *testing.T) {
	for name, body := range map[string]string{
		"unknown control":     `{"model":"swe","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_object"}}`,
		"signed history":      `{"model":"swe","messages":[{"role":"assistant","content":"x","reasoning_details":[{"type":"reasoning.text","text":"x","signature":"secret"}]}]}`,
		"missing tool result": `{"model":"swe","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
		"orphan result":       `{"model":"swe","messages":[{"role":"tool","tool_call_id":"c","content":"x"}]}`,
		"remote image":        `{"model":"swe","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]}]}`,
		"ordered tool result": `{"model":"swe","messages":[{"role":"user","content":"inspect"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,eA=="}},{"type":"text","text":"after"}]}]}`,
		"late system":         `{"model":"swe","messages":[{"role":"user","content":"x"},{"role":"system","content":"late"}]}`,
		"sampling":            `{"model":"swe","messages":[{"role":"user","content":"x"}],"top_p":2}`,
		"two completions":     `{"model":"swe","messages":[{"role":"user","content":"x"}],"n":2}`,
		"conflict":            `{"model":"swe","messages":[{"role":"user","content":"x"}],"max_tokens":1,"max_completion_tokens":2}`,
		"duplicate":           `{"model":"a","model":"swe","messages":[{"role":"user","content":"x"}]}`,
		"negative seed":       `{"model":"swe","messages":[{"role":"user","content":"x"}],"seed":-1}`,
		"unknown metadata":    `{"model":"swe","messages":[{"role":"user","content":"x"}],"metadata":{"credential":"private"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			value, err := EncodeChatRequest([]byte(body), "private-credential")
			if err == nil || len(value.Payload) != 0 || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "secret") {
				t.Fatalf("lossy request accepted or private data disclosed: %v", err)
			}
		})
	}
	for _, key := range []string{"", "key\nprivate", " key", "ключ"} {
		if _, err := NativeMetadata(key); err == nil {
			t.Fatal("invalid credential accepted")
		}
	}
}

func TestOutboundChatAcceptsDisabledStorage(t *testing.T) {
	request := `{"model":"swe-2","stream":true,"stream_options":{"include_usage":true},
		"messages":[{"role":"system","content":"Return one word."},{"role":"user","content":"ready"}],
		"temperature":0,"max_completion_tokens":1024,"reasoning_effort":"medium","store":%s}`
	for _, store := range []string{"false", "null", "true", `"false"`} {
		t.Run(store, func(t *testing.T) {
			body := strings.Replace(request, "%s", store, 1)
			encoded, err := EncodeChatRequest([]byte(body), "synthetic-outbound-key")
			if store == "true" || store == `"false"` {
				if err == nil || len(encoded.Payload) != 0 {
					t.Fatal("unsupported storage option produced a native request")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !encoded.Stream || encoded.Model != "swe-2" || encoded.Effort != "medium" || len(encoded.Payload) == 0 {
				t.Fatal("disabled storage changed the request plan")
			}
		})
	}
}

func TestOutboundToolIDReversibleWithoutCollision(t *testing.T) {
	for _, value := range []string{"plain-id", "Bash:0#abc", "dv_YmFzZQ", "utf8-имя"} {
		encoded := CanonicalToolID(value)
		if NativeToolID(encoded) != value {
			t.Fatal("native tool ID roundtrip failed")
		}
	}
	if NativeToolID("dv_%%%") != "dv_%%%" {
		t.Fatal("malformed external tool id was rewritten")
	}
}

func nativeStreamFixture(parts ...[]byte) []byte {
	var body []byte
	for _, part := range parts {
		body = append(body, fixtureFrame(0, part)...)
	}
	return append(body, fixtureFrame(2, []byte(`{"metadata":{}}`))...)
}

func TestOutboundNativeStreamToolsSignaturesUsage(t *testing.T) {
	first := join(fixtureText(3, "answer"), fixtureText(9, "thinking"),
		fixtureText(10, "signature"), fixtureText(21, "anthropic"),
		fixtureText(23, "actual-model"), fixtureText(25, "analysis"),
		fixtureText(6, string(join(fixtureText(1, "Bash:0#id"), fixtureText(2, "read"), fixtureText(3, `{"path":`)))))
	last := join(fixtureText(6, string(fixtureText(3, `"a"}`))), fixtureNumber(5, 10),
		fixtureText(7, string(join(fixtureNumber(2, 7), fixtureNumber(3, 0), fixtureNumber(4, 2), fixtureNumber(5, 3)))))
	var events []NativeDelta
	summary, err := ReadNativeStream(context.Background(), bytes.NewReader(nativeStreamFixture(first, last)), false,
		func(delta NativeDelta) error { events = append(events, delta); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Signature != "signature" || events[0].SignatureType != "anthropic" ||
		events[0].ActualModelUID != "actual-model" || events[0].Phase != "analysis" || !bytes.Equal(events[0].Raw, first) {
		t.Fatal("native provenance or content lost")
	}
	if summary.Stop != 10 || summary.Usage == nil || *summary.Usage != (NativeUsage{Input: 7, Output: 0, CacheWrite: 2, CacheRead: 3}) {
		t.Fatalf("native zero tokens were estimated or usage changed: %+v", summary)
	}
}

func TestOutboundConnectGzipAndBoundaries(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 8193)
	framed, compressed, err := EncodeConnectRequest(payload)
	if err != nil || !compressed {
		t.Fatal("large native request not compressed")
	}
	_, decoded, err := ReadConnectFrame(bytes.NewReader(framed), true)
	if err != nil || !bytes.Equal(payload, decoded) {
		t.Fatal("native gzip roundtrip failed")
	}
	if _, _, err := ReadConnectFrame(bytes.NewReader(framed), false); err == nil {
		t.Fatal("gzip accepted without negotiation")
	}
	var zip bytes.Buffer
	writer := gzip.NewWriter(&zip)
	_, _ = writer.Write([]byte("x"))
	_ = writer.Close()
	for name, body := range map[string][]byte{
		"short header": {0, 0},
		"truncated":    fixtureFrame(0, []byte("x"))[:5],
		"flags":        fixtureFrame(4, nil),
		"gzip members": fixtureFrame(1, append(bytes.Clone(zip.Bytes()), zip.Bytes()...)),
		"gzip tail":    fixtureFrame(1, append(bytes.Clone(zip.Bytes()), 0)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := ReadConnectFrame(bytes.NewReader(body), true); err == nil {
				t.Fatal("malformed Connect frame accepted")
			}
		})
	}
}

func TestOutboundNativeStreamRefusesTruncationAndControlLoss(t *testing.T) {
	text := join(fixtureText(3, "text"), fixtureNumber(5, 2))
	for name, body := range map[string][]byte{
		"missing terminal":        fixtureFrame(0, text),
		"missing stop":            nativeStreamFixture(fixtureText(3, "text")),
		"incomplete":              nativeStreamFixture(join(fixtureText(3, "text"), fixtureNumber(5, 1))),
		"trailing frame":          append(nativeStreamFixture(text), fixtureFrame(0, text)...),
		"content filter":          nativeStreamFixture(join(fixtureText(3, "text"), fixtureNumber(5, 11))),
		"redacted":                nativeStreamFixture(join(fixtureText(3, "text"), fixtureNumber(8, 1), fixtureNumber(5, 2))),
		"opaque Gemini signature": nativeStreamFixture(join(fixtureText(3, "text"), fixtureText(20, "\x00opaque"), fixtureNumber(5, 2))),
		"model change":            nativeStreamFixture(join(fixtureText(3, "text"), fixtureText(30, ""), fixtureNumber(5, 2))),
		"unknown response":        nativeStreamFixture(join(fixtureText(3, "text"), fixtureNumber(31, 1), fixtureNumber(5, 2))),
		"empty tools":             nativeStreamFixture(join(fixtureText(6, ""), fixtureNumber(5, 10))),
		"incomplete tool json":    nativeStreamFixture(join(fixtureText(6, string(join(fixtureText(1, "c"), fixtureText(2, "f"), fixtureText(3, "{")))), fixtureNumber(5, 10))),
		"data after stop":         nativeStreamFixture(text, fixtureText(3, "later")),
		"vendor secret error":     fixtureFrame(2, []byte(`{"error":{"code":"PRIVATE-secret","message":"PRIVATE-secret"}}`)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadNativeStream(context.Background(), bytes.NewReader(body), false, nil)
			if err == nil || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("native failure was hidden or disclosed vendor text: %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadNativeStream(ctx, bytes.NewReader(nil), false, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("native cancellation identity lost")
	}
	if _, err := ReadNativeStream(context.Background(), bytes.NewReader(nativeStreamFixture(text)), false,
		func(NativeDelta) error { return io.ErrClosedPipe }); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal("native consumer failure ignored")
	}
}

func TestOutboundModelsUseGeneratedFeaturesAndExplicitAvailability(t *testing.T) {
	features := join(fixtureNumber(12, 1), fixtureNumber(15, 1))
	info := join(fixtureNumber(4, 65536), fixtureNumber(13, 8192), fixtureText(23, "swe"),
		fixtureText(6, string(features)))
	model := join(fixtureText(22, "swe-2-high"), fixtureText(1, "SWE high"),
		fixtureNumber(5, 1), fixtureNumber(24, 4), fixtureText(23, string(info)))
	disabled := join(fixtureText(22, "disabled"), fixtureNumber(4, 1))
	router := join(fixtureText(22, "router"), fixtureText(23, string(fixtureNumber(25, 1))))
	catalog := join(fixtureText(1, string(model)), fixtureText(1, string(disabled)), fixtureText(1, string(router)))
	models, err := DecodeNativeModels(catalog)
	if err != nil || len(models) != 1 || !models[0].Tools || !models[0].Thinking || !models[0].Images ||
		!models[0].Free || models[0].Context != 65536 || models[0].MaxOutput != 8192 {
		t.Fatalf("native account model features changed: %+v %v", models, err)
	}
	for _, malformed := range [][]byte{nil, fixtureText(1, ""), join(fixtureText(1, string(model)), fixtureText(1, string(model)))} {
		if _, err := DecodeNativeModels(malformed); err == nil {
			t.Fatal("empty or ambiguous native model catalog accepted")
		}
	}
}

func TestOutboundRoundtripRetainsMetadataButNeverUsesItAsCredential(t *testing.T) {
	body := []byte(`{"model":"swe","messages":[{"role":"user","content":"x"}],"metadata":{"devin_cascade_id":"cascade","devin_session_id":"session"}}`)
	result, err := EncodeChatRequest(body, "selected-key")
	if err != nil {
		t.Fatal(err)
	}
	fields, _ := readMessage(result.Payload, nil)
	metadata, _ := readMessage(fields.data(1), nil)
	if fields.text(16) != "cascade" || fields.text(28) != "session" || metadata.text(3) != "selected-key" {
		t.Fatal("canonical correlation became authority")
	}
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) != nil || parsed["metadata"] == nil {
		t.Fatal("input bytes mutated")
	}
}
