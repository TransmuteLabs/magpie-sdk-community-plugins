package commandcode

import (
	"encoding/json"
	"strings"
)

func trimBillingLine(text string) (string, bool) {
	if !strings.HasPrefix(text, "x-anthropic-billing-header:") {
		return text, false
	}
	_, rest, _ := strings.Cut(text, "\n")
	return rest, true
}

// An empty replacement removes a block containing only the billing line.
// RawMessage keeps unrelated fields and numeric literals opaque.
func billingText(raw json.RawMessage) (json.RawMessage, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if rest, changed := trimBillingLine(text); changed {
			if rest == "" {
				return nil, true
			}
			result, _ := json.Marshal(rest)
			return result, true
		}
	}
	return raw, false
}

func billingContent(raw json.RawMessage, textType string) (json.RawMessage, bool) {
	if text, changed := billingText(raw); changed {
		return text, true
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return raw, false
	}
	kept := parts[:0]
	changed := false
	for _, part := range parts {
		var fields map[string]json.RawMessage
		var kind string
		if json.Unmarshal(part, &fields) == nil && json.Unmarshal(fields["type"], &kind) == nil && kind == textType {
			if text, stripped := billingText(fields["text"]); stripped {
				changed = true
				if text == nil {
					continue
				}
				fields["text"] = text
				part, _ = json.Marshal(fields)
			}
		}
		kept = append(kept, part)
	}
	if !changed {
		return raw, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	result, _ := json.Marshal(kept)
	return result, true
}

func billingMessages(raw json.RawMessage, textType string) (json.RawMessage, bool) {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return raw, false
	}
	kept := entries[:0]
	changed := false
	for _, entry := range entries {
		var message map[string]json.RawMessage
		var role string
		if json.Unmarshal(entry, &message) == nil && json.Unmarshal(message["role"], &role) == nil &&
			(role == "system" || role == "developer") {
			if content, stripped := billingContent(message["content"], textType); stripped {
				changed = true
				if content == nil {
					continue
				}
				message["content"] = content
				entry, _ = json.Marshal(message)
			}
		}
		kept = append(kept, entry)
	}
	if !changed {
		return raw, false
	}
	result, _ := json.Marshal(kept)
	return result, true
}

func stripProviderBilling(body []byte, fields map[string]json.RawMessage, protocol string) []byte {
	changed := false
	replace := func(key string, clean func(json.RawMessage) (json.RawMessage, bool)) {
		if raw, stripped := clean(fields[key]); stripped {
			changed = true
			if raw == nil {
				delete(fields, key)
			} else {
				fields[key] = raw
			}
		}
	}
	switch protocol {
	case "anthropic":
		replace("system", func(raw json.RawMessage) (json.RawMessage, bool) { return billingContent(raw, "text") })
	case "responses":
		replace("instructions", billingText)
		replace("input", func(raw json.RawMessage) (json.RawMessage, bool) { return billingMessages(raw, "input_text") })
	case "chat":
		replace("messages", func(raw json.RawMessage) (json.RawMessage, bool) { return billingMessages(raw, "text") })
	}
	if !changed {
		return body
	}
	result, _ := json.Marshal(fields)
	return result
}
