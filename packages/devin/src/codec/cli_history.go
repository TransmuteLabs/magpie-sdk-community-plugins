package devin

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"
)

// ProjectCLIHistory strips only recognized provider-only assistant metadata
// from a Connect-framed Devin GetChatMessage request for the local CLI portal
// while preserving visible text, tool IDs, and same-owner sealed continuation.
func ProjectCLIHistory(body []byte) ([]byte, error) {
	payload, err := unframe(body)
	if err != nil {
		return nil, err
	}
	fields, err := projectedMessage(payload, map[int]int{3: 2 | repeated, 14: textField, 21: textField})
	if err != nil {
		return nil, err
	}
	if len(fields[3]) > 2048 {
		return nil, errors.New("too many CLI history prompts")
	}
	model := fields.text(21)
	if model == "" {
		model = fields.text(14)
	}
	if model != "" && !validMetadataToken(model, 512) {
		return nil, errors.New("invalid CLI history model")
	}
	if len(fields[3]) == 0 {
		if body[0] == 0 {
			return body, nil
		}
		return frameConnect(payload), nil
	}
	conversation := false
	kept := 0
	var rewritten [][]byte
	var keptPrompt []bool
	changed := false
	for i, item := range fields[3] {
		projected, keep, err := projectCLIPrompt(item.b, model, &conversation)
		if err != nil {
			return nil, err
		}
		if keep {
			kept++
		}
		if !keep || projected != nil {
			if !changed {
				changed = true
				rewritten = make([][]byte, len(fields[3]))
				keptPrompt = make([]bool, len(fields[3]))
				for j := 0; j < i; j++ {
					keptPrompt[j] = true
				}
			}
			rewritten[i] = projected
			keptPrompt[i] = keep
		} else if changed {
			keptPrompt[i] = true
		}
	}
	if kept == 0 {
		return nil, errors.New("CLI history has no visible prompts")
	}
	if !changed {
		if body[0] == 0 {
			return body, nil
		}
		return frameConnect(payload), nil
	}
	chunks, err := orderedChunks(payload)
	if err != nil {
		return nil, err
	}
	result := make([]byte, 0, len(payload))
	promptIndex := 0
	for _, chunk := range chunks {
		if chunk.number != 3 {
			result = append(result, chunk.raw...)
			continue
		}
		index := promptIndex
		promptIndex++
		if !keptPrompt[index] {
			continue
		}
		if rewritten[index] == nil {
			result = append(result, chunk.raw...)
		} else {
			result = addBytes(result, 3, rewritten[index])
		}
	}
	if len(result) > maxBody {
		return nil, errors.New("projected CLI request exceeds its byte limit")
	}
	return frameConnect(result), nil
}

func projectCLIPrompt(raw []byte, model string, conversation *bool) ([]byte, bool, error) {
	m, err := readMessage(raw, chatPromptSchema)
	if err != nil {
		return nil, false, err
	}
	if len(m[2]) != 1 {
		return nil, false, errors.New("CLI history prompt requires an explicit role")
	}
	role := m.number(2)
	switch role {
	case 1, 2, 4, 5:
	default:
		return nil, false, errors.New("unsupported CLI history prompt role")
	}
	if role == 5 {
		if *conversation {
			return nil, false, errors.New("native system prompts must precede the conversation")
		}
	} else {
		*conversation = true
	}
	if m.number(4) > math.MaxUint32 || m.number(5) > 1 || m.number(9) > 1 || m.number(13) > 1 {
		return nil, false, errors.New("invalid CLI history prompt flag or token count")
	}
	if len(m[6]) > 256 {
		return nil, false, errors.New("too many CLI history tool calls")
	}
	if m.number(9) != 0 {
		return nil, false, errors.New("native tool-error state is unsupported by the Chat bridge")
	}
	if role != 2 {
		if len(m[6])+len(m[11])+len(m[12])+len(m[18]) > 0 || m.number(13) != 0 ||
			len(m.data(15))+len(m.data(16))+len(m.data(17))+len(m.data(19))+len(m.data(22)) > 0 {
			return nil, false, errors.New("assistant-only history metadata on another role")
		}
	}
	if role != 4 && len(m[7]) > 0 {
		return nil, false, errors.New("tool result id on another role")
	}
	if role == 4 && m.text(7) == "" {
		return nil, false, errors.New("tool result requires call id")
	}
	if role != 1 && role != 4 && len(m[10]) > 0 {
		return nil, false, errors.New("images on assistant or system prompts are unsupported")
	}
	if role != 2 {
		return nil, true, nil
	}
	origin := m.text(22)
	if origin != "" && !validMetadataToken(origin, 512) {
		return nil, false, errors.New("invalid CLI history generation model")
	}
	if value := m.text(15); value != "" && !validMetadataToken(value, 512) {
		return nil, false, errors.New("invalid CLI history output id")
	}
	if value := m.text(16); value != "" && !validMetadataToken(value, 512) {
		return nil, false, errors.New("invalid CLI history thinking id")
	}
	sigType := m.text(18)
	if sigType != "" && !validMetadataToken(sigType, 256) {
		return nil, false, errors.New("invalid CLI history signature format")
	}
	if value := m.text(19); value != "" && !validMetadataToken(value, 256) {
		return nil, false, errors.New("invalid CLI history assistant phase")
	}
	if sigType != "" && sigType != "sealed" && m.text(12) == "" && len(m.data(17)) == 0 && m.number(13) == 0 {
		return nil, false, errors.New("invalid CLI history signature metadata")
	}
	hasProviderMeta := m.number(13) != 0 || len(m.data(15)) != 0 || len(m.data(16)) != 0 ||
		len(m.data(17)) != 0 || len(m.data(19)) != 0
	hasSignature := m.text(12) != "" || sigType != ""
	sameOwner := origin == "" || (model != "" && origin == model)
	if sigType == "sealed" {
		if m.text(11) == "" || strings.TrimSpace(m.text(12)) == "" {
			return nil, false, errors.New("malformed sealed thinking history")
		}
		if sameOwner {
			if hasProviderMeta {
				return nil, false, errors.New("conflicting metadata on same-owner signed continuation")
			}
			return nil, true, nil
		}
	}
	if !hasProviderMeta && !hasSignature {
		return nil, true, nil
	}
	if len(m[8]) > 0 {
		if _, err := cacheOptions(m.data(8)); err != nil {
			return nil, false, err
		}
	}
	if m.text(3) == "" && len(m[6]) == 0 {
		return nil, false, nil
	}
	stripThinking := hasSignature || m.number(13) != 0 || len(m.data(16)) != 0 || len(m.data(17)) != 0
	parts, err := orderedChunks(raw)
	if err != nil {
		return nil, false, err
	}
	rewritten := make([]byte, 0, len(raw))
	for _, part := range parts {
		switch part.number {
		case 12, 13, 15, 16, 17, 18, 19:
		case 11:
			if !stripThinking {
				rewritten = append(rewritten, part.raw...)
			}
		default:
			rewritten = append(rewritten, part.raw...)
		}
	}
	return rewritten, true, nil
}

func validMetadataToken(value string, limit int) bool {
	return len(value) <= limit && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\r\n\x00")
}

func frameConnect(payload []byte) []byte {
	framed := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(framed[1:5], uint32(len(payload)))
	copy(framed[5:], payload)
	return framed
}
