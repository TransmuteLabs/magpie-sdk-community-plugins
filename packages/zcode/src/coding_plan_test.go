package zcode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestLegacyCodingPlanHold(t *testing.T) {
	var dispatches atomic.Int32
	var quota atomic.Int32
	var clock atomic.Int64
	clock.Store(fixtureNow.UnixNano())
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/zai":
			dispatches.Add(1)
			writer.WriteHeader(429)
			io.WriteString(writer, `{"error":{"type":"1113","message":"no coding plan"}}`)
		case "/quota/zai":
			switch quota.Load() {
			case 1:
				writer.WriteHeader(429)
				io.WriteString(writer, `{"code":1113,"msg":"no coding plan"}`)
			case 2:
				io.WriteString(writer, `{"code":0,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":100}]}}`)
			default:
				io.WriteString(writer, `{"code":0,"data":{"limits":[]}}`)
			}
		default:
			t.Errorf("unexpected fixture request: %s", request.URL.Path)
			writer.WriteHeader(500)
		}
	}))
	t.Cleanup(server.Close)
	options := endpointOptions(server)
	options.Now = func() time.Time { return time.Unix(0, clock.Load()) }
	h := newHarness(t, options)
	account := Credentials{Kind: "legacy-key", Site: "zai", Key: "fixture-key"}
	other := Credentials{Kind: "legacy-key", Site: "zai", Key: "fixture-other"}
	request := execute(`{"model":"GLM-5.3","messages":[]}`)
	executeRefusal := func(account Credentials, selection sdk.Scope, wantCode string, wantDispatches int32) sdk.RequestFailureFacts {
		t.Helper()
		frame, body := h.call(sdk.MethodProviderExecute, selection, request, raw(account))
		var result sdk.ExecuteResult
		if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil ||
			result.Outcome != "not-started" || result.Refusal == nil || result.Refusal.Facts.Code != wantCode ||
			len(body) != 0 || h.accepted.Load() || dispatches.Load() != wantDispatches {
			t.Fatalf("unexpected refusal or dispatch count: error=%+v result=%+v dispatches=%d", frame.Error, result, dispatches.Load())
		}
		return result.Refusal.Facts
	}
	selection := scope(account)
	if facts := executeRefusal(account, selection, "1113", 1); !strings.Contains(facts.Message, "ZCode app or browser sign-in") {
		t.Fatalf("missing sign-in guidance: %+v", facts)
	}
	if facts := executeRefusal(account, selection, "zcode-coding-plan-held", 1); facts.RetryAfterMS == nil ||
		*facts.RetryAfterMS != codingPlanHoldDuration.Milliseconds() || facts.Phase != "admission" {
		t.Fatalf("unexpected hold receipt: %+v", facts)
	}
	rotated := selection
	rotated.Generation++
	executeRefusal(account, rotated, "1113", 2)
	executeRefusal(other, scope(other), "1113", 3)

	usage := func() sdk.Frame {
		frame, _ := h.call(sdk.MethodProviderUsage, selection, sdk.UsageRequest{}, raw(account))
		return frame
	}
	if frame := usage(); frame.Error == nil || frame.Error.Code != "unsupported" {
		t.Fatalf("empty quota read must be unsupported: %+v", frame.Error)
	}
	executeRefusal(account, selection, "zcode-coding-plan-held", 3)
	quota.Store(1)
	if frame := usage(); frame.Error == nil || !strings.Contains(frame.Error.Message, "ZCode app or browser sign-in") {
		t.Fatalf("missing quota sign-in guidance: %+v", frame.Error)
	}
	executeRefusal(account, selection, "zcode-coding-plan-held", 3)
	quota.Store(2)
	if frame := usage(); frame.Error != nil {
		t.Fatalf("confirmed coding plan read failed: %+v", frame.Error)
	}
	executeRefusal(account, selection, "1113", 4)
	clock.Add(int64(codingPlanHoldDuration))
	executeRefusal(account, selection, "1113", 5)
}
