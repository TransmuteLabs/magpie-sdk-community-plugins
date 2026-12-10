package devin

import (
	"encoding/json"
	"strings"
	"testing"
)

// First error terminals Devin sent for requests it never ran. The first is
// the answer to a Codex exec_command tool description; the second is the
// answer to an account that may not use the selected model.
const (
	mcpPermissionMessage  = "Unable to process request due to an MCP configuration issue."
	differentModelRefusal = "There is an issue with this request, please try a different model."
)

func TestRejectsBeforeEffectProvesFirstFramePermissionAndInvalidArgument(t *testing.T) {
	for _, test := range []struct {
		name, code, message string
		rejected            bool
	}{
		{"MCP permission_denied", "permission_denied", mcpPermissionMessage, true},
		{"unseen permission_denied", "permission_denied", "This planned step is not allowed here.", true},
		{"empty permission_denied", "permission_denied", "", true},
		{"entitlement", "permission_denied", "Your organization does not have access to this model", true},
		{"capacity", "permission_denied", "high demand", true},
		{"different model", "invalid_argument", differentModelRefusal, true},
		{"unseen invalid_argument", "invalid_argument", "A request field has a value this backend does not take.", true},
		{"empty invalid_argument", "invalid_argument", "", true},
		{"internal wording", "invalid_argument", "internal error", true},
		{"unavailable", "unavailable", mcpPermissionMessage, false},
		{"internal", "internal", mcpPermissionMessage, false},
		{"failed precondition", "failed_precondition", mcpPermissionMessage, false},
		{"exhausted wording", "resource_exhausted", differentModelRefusal, false},
	} {
		for _, source := range []string{"connect", "http"} {
			t.Run(test.name+"/"+source, func(t *testing.T) {
				failure := map[string]string{"code": test.code, "type": "original_type"}
				if test.message != "" {
					failure["message"] = test.message
				}
				var payload []byte
				if source == "connect" {
					payload, _ = json.Marshal(map[string]map[string]string{"error": failure})
				} else {
					payload, _ = json.Marshal(failure)
				}
				parsed := ParseResponseFailure(payload, source == "connect")
				if parsed == nil || !parsed.Complete || parsed.Code != test.code || parsed.Message != test.message ||
					parsed.Type != "original_type" {
					t.Fatalf("first error terminal was not kept verbatim: %+v", parsed)
				}
				if rejected := parsed.RejectsBeforeEffect(); rejected != test.rejected {
					t.Fatalf("%s %q: RejectsBeforeEffect = %v, want %v", test.code, test.message, rejected, test.rejected)
				}
			})
		}
	}
}

func TestRejectsBeforeEffectStillNeedsACompleteDetailFreeEnvelope(t *testing.T) {
	const refused = `{"error":{"code":"permission_denied","message":"` + mcpPermissionMessage + `"`
	for name, payload := range map[string]string{
		"details":           refused + `,"details":[{"usage":0}]}}`,
		"empty details":     refused + `,"details":{}}}`,
		"trailing output":   refused + `},"output":"billed"}`,
		"duplicate code":    `{"error":{"code":"permission_denied","code":"invalid_argument","message":"` + mcpPermissionMessage + `"}}`,
		"overlong message":  `{"error":{"code":"invalid_argument","message":"` + strings.Repeat("x", 1025) + `"}}`,
		"control character": `{"error":{"code":"invalid_argument","message":"refused\n"` + `}}`,
	} {
		if failure := ParseResponseFailure([]byte(payload), true); failure.RejectsBeforeEffect() {
			t.Fatalf("%s: an untrusted terminal proved rejection", name)
		}
	}
	var absent *ResponseFailure
	if absent.RejectsBeforeEffect() || (&ResponseFailure{Code: "permission_denied"}).RejectsBeforeEffect() {
		t.Fatal("an absent or incomplete terminal proved rejection")
	}
}
