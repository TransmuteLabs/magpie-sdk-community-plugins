package zcode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"strconv"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestNativeReplyLanguageAndRuntimeFallbackUseOwnedWire(t *testing.T) {
	const runtime = "session/requestRuntimePreferences"
	const language = "session/readReplyLanguage"
	requests := []nativeFrame{
		{ID: json.RawMessage(`1`), Method: runtime, Params: json.RawMessage(`{"sessionId":"session","scope":"runtime-materialization"}`)},
		{ID: json.RawMessage(`"language"`), Method: language, Params: json.RawMessage(`{"sessionId":"session"}`)},
	}
	factory := func(options ModuleOptions) sdk.Module {
		module := NewControlModule(options)
		module.Actions["native.run"] = func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			wire := &nativeWire{stream: stream, opened: sdk.ProcessOpenResult{Handle: "owned"},
				request: nativeRunRequest{SessionID: "session"}, seen: make(map[string]bool)}
			for _, request := range requests {
				if err := wire.notification(ctx, request); err != nil {
					return nil, err
				}
			}
			return map[string]bool{"continued": true}, nil
		}
		return module
	}
	harness := newHarnessModule(t, ModuleOptions{}, struct{}{}, factory)
	const callID = "native-preferences"
	if err := harness.send(sdk.Frame{Kind: sdk.KindCall, ID: callID, Method: sdk.MethodModuleCall,
		Scope:  sdk.Scope{Plugin: ProviderID, Operation: callID, Attempt: 1},
		Params: raw(sdk.ModuleCallRequest{Action: "native.run", Input: json.RawMessage(`{}`)}),
	}); err != nil {
		t.Fatal(err)
	}
	for index, request := range requests {
		var frame sdk.Frame
		if err := harness.read.Decode(&frame); err != nil || frame.Method != sdk.MethodProcessWrite {
			t.Fatalf("%s did not reply on the owned process: %+v %v", request.Method, frame, err)
		}
		var write sdk.ProcessWriteRequest
		var reply nativeFrame
		if json.Unmarshal(frame.Params, &write) != nil || write.Handle != "owned" ||
			json.Unmarshal(write.Bytes, &reply) != nil || string(reply.ID) != string(request.ID) ||
			!validNativeFrame(reply) {
			t.Fatal("invalid native preference reply", string(write.Bytes))
		}
		if index == 0 && string(reply.Error) != `{"code":-32601,"message":"No host runtime preferences"}` ||
			index == 1 && string(reply.Result) != `{"language":null}` {
			t.Fatal("preference reply did not negotiate the official fallback", string(write.Bytes))
		}
		if err := harness.send(sdk.Frame{Kind: sdk.KindHostResult, ID: frame.ID, Parent: callID,
			Result: raw(sdk.ProcessWriteResult{Delivery: "written", Written: len(write.Bytes)}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	var frame sdk.Frame
	if err := harness.read.Decode(&frame); err != nil || frame.Error != nil || string(frame.Result) != `{"continued":true}` {
		t.Fatal("owned command could not continue after preference reads", frame.Error, err)
	}
}

func TestNativeSessionPreferencesRejectForeignAndDuplicateRequests(t *testing.T) {
	wire := &nativeWire{workspace: nativeWorkspace{Path: "/workspace", Key: "owned"},
		request: nativeRunRequest{SessionID: "session"}, seen: make(map[string]bool)}
	for _, scenario := range []struct{ method, params string }{
		{"session/readReplyLanguage", `{"sessionId":"other"}`},
		{"session/readReplyLanguage", `{"sessionId":"session","sessionId":"session"}`},
		{"session/readReplyLanguage", `{"sessionId":"session","language":"en"}`},
		{"session/requestRuntimePreferences", `{"sessionId":"session","scope":"invalid"}`},
		{"session/requestRuntimePreferences", `{"sessionId":"session","scope":"user-execution","directorySessionId":"other"}`},
		{"session/requestRuntimePreferences", `{"sessionId":"session","scope":"user-execution","workspace":{"workspacePath":"/other","workspaceKey":"owned"}}`},
	} {
		if _, err := wire.sessionPreferenceReply(nativeFrame{ID: json.RawMessage(`"pref"`),
			Method: scenario.method, Params: json.RawMessage(scenario.params)}); err == nil {
			t.Fatal("unowned or malformed request was admitted", scenario)
		}
	}
	request := nativeFrame{ID: json.RawMessage(`"pref"`), Method: "session/readReplyLanguage",
		Params: json.RawMessage(`{"sessionId":"session"}`)}
	if _, err := wire.sessionPreferenceReply(request); err != nil {
		t.Fatal(err)
	}
	request.ID = json.RawMessage(`"\u0070ref"`)
	if _, err := wire.sessionPreferenceReply(request); err == nil {
		t.Fatal("alternate encoding bypassed the ID replay guard")
	}
}

func nativeTestProjection(kind string, from, to uint64, payload any) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"topic": "conversation/session", "subscriptionId": "subscription", "fromSeq": from, "toSeq": to,
		"payload": map[string]any{"kind": kind, kind: payload},
	})
	return body
}

