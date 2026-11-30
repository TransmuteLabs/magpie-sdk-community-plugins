package devin

import (
	"bytes"
	"errors"
)

// RouteCLICompaction resolves Devin's internal summarizer on the route
// selected for this CLI process. Other model UIDs pass through unchanged.
func RouteCLICompaction(body []byte, model string) ([]byte, error) {
	const helper = "compactor"
	if model == "" || model == helper ||
		len(body) > 0 && body[0] == 0 && !bytes.Contains(body, []byte(helper)) {
		return body, nil
	}
	payload, err := unframe(body)
	if err != nil {
		return nil, err
	}
	fields, err := projectedMessage(payload, map[int]int{14: textField, 21: textField})
	if err != nil {
		return nil, err
	}
	selector := 21
	if fields.text(selector) == "" {
		selector = 14
	}
	if fields.text(selector) != helper {
		return body, nil
	}
	chunks, err := orderedChunks(payload)
	if err != nil {
		return nil, err
	}
	rewritten := make([]byte, 0, len(payload))
	for _, chunk := range chunks {
		if chunk.number == selector {
			rewritten = addText(rewritten, selector, model)
		} else {
			rewritten = append(rewritten, chunk.raw...)
		}
	}
	if len(rewritten) > maxBody {
		return nil, errors.New("CLI compaction request exceeds its byte limit")
	}
	return frameConnect(rewritten), nil
}
