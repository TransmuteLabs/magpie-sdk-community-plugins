package devin

import "errors"

// OrderCLIModelCatalog moves the selected model ahead of the other entries
// without changing the other entries or their order.
func OrderCLIModelCatalog(body []byte, selected string) ([]byte, error) {
	chunks, err := orderedChunks(body)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool)
	first, preferred := -1, -1
	for index, chunk := range chunks {
		if chunk.number != 1 {
			continue
		}
		if chunk.raw[0]&7 != 2 {
			return nil, errors.New("invalid CLI model catalog entry")
		}
		fields, err := projectedMessage(chunk.value, map[int]int{22: textField})
		if err != nil {
			return nil, err
		}
		uid := fields.text(22)
		if uid == "" || listed[uid] {
			return nil, errors.New("invalid or duplicate CLI catalog model UID")
		}
		listed[uid] = true
		if first == -1 {
			first = index
		}
		if uid == selected {
			preferred = index
		}
	}
	if preferred < 0 || preferred == first {
		return body, nil
	}
	ordered := make([]byte, 0, len(body))
	for index, chunk := range chunks {
		if index == first {
			ordered = append(ordered, chunks[preferred].raw...)
		}
		if index != preferred {
			ordered = append(ordered, chunk.raw...)
		}
	}
	return ordered, nil
}