func TestNativeProjectionAcceptsOfficialV3CompleteAndFragmentedFrames(t *testing.T) {
	fresh := func() *nativeWire {
		return &nativeWire{request: nativeRunRequest{SessionID: "session"}, subID: "subscription", epoch: "epoch"}
	}
	deliver := func(wire *nativeWire, data map[string]any) error {
		return wire.notification(t.Context(), nativeFrame{
			Method: "v4/conversation/frame", Params: raw(data),
		})
	}
	envelope := func(kind string) map[string]any {
		return map[string]any{"wireVersion": 3, "kind": kind, "deliveryKind": "initial",
			"logicalFrameId": "subscription-lf-1", "logicalFrameOrdinal": 1,
			"topic": "conversation/session", "subscriptionId": "subscription"}
	}
	snapshot := nativeTestProjection("snapshot", 0, 1, map[string]any{
		"sessionId": "session", "logEpoch": "epoch", "seq": 1, "label": "中",
		"control": map[string]any{"canStop": false, "activeWorks": []any{}}, "backgroundWorks": []any{},
	})
	complete := envelope("complete")
	complete["frame"] = snapshot
	wire := fresh()
	if err := deliver(wire, complete); err != nil || !wire.initial || wire.seq != 1 {
		t.Fatal("official complete snapshot did not establish the owned session", err)
	}
	if err := deliver(wire, complete); err == nil {
		t.Fatal("replayed snapshot was accepted")
	}
	split := bytes.Index(snapshot, []byte("中")) + 1
	fragments := [][]byte{snapshot[:split], snapshot[split:]}
	fragmentOf := func(body []byte, index int) map[string]any {
		frame := envelope("fragment")
		frame["fragmentIndex"], frame["fragmentCount"], frame["logicalBytes"] = index, 2, len(body)
		frame["checksum"] = map[string]string{"algorithm": "crc32", "value": fmt.Sprintf("%08x", crc32.ChecksumIEEE(body))}
		part := body[:split]
		if index == 1 {
			part = body[split:]
		}
		frame["dataBase64"] = base64.StdEncoding.EncodeToString(part)
		return frame
	}
	fragment := func(index int) map[string]any { return fragmentOf(snapshot, index) }
	wire = fresh()
	if err := deliver(wire, fragment(0)); err != nil || wire.initial {
		t.Fatal("partial bytes were rejected prematurely or made visible", err)
	}
	if err := deliver(wire, fragment(1)); err != nil || !wire.initial || wire.seq != 1 {
		t.Fatal("official fragmented snapshot did not establish the owned session", err)
	}
	delta := envelope("complete")
	delta["deliveryKind"], delta["logicalFrameId"], delta["logicalFrameOrdinal"] = "online", "subscription-lf-2", 2
	delta["frame"] = nativeTestProjection("deltas", 1, 2, []any{map[string]any{
		"op": "state.updated", "patch": map[string]any{"backgroundWorks": []any{
			map[string]any{"workId": "background", "status": "running"},
		}},
	}})
	if err := deliver(wire, delta); err != nil || wire.seq != 2 || !wire.backgroundRunning {
		t.Fatal("owned online delta did not apply", err)
	}
	wire.sent = true
	rebase := envelope("complete")
	rebase["deliveryKind"], rebase["logicalFrameId"], rebase["logicalFrameOrdinal"] = "online", "subscription-lf-3", 3
	rebaseSnapshot := map[string]any{"sessionId": "session", "logEpoch": "epoch", "seq": 5,
		"control": map[string]any{"canStop": false, "activeWorks": []any{}}, "backgroundWorks": []any{}}
	rebaseSnapshot["logEpoch"] = "foreign"
	rebase["frame"] = nativeTestProjection("snapshot", 0, 5, rebaseSnapshot)
	if err := deliver(wire, rebase); err == nil || wire.seq != 2 {
		t.Fatal("online snapshot from a foreign epoch was applied", err)
	}
	rebaseSnapshot["logEpoch"], rebaseSnapshot["seq"] = "epoch", 1
	rebase["frame"] = nativeTestProjection("snapshot", 0, 1, rebaseSnapshot)
	if err := deliver(wire, rebase); err == nil || wire.seq != 2 {
		t.Fatal("online snapshot regressed the projection", err)
	}
	rebaseSnapshot["seq"] = 5
	rebase["frame"] = nativeTestProjection("snapshot", 0, 5, rebaseSnapshot)
	if err := deliver(wire, rebase); err != nil || wire.seq != 5 || wire.backgroundRunning {
		t.Fatal("owned overflow snapshot did not rebase control", err)
	}
	rebase["logicalFrameId"], rebase["logicalFrameOrdinal"] = "subscription-lf-4", 4
	if err := deliver(wire, rebase); err != nil || wire.seq != 5 {
		t.Fatal("official rehydration snapshot at the same sequence was rejected", err)
	}
	delta["logicalFrameId"], delta["logicalFrameOrdinal"] = "subscription-lf-5", 5
	delta["frame"] = nativeTestProjection("deltas", 5, 6, []any{})
	if err := deliver(wire, delta); err != nil || wire.seq != 6 {
		t.Fatal("contiguous delta after online rebase did not apply", err)
	}
	for _, scenario := range []struct {
		name  string
		field string
		value any
	}{
		{"gap", "fragmentIndex", 0}, {"foreign", "subscriptionId", "other"},
		{"changed-ID", "logicalFrameId", "changed"}, {"changed-ordinal", "logicalFrameOrdinal", 2},
		{"checksum", "checksum", map[string]string{"algorithm": "crc32", "value": "00000000"}},
		{"corrupt", "dataBase64", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), len(fragments[1])))},
		{"base64", "dataBase64", "%%%"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			wire := fresh()
			if err := deliver(wire, fragment(0)); err != nil {
				t.Fatal(err)
			}
			last := fragment(1)
			last[scenario.field] = scenario.value
			if err := deliver(wire, last); err == nil || wire.initial || wire.seq != 0 {
				t.Fatal("invalid assembly became visible", err)
			}
		})
	}
	for _, scenario := range []struct {
		field string
		value any
	}{
		{"deliveryKind", "online"}, {"wireVersion", 4}, {"logicalFrameOrdinal", 2},
		{"frame", json.RawMessage(bytes.Replace(snapshot, []byte(`"subscription"`), []byte(`"foreign"`), 1))},
	} {
		changed := envelope("complete")
		changed["frame"] = snapshot
		changed[scenario.field] = scenario.value
		if err := deliver(fresh(), changed); err == nil {
			t.Fatal("foreign physical or logical fields were accepted", scenario.field)
		}
	}
	ambiguous := bytes.Replace(snapshot, []byte(`"seq":1`), []byte(`"seq":0,"seq":1`), 1)
	if bytes.Equal(ambiguous, snapshot) {
		t.Fatal("fixture does not contain the sequence field")
	}
	wire = fresh()
	if err := deliver(wire, fragmentOf(ambiguous, 0)); err != nil {
		t.Fatal(err)
	}
	if err := deliver(wire, fragmentOf(ambiguous, 1)); err == nil || wire.initial {
		t.Fatal("checksum-valid duplicate keys were accepted", err)
	}
}

