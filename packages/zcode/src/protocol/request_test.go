package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestReasoningFromNativeFixtures(t *testing.T) {
	for _, sample := range []struct {
		body string
		want string
	}{
		{`{"model":"GLM-5.2","thinking":{"type":"disabled","extra":"kept"},"output_config":{"effort":"none","format":"keep"},"messages":[]}`, `{"thinking":{"type":"disabled","extra":"kept"},"output_config":{"format":"keep"}}`},
		{`{"model":"GLM-5.3","thinking":{"type":"disabled"},"messages":[]}`, `{"thinking":{"type":"enabled"},"output_config":{"effort":"low"}}`},
		{`{"model":"GLM-5.3","thinking":{"type":"adaptive","budget_tokens":8192,"display":"summarized"},"messages":[]}`, `{"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`},
		{`{"model":"GLM-5.2","output_config":{"effort":"low"},"messages":[]}`, `{"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`},
		{`{"model":"GLM-5.3","output_config":{"effort":"xhigh"},"messages":[]}`, `{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`},
	} {
		var raw map[string]json.RawMessage
		json.Unmarshal([]byte(sample.body), &raw)
		var model string
		json.Unmarshal(raw["model"], &model)
		result, _, err := Prepare([]byte(sample.body), model)
		if err != nil {
			t.Fatal(err)
		}
		var actual, expected map[string]json.RawMessage
		json.Unmarshal(result, &actual)
		json.Unmarshal([]byte(sample.want), &expected)
		for key, value := range expected {
			var got, want any
			json.Unmarshal(actual[key], &got)
			json.Unmarshal(value, &want)
			if !equalJSON(got, want) {
				t.Errorf("%s: %s = %s, want %s", model, key, actual[key], value)
			}
		}
	}
}

func equalJSON(left, right any) bool {
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}

func TestSearchToolRoundtripAndOpaqueArguments(t *testing.T) {
	body := []byte(`{"model":"GLM-5.3","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"ToolSearch","input":{"name":"ToolSearch","integer":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"ToolSearchTool is plain text"}]}],"tools":[{"name":"ToolSearch","input_schema":{}},{"name":"Read","defer_loading":true,"input_schema":{}},{"name":"DeferredToolPlaceholder","input_schema":{}}],"tool_choice":{"type":"tool","name":"ToolSearch"}}`)
	got, renamed, err := Prepare(body, "GLM-5.3")
	if err != nil || !renamed {
		t.Fatalf("prepare: %v, %v", renamed, err)
	}
	if !bytes.Contains(got, []byte(`9007199254740993`)) || !bytes.Contains(got, []byte(`"name":"ToolSearch"`)) ||
		bytes.Contains(got, []byte(`defer_loading`)) || bytes.Contains(got, []byte(`DeferredToolPlaceholder`)) {
		t.Fatalf("opaque arguments or tool schema changed: %s", got)
	}
	restored, err := Restore([]byte(`{"type":"message","content":[{"type":"tool_use","name":"ToolSearchTool","input":{"name":"ToolSearchTool"}}]}`), true)
	if err != nil || !bytes.Contains(restored, []byte(`"name":"ToolSearch","type":"tool_use"`)) ||
		!bytes.Contains(restored, []byte(`"input":{"name":"ToolSearchTool"}`)) {
		t.Fatalf("restore: %s, %v", restored, err)
	}
}

func TestAliasCollisionRefusedRatherThanHidingTools(t *testing.T) {
	_, _, err := Prepare([]byte(`{"model":"GLM-5.3","messages":[],"tools":[{"name":"ToolSearch"},{"name":"ToolSearchTool"}]}`), "GLM-5.3")
	if err == nil {
		t.Fatal("ToolSearch alias collision accepted")
	}
}

