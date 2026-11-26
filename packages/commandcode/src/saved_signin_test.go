package commandcode

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestSavedSignInPreservesBothKeysAndVerifiesIdentity(t *testing.T) {
	var lookups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		key := request.Header.Get("x-api-key")
		if request.Method != http.MethodGet || request.URL.Path != "/alpha/whoami" ||
			request.Header.Get("Authorization") != "Bearer "+key || key != "first-key" && key != "second-key" {
			t.Error("saved sign-in used an unexpected vendor operation")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		lookups.Add(1)
		io.WriteString(writer, `{"user":{"id":"same-user","userName":"Verified user"}}`)
	}))
	defer server.Close()
	worker := fixture(t, Config{APIURL: server.URL})
	state := map[string]sdk.StateValue{}
	worker.hostState = func(frame sdk.Frame) any {
		switch frame.Method {
		case sdk.MethodStateCAS:
			var request sdk.StateCASRequest
			if json.Unmarshal(frame.Params, &request) != nil || !strings.HasPrefix(request.Key, "saved.") {
				t.Fatal("unexpected state write")
			}
			current := state[request.Key]
			if !current.Found && request.Version == "0" {
				state[request.Key] = sdk.StateValue{Found: true, Version: "1", Value: request.Value}
				return sdk.StateCASResult{Swapped: true, Version: "1"}
			}
			if current.Version == "1" && request.Version == "1" && string(request.Value) == "{}" {
				state[request.Key] = sdk.StateValue{Found: true, Version: "2", Value: request.Value}
				return sdk.StateCASResult{Swapped: true, Version: "2"}
			}
			return sdk.StateCASResult{}
		case sdk.MethodStateGet:
			var request sdk.StateGetRequest
			if json.Unmarshal(frame.Params, &request) != nil {
				t.Fatal("unexpected state read")
			}
			return state[request.Key]
		default:
			t.Fatalf("unexpected state operation %s", frame.Method)
			return nil
		}
	}
	prepare := func(record string) (sdk.AuthStartResult, error) {
		t.Helper()
		input, _ := json.Marshal(map[string]string{"record": record})
		before := lookups.Load()
		raw, _, err := worker.call(sdk.MethodAuthStart, sdk.AuthStartRequest{Method: sdk.SavedSignInMethod, Input: input}, nil)
		var start sdk.AuthStartResult
		if err == nil && (json.Unmarshal(raw, &start) != nil || start.URL != "" || start.PollAfterMs != 0 ||
			len(start.Continuation) == 0 || strings.Contains(string(raw), "-key")) {
			t.Fatal("saved import returned credentials or an interactive step")
		}
		if lookups.Load() != before {
			t.Fatal("preparing the continuation contacted the vendor")
		}
		return start, err
	}
	finish := func(start sdk.AuthStartResult) (sdk.AuthResult, error) {
		t.Helper()
		raw, _, err := worker.call(sdk.MethodAuthFinish, sdk.AuthFinishRequest{Continuation: start.Continuation}, nil)
		var result sdk.AuthResult
		if err == nil && json.Unmarshal(raw, &result) != nil {
			t.Fatal("invalid saved sign-in result")
		}
		return result, err
	}
	ids := map[string]bool{}
	for _, test := range []struct{ name, key, record string }{
		{"stored-user", "first-key", `{"type":"api","key":"first-key","metadata":{"userId":"same-user","email":"old"}}`},
		{"without-stored-user", "second-key", `{"type":"api","key":"second-key","metadata":{"email":"old"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			start, err := prepare(test.record)
			if err != nil {
				t.Fatal(err)
			}
			result, err := finish(start)
			var stored credentials
			if err != nil || json.Unmarshal(result.Credentials, &stored) != nil || stored.Key != test.key ||
				stored.UserID != "same-user" || result.Name != "Verified user" || result.ID == "" || ids[result.ID] {
				t.Fatal("import changed or conflated the saved Command Code accounts")
			}
			ids[result.ID] = true
			if _, err := finish(start); err == nil {
				t.Fatal("saved sign-in continuation could be used twice")
			}
		})
	}
	start, err := prepare(`{"type":"api","key":"first-key","metadata":{"userId":"different-user"}}`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = finish(start)
	var refusal *sdk.Error
	if !errors.As(err, &refusal) || refusal.Code != "reauthorization_required" {
		t.Fatal("import accepted a key belonging to a different saved user")
	}
	if _, err := prepare(`{"type":"oauth","access":"first-key"}`); err == nil || lookups.Load() != 3 {
		t.Fatal("malformed saved sign-in contacted the vendor")
	}
}