func TestNativeProjectionTracksRunningBackgroundWork(t *testing.T) {
	wire := &nativeWire{request: nativeRunRequest{SessionID: "session", CommandID: "command"},
		subID: "subscription", epoch: "epoch"}
	snapshot := map[string]any{"sessionId": "session", "logEpoch": "epoch", "seq": 1,
		"control":         map[string]any{"canStop": false, "activeWorks": []any{}},
		"backgroundWorks": []any{map[string]any{"workId": "other", "status": "running"}}}
	if err := wire.projection(nativeTestProjection("snapshot", 0, 1, snapshot)); err == nil {
		t.Fatal("native run started over an existing background task")
	}
	ended := make([]any, 257)
	for index := range ended {
		ended[index] = map[string]any{"workId": "ended-" + strconv.Itoa(index), "status": "resultPending"}
	}
	snapshot["backgroundWorks"] = ended
	if err := wire.projection(nativeTestProjection("snapshot", 0, 1, snapshot)); err != nil || wire.backgroundRunning {
		t.Fatal("idle owned session was rejected", err)
	}
	wire.sent = true
	patch := func(sequence uint64, works any) error {
		deltas := []any{map[string]any{"op": "state.updated", "patch": map[string]any{"backgroundWorks": works}}}
		return wire.projection(nativeTestProjection("deltas", sequence, sequence+1, deltas))
	}
	if err := patch(1, []any{map[string]any{"workId": "child", "status": "running"}}); err != nil || !wire.backgroundRunning {
		t.Fatal("primary completion could close the process while a child was running", err)
	}
	if err := patch(2, []any{map[string]any{"workId": "child", "status": "unknown"}}); err == nil || !wire.backgroundRunning {
		t.Fatal("unknown state cleared an outstanding background result")
	}
	if err := patch(2, []any{map[string]any{"workId": "child", "status": "resultPending"}}); err != nil || wire.backgroundRunning {
		t.Fatal("retained completed task was misread as running", err)
	}
}