func TestMalformedAndMismatchedBodiesFail(t *testing.T) {
	for _, body := range []string{
		`null`, `{}`, `{"model":"other","messages":[]}`, `{"model":"GLM-5.3","messages":{}}`,
		`{"model":"GLM-5.3","messages":[],"thinking":[]}`, `{"model":"GLM-5.3","messages":[],"output_config":false}`,
		`{"model":"GLM-5.3","messages":[]} {}`, `{"model":"GLM-5.3","model":"GLM-5.2","messages":[]}`,
	} {
		if _, _, err := Prepare([]byte(body), "GLM-5.3"); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestPrepareTransposesRepeatedKeysInHistoricalToolInput(t *testing.T) {
	const args = `{"plan":[{"step":"Check","status":"pending","status":"pending"}]}`
	const result = "failed to parse function arguments: duplicate field status"
	body := []byte(`{"model":"GLM-5.4","messages":[
		{"content":[{"input":` + args + `,"id":"call_plan","type":"tool_use","name":"update_plan"}],"role":"assistant"},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_plan","content":"` + result + `"}]}
	]}`)
	if _, err := ReadObject(body); err == nil {
		t.Fatal("generic strict reader accepted repeated fields")
	}
	prepared, _, err := Prepare(body, "GLM-5.4")
	if err != nil {
		t.Fatalf("ZCode could not translate historical tool input: %v", err)
	}
	value, err := ReadObject(prepared)
	if err != nil {
		t.Fatal(err)
	}
	messages := value["messages"].([]any)
	call := object(object(messages[0])["content"].([]any)[0])
	reply := object(object(messages[1])["content"].([]any)[0])
	if input := object(call["input"]); len(input) != 1 || input["input"] != args {
		t.Fatalf("original arguments lost: %v", input)
	}
	if call["name"] != "update_plan" || call["id"] != "call_plan" || reply["tool_use_id"] != call["id"] || reply["content"] != result {
		t.Fatalf("historical call or result changed: call=%v reply=%v", call, reply)
	}
}

func TestPrepareRefusesRepeatedKeysOutsideHistoricalToolInput(t *testing.T) {
	for _, body := range []string{
		`{"model":"GLM-5.4","model":"GLM-5.4","messages":[]}`,
		`{"model":"GLM-5.4","messages":[{"role":"assistant","role":"user","content":[{"type":"tool_use","input":{"x":0,"x":0}}]}]}`,
		`{"model":"GLM-5.4","messages":[{"role":"assistant","content":[{"type":"tool_use","input":{"x":0,"x":0},"input":{}}]}]}`,
		`{"model":"GLM-5.4","messages":[{"role":"user","content":[{"type":"tool_use","input":{"x":0,"x":0}}]}]}`,
		`{"model":"GLM-5.4","messages":[{"role":"assistant","content":[{"type":"text","input":{"x":0,"x":0}}]}]}`,
		`{"model":"GLM-5.4","messages":[],"tools":[{"input_schema":{"x":0,"x":0}}]}`,
	} {
		if _, _, err := Prepare([]byte(body), "GLM-5.4"); err == nil {
			t.Fatalf("accepted repeated fields outside historical tool input: %s", body)
		}
	}
}

func TestPrepareKeepsDepthAndByteValidationForRecoveredToolInput(t *testing.T) {
	deep := strings.Repeat("[", 129) + "0" + strings.Repeat("]", 129)
	for _, args := range []string{
		`{"x":0,"x":0,"tail":` + deep + `}`,
		`{"tail":` + deep + `,"x":0,"x":0}`,
		`{"x":0,"x":0,"tail":"` + string([]byte{0xff}) + `"}`,
	} {
		body := []byte(`{"model":"GLM-5.4","messages":[{"role":"assistant","content":[{"type":"tool_use","input":` + args + `}]}]}`)
		if _, _, err := Prepare(body, "GLM-5.4"); err == nil {
			t.Fatal("invalid historical argument depth or encoding accepted")
		}
	}
}

func TestMidConversationSystemWireShape(t *testing.T) {
	input := []byte(`{"model":"GLM-5.3","system":[{"type":"text","text":"top","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"original"},{"role":"system","content":[{"type":"text","text":"reminder"}]},{"role":"system","content":[{"type":"text","text":"cached","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"continue"}]}`)
	want, err := ReadObject(input)
	if err != nil {
		t.Fatal(err)
	}
	messages := want["messages"].([]any)
	object(messages[1])["content"] = "reminder"
	prepared, _, err := Prepare(input, "GLM-5.3")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadObject(prepared)
	if err != nil || !equalJSON(got, want) {
		t.Fatalf("mid-conversation system changed shape or location: %s (%v)", prepared, err)
	}
	for _, invalid := range []string{`null`, `[{"type":"image","text":"wrong"}]`, `[{"type":"text","text":3}]`} {
		body := []byte(`{"model":"GLM-5.3","messages":[{"role":"system","content":` + invalid + `}]}`)
		if _, _, err := Prepare(body, "GLM-5.3"); err == nil {
			t.Fatalf("invalid system message accepted: %s", invalid)
		}
	}
}

func TestOpaqueHistorySignaturesAndUnknownNativeFieldsArePreserved(t *testing.T) {
	body := []byte(`{"model":"GLM-5.3","system":[{"type":"text","text":"fixture system","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"fixture","signature":"synthetic-signature"},{"type":"redacted_thinking","data":"synthetic-sealed-block"},{"type":"tool_use","id":"call","name":"Read","input":{"counter":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":[{"type":"text","text":"fixture"}]},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c3ludGhldGlj"}}]}],"native_future":{"version":17,"value":"preserve"}}`)
	prepared, renamed, err := Prepare(body, "GLM-5.3")
	if err != nil || renamed {
		t.Fatalf("prepare: renamed=%v err=%v", renamed, err)
	}
	before, _ := ReadObject(body)
	after, _ := ReadObject(prepared)
	for _, key := range []string{"system", "messages", "native_future"} {
		if !equalJSON(before[key], after[key]) {
			t.Fatalf("native history field %s changed", key)
		}
	}
}
