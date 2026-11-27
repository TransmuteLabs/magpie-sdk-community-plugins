package devin

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestRecoveredCompletionConfiguration(t *testing.T) {
	configuration := join(
		fixtureNumber(1, 1), fixtureNumber(2, 4096),
		fixtureDouble(5, 0.5), fixtureDouble(8, 0.9),
		fixtureText(9, "first-stop"), fixtureText(9, "second-stop"),
		fixtureNumber(10, 42), fixtureText(17, "priority"),
	)
	output := map[string]any{}
	if err := decodeSampling(configuration, output); err != nil {
		t.Fatal(err)
	}
	if output["n"] != 1 || output["max_tokens"] != uint64(4096) || output["seed"] != int64(42) || output["service_tier"] != "priority" {
		t.Fatalf("recovered controls lost: %#v", output)
	}
	patterns, ok := output["stop"].([]string)
	if !ok || len(patterns) != 2 || patterns[0] != "first-stop" || patterns[1] != "second-stop" {
		t.Fatalf("native stop order lost: %#v", output["stop"])
	}
}

func TestRecoveredUnsupportedControlsAreNamed(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload []byte
	}{
		{"max_newlines", fixtureNumber(3, 400)},
		{"top_k", fixtureNumber(7, 40)},
		{"first_temperature", fixtureDouble(6, 0.5)},
		{"last_message_is_partial", fixtureNumber(15, 1)},
		{"return_logprob", fixtureNumber(16, 1)},
		{"response_format_json_schema", fixtureText(19, `{"type":"object"}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := decodeSampling(test.payload, map[string]any{})
			if err == nil || !strings.Contains(err.Error(), test.name) {
				t.Fatalf("native semantic control disappeared: %v", err)
			}
		})
	}
	if err := decodeSampling(fixtureNumber(1, 2), map[string]any{}); err == nil {
		t.Fatal("single-response adapter accepted multiple completions")
	}
	if err := decodeSampling(fixtureNumber(10, math.MaxUint64), map[string]any{}); err == nil {
		t.Fatal("native unsigned seed overflowed canonical representation")
	}
}

func TestRecoveredInactiveControlsKeepProtoDefaults(t *testing.T) {
	configuration := join(
		fixtureNumber(3, 0), fixtureNumber(7, 0), fixtureNumber(15, 0),
		fixtureDouble(4, 0), fixtureDouble(6, math.Copysign(0, -1)),
	)
	if err := decodeSampling(configuration, map[string]any{}); err != nil {
		t.Fatal("inactive native defaults became an unsupported request:", err)
	}
}

func TestDesktopSamplingOnlyAcceptsBundledDefaults(t *testing.T) {
	requestWithSampling := func(newlines, topK uint64, extra ...[]byte) []byte {
		return fixtureFrame(0, fixtureRequest(fixtureText(8, string(join(
			fixtureNumber(1, 1), fixtureNumber(2, 4096), fixtureNumber(3, newlines),
			fixtureDouble(5, 1), fixtureNumber(7, topK), fixtureDouble(8, 0.95), join(extra...),
		)))))
	}
	defaults := requestWithSampling(400, 40)
	request, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), defaults)
	if err != nil {
		t.Fatal(err)
	}
	var canonical map[string]any
	if err := json.Unmarshal(request.Body, &canonical); err != nil {
		t.Fatal(err)
	}
	if canonical["n"] != float64(1) || canonical["max_tokens"] != float64(4096) ||
		canonical["temperature"] != float64(1) || canonical["top_p"] != 0.95 ||
		canonical["max_newlines"] != nil || canonical["top_k"] != nil {
		t.Fatalf("incorrect canonical sampling for Desktop defaults: %s", request.Body)
	}
	if _, err := (Adapter{}).Decode(t.Context(), fixtureHeaders(), defaults); err == nil ||
		!strings.Contains(err.Error(), "max_newlines") {
		t.Fatalf("ordinary adapter accepted native defaults: %v", err)
	}
	for _, test := range []struct {
		name string
		body []byte
	}{
		{"max_newlines", requestWithSampling(399, 40)},
		{"top_k", requestWithSampling(400, 41)},
		{"invalid protobuf field 3", requestWithSampling(400, 40, fixtureNumber(3, 400))},
		{"return_logprob", requestWithSampling(400, 40, fixtureNumber(16, 1))},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), test.body)
			if err == nil || !strings.Contains(err.Error(), test.name) {
				t.Fatalf("expected strict sampling refusal %q, got %v", test.name, err)
			}
		})
	}
}

func TestDesktopResumeIgnoresOnlyAssistantGenerationModel(t *testing.T) {
	history := func(role uint64, metadata ...[]byte) []byte {
		return fixtureFrame(0, fixtureRequest(
			fixtureText(3, string(fixturePrompt(role, "prior response", metadata...))),
			fixtureText(3, string(fixturePrompt(1, "continue"))),
		))
	}
	priorModel := fixtureText(22, "prior/model")
	body := history(2, priorModel)
	request, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), body)
	if err != nil {
		t.Fatal(err)
	}
	var canonical struct {
		Model    string
		Messages []struct{ Role, Content string }
	}
	if err := json.Unmarshal(request.Body, &canonical); err != nil {
		t.Fatal(err)
	}
	if canonical.Model != "group/test" || len(canonical.Messages) != 3 || canonical.Messages[1].Role != "assistant" ||
		canonical.Messages[1].Content != "prior response" || canonical.Messages[2].Content != "continue" ||
		strings.Contains(string(request.Body), "prior/model") {
		t.Fatalf("incorrect forwarded history: %s", request.Body)
	}
	if _, err := (Adapter{}).Decode(t.Context(), fixtureHeaders(), body); err == nil {
		t.Fatal("ordinary adapter accepted generation provenance")
	}
	for _, test := range []struct {
		name string
		body []byte
	}{
		{"user generation model", history(1, priorModel)},
		{"large generation model", history(2, fixtureText(22, strings.Repeat("x", 513)))},
		{"invalid generation model", history(2, fixtureText(22, "model\nwarning"))},
		{"output ID", history(2, priorModel, fixtureText(15, "response-id"))},
		{"phase", history(2, priorModel, fixtureText(19, "commentary"))},
		{"Gemini signature", history(2, priorModel, fixtureText(17, "signed-state"))},
		{"signed thinking", history(2, priorModel, fixtureText(12, "signed-state"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), test.body); err == nil {
				t.Fatal("local Desktop accepted unsupported history state")
			}
		})
	}
}

func TestDesktopSwitchModelKeepsVisibleHistory(t *testing.T) {
	const selected = "fixture/next-model"
	const previous = "fixture/first-model"
	const oldThought = "old private thought"
	const oldSignature = "old private signature"
	const unsignedThought = "old unsigned thought"
	const currentUnsigned = "current unsigned thought"
	const signedOnly = "current signed thought without visible content"
	const signedOnlySignature = "signed-only fixture signature"
	toolCall := join(fixtureText(1, "read-1"), fixtureText(2, "read"), fixtureText(3, `{}`))
	signed := func(model, content, thought, signature string, extra ...[]byte) []byte {
		parts := append([][]byte{fixtureText(11, thought), fixtureText(12, signature), fixtureText(18, "sealed")}, extra...)
		if model != "" {
			parts = append(parts, fixtureText(22, model))
		}
		return fixtureText(3, string(fixturePrompt(2, content, parts...)))
	}
	for _, test := range []struct {
		name        string
		origin      string
		retainClaim bool
	}{
		{name: "different model"},
		{name: "history also includes the selected model", origin: selected, retainClaim: true},
		{name: "history also includes an ambiguous origin", retainClaim: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parts := [][]byte{fixtureText(21, selected),
				signed(previous, "", oldThought, oldSignature),
				signed(previous, "visible answer", oldThought, oldSignature, fixtureText(6, string(toolCall))),
				fixtureText(3, string(fixturePrompt(4, "visible tool result", fixtureText(7, "read-1")))),
				fixtureText(3, string(fixturePrompt(2, "visible unsigned answer", fixtureText(11, unsignedThought), fixtureText(22, previous)))),
				fixtureText(3, string(fixturePrompt(2, "visible current answer", fixtureText(11, currentUnsigned), fixtureText(22, selected)))),
				fixtureText(3, string(fixturePrompt(2, "", fixtureText(11, currentUnsigned), fixtureText(22, selected)))),
			}
			if test.retainClaim {
				parts = append(parts, signed(test.origin, "retained answer", "retained thought", "retained signature"),
					signed(test.origin, "", signedOnly, signedOnlySignature))
			}
			parts = append(parts, fixtureText(3, string(fixturePrompt(1, "continue after switch"))))
			body := fixtureFrame(0, fixtureRequest(parts...))
			request, envelope, err := DecodeDesktopChat(t.Context(), fixtureHeaders(), body)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{oldThought, oldSignature, unsignedThought, currentUnsigned, previous} {
				if strings.Contains(string(request.Body), forbidden) || strings.Contains(string(envelope.Payload), forbidden) {
					t.Fatalf("previous model's private history was retained: %q", forbidden)
				}
			}
			if strings.Contains(string(request.Body), signedOnly) || strings.Contains(string(request.Body), "retained thought") {
				t.Fatal("portable body retained selected-model signed reasoning")
			}
			var canonical struct {
				Model    string
				Messages []struct {
					Role, Content string
					ToolCallID    string                `json:"tool_call_id"`
					ToolCalls     []struct{ ID string } `json:"tool_calls"`
				}
			}
			if err := json.Unmarshal(request.Body, &canonical); err != nil {
				t.Fatal(err)
			}
			count := 6
			if test.retainClaim {
				count++
			}
			if canonical.Model != selected || len(canonical.Messages) != count ||
				canonical.Messages[1].Role != "assistant" || canonical.Messages[1].Content != "visible answer" ||
				len(canonical.Messages[1].ToolCalls) != 1 || canonical.Messages[1].ToolCalls[0].ID != "read-1" ||
				canonical.Messages[2].Role != "tool" || canonical.Messages[2].Content != "visible tool result" ||
				canonical.Messages[2].ToolCallID != "read-1" || canonical.Messages[3].Content != "visible unsigned answer" ||
				canonical.Messages[4].Content != "visible current answer" ||
				canonical.Messages[count-1].Content != "continue after switch" {
				t.Fatalf("ordinary Desktop history changed: %s", request.Body)
			}
			if test.retainClaim {
				if len(envelope.Claims) != 2 || envelope.Claims[0].Model != test.origin ||
					envelope.Claims[0].Digest != SignatureDigest([]byte("retained signature")) ||
					envelope.Claims[1].Digest != SignatureDigest([]byte(signedOnlySignature)) ||
					!strings.Contains(string(envelope.Payload), "retained signature") ||
					!strings.Contains(string(envelope.Payload), signedOnly) ||
					!strings.Contains(string(envelope.Payload), "visible unsigned answer") ||
					!strings.Contains(string(envelope.Payload), "visible tool result") {
					t.Fatal("same-model or ambiguous origin no longer requires native verification")
				}
			} else if len(envelope.Claims) != 0 || len(envelope.Payload) != 0 {
				t.Fatal("explicit model switch still requires the previous native executor")
			}
			if _, err := (Adapter{}).Decode(t.Context(), fixtureHeaders(), body); err == nil {
				t.Fatal("ordinary Devin ingress accepted unverified signed history")
			}
		})
	}
}

func TestRecoveredSessionTrajectoryAndPlanner(t *testing.T) {
	reference := join(fixtureText(1, "trace-fixture"), fixtureNumber(2, 3), fixtureNumber(3, 4), fixtureNumber(4, 14))
	body := fixtureFrame(0, fixtureRequest(
		fixtureText(15, string(reference)), fixtureText(16, "cascade-fixture"),
		fixtureNumber(20, 3), fixtureText(28, "native-session-fixture"),
	))
	request, err := (Adapter{}).Decode(context.Background(), fixtureHeaders(), body)
	if err != nil {
		t.Fatal(err)
	}
	var canonical map[string]any
	if err := json.Unmarshal(request.Body, &canonical); err != nil {
		t.Fatal(err)
	}
	if request.Session != "native-session-fixture" || canonical["tool_choice"] != "none" {
		t.Fatalf("native session or no-tool mode lost: %+v %s", request, request.Body)
	}
	metadata := canonical["metadata"].(map[string]any)
	if metadata["devin_cascade_id"] != "cascade-fixture" || metadata["devin_trajectory_id"] != "trace-fixture" {
		t.Fatalf("correlation metadata lost: %#v", metadata)
	}
}

func TestDesktopTrajectoryStaysLocalWhenRoutedToDevin(t *testing.T) {
	reference := join(fixtureText(1, "local-trajectory"), fixtureNumber(3, 4), fixtureNumber(4, 14))
	makeRequest := func(trajectory []byte) []byte {
		return fixtureFrame(0, fixtureRequest(fixtureText(15, string(trajectory)),
			fixtureText(16, "local-cascade"), fixtureText(28, "local-session")))
	}
	request, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), makeRequest(reference))
	if err != nil {
		t.Fatal(err)
	}
	outgoing, err := EncodeChatRequest(request.Body, "synthetic-selected-key")
	if err != nil {
		t.Fatalf("local trajectory prevented outbound Devin: %v", err)
	}
	wire, err := readMessage(outgoing.Payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	if request.Session != "local-session" || wire.text(28) != "local-session" ||
		wire.text(16) != "local-cascade" || len(wire[15]) != 0 || strings.Contains(string(outgoing.Payload), "local-trajectory") {
		t.Fatal("local trajectory escaped or supported conversation identity was lost")
	}
	forced := makeRequest(join(reference, fixtureNumber(5, 1)))
	if _, err := (DesktopChatAdapter{}).Decode(t.Context(), fixtureHeaders(), forced); err == nil ||
		!strings.Contains(err.Error(), "force-billable") {
		t.Fatalf("local Desktop accepted a force-billable trajectory: %v", err)
	}
}

func TestRecoveredPlannerConstraintsRefuseConflicts(t *testing.T) {
	for _, body := range [][]byte{
		fixtureRequest(fixtureNumber(20, 2)),
		fixtureRequest(fixtureNumber(20, 3), fixtureText(12, string(fixtureText(1, "auto")))),
		fixtureRequest(fixtureText(15, string(fixtureNumber(5, 1)))),
		fixtureRequest(fixtureText(28, "invalid\r\nsession")),
	} {
		if _, err := (Adapter{}).Decode(context.Background(), fixtureHeaders(), fixtureFrame(0, body)); err == nil {
			t.Fatal("native policy or invalid session accepted")
		}
	}
}