func TestNativeProjectionRequiresOwnedInitialBeforeCurrentGuardedStop(t *testing.T) {
	wire := &nativeWire{request: nativeRunRequest{SessionID: "session", CommandID: "command"},
		subID: "subscription", epoch: "epoch"}
	snapshot := map[string]any{"sessionId": "session", "logEpoch": "epoch", "seq": 1,
		"control": map[string]any{"canStop": false, "activeWorks": []any{}}}
	if err := wire.projection(nativeTestProjection("snapshot", 0, 1, snapshot)); err != nil || !wire.initial {
		t.Fatal("owned initial snapshot was rejected", err)
	}
	wire.sent = true
	control := map[string]any{"canStop": true, "activeWorks": []any{
		map[string]any{"kind": "primaryTurn", "foregroundExecutionId": "execution", "sourceCommandId": "command"},
	}}
	deltas := []any{map[string]any{"op": "state.updated", "patch": map[string]any{"control": control}}}
	if err := wire.projection(nativeTestProjection("deltas", 1, 2, deltas)); err != nil || wire.execution != "execution" {
		t.Fatal("current native command lost its guarded stop identity", err)
	}
	control = map[string]any{"canStop": false, "activeWorks": []any{}}
	deltas = []any{map[string]any{"op": "state.updated", "patch": map[string]any{"control": control}}}
	if err := wire.projection(nativeTestProjection("deltas", 2, 3, deltas)); err != nil || wire.execution != "" {
		t.Fatal("control replacement retained a stale native stop target", err)
	}
	if err := wire.projection(nativeTestProjection("deltas", 1, 2, deltas)); err == nil {
		t.Fatal("stale native projection was accepted")
	}
}

func TestNativeProjectionRejectsForeignEpochSessionSubscriptionAndGap(t *testing.T) {
	for _, change := range []string{"epoch", "session", "subscription", "gap", "missing-control", "existing-execution"} {
		t.Run(change, func(t *testing.T) {
			wire := &nativeWire{request: nativeRunRequest{SessionID: "session", CommandID: "command"},
				subID: "subscription", epoch: "epoch"}
			snapshot := map[string]any{"sessionId": "session", "logEpoch": "epoch", "seq": 1,
				"control": map[string]any{"canStop": false, "activeWorks": []any{}}}
			switch change {
			case "epoch":
				snapshot["logEpoch"] = "foreign"
			case "session":
				snapshot["sessionId"] = "foreign"
			case "subscription":
				wire.subID = "foreign"
			case "missing-control":
				delete(snapshot, "control")
			case "existing-execution":
				snapshot["control"] = map[string]any{"canStop": true, "activeWorks": []any{
					map[string]any{"kind": "primaryTurn", "foregroundExecutionId": "another", "sourceCommandId": "previous"},
				}}
			case "gap":
				wire.initial, wire.seq = true, 10
				if wire.projection(nativeTestProjection("deltas", 11, 12, []any{})) == nil {
					t.Fatal("native sequence gap was accepted")
				}
				return
			}
			if wire.projection(nativeTestProjection("snapshot", 0, 1, snapshot)) == nil {
				t.Fatal("foreign or unowned native snapshot was accepted", change)
			}
		})
	}
}

func TestNativeEnvelopesDoNotTurnNotificationsOrErrorsIntoReplies(t *testing.T) {
	for _, raw := range []string{
		`{"method":"event","result":{}}`,
		`{"id":"rpc","result":{},"error":{}}`,
		`{"id":"rpc","method":"request","error":{}}`,
		`{"id":null,"result":{}}`,
		`{"id":true,"result":{}}`,
		`{"id":[],"result":{}}`,
		`{"id":1.5,"result":{}}`,
		`{"result":{}}`,
	} {
		var frame nativeFrame
		if json.Unmarshal([]byte(raw), &frame) != nil || validNativeFrame(frame) {
			t.Fatal("invalid native envelope was accepted", raw)
		}
	}
	if !validNativeFrame(nativeFrame{Method: "notification"}) ||
		!validNativeFrame(nativeFrame{ID: json.RawMessage(`"rpc"`), Result: json.RawMessage(`{}`)}) ||
		!validNativeFrame(nativeFrame{ID: json.RawMessage(`42`), Method: "interaction/requestProviderRuntimeHeaders"}) {
		t.Fatal("ordinary native reply/notification was lost")
	}
}

func TestNativeAckIsNotAnUnrelatedOrUnknownCommandResult(t *testing.T) {
	for _, raw := range []string{
		`{"commandId":"another","status":"accepted"}`,
		`{"commandId":"command","status":"rejected"}`,
		`"unknown"`,
		`{}`,
	} {
		if nativeAck(json.RawMessage(raw), "command") {
			t.Fatal("unproved native acknowledgment was accepted", raw)
		}
	}
	if !nativeAck(json.RawMessage(`{"commandId":"command","status":"accepted","revisionAtDecision":1}`), "command") {
		t.Fatal("owned native command acknowledgment was lost")
	}
}
