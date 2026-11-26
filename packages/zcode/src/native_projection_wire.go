package zcode

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash/crc32"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/protocol"
)

type nativeProjectionAssembly struct {
	id, delivery, checksum string
	count, size, next      int
	body                   []byte
}

func (wire *nativeWire) projectWireFrame(raw json.RawMessage) error {
	var marker struct {
		Version json.RawMessage `json:"wireVersion"`
	}
	if json.Unmarshal(raw, &marker) != nil {
		return errors.New("native conversation envelope is invalid")
	}
	if len(marker.Version) == 0 {
		if wire.projectionFormat == 3 {
			return errors.New("native conversation envelope changed format")
		}
		wire.projectionFormat = 1
		return wire.projection(raw)
	}
	var frame struct {
		Version      int             `json:"wireVersion"`
		Kind         string          `json:"kind"`
		Delivery     string          `json:"deliveryKind"`
		ID           string          `json:"logicalFrameId"`
		Ordinal      uint64          `json:"logicalFrameOrdinal"`
		Topic        string          `json:"topic"`
		Subscription string          `json:"subscriptionId"`
		Frame        json.RawMessage `json:"frame"`
		Index        *int            `json:"fragmentIndex"`
		Count        *int            `json:"fragmentCount"`
		Bytes        *int            `json:"logicalBytes"`
		Checksum     *struct {
			Algorithm string `json:"algorithm"`
			Value     string `json:"value"`
		} `json:"checksum"`
		Data *string `json:"dataBase64"`
	}
	if len(raw) > 1<<20 || !utf8.Valid(raw) || decode(raw, &frame) != nil ||
		frame.Version != 3 || wire.projectionFormat == 1 || wire.subID == "" ||
		frame.Topic != "conversation/"+wire.request.SessionID || frame.Subscription != wire.subID ||
		!nativeToken(frame.ID, 1024) || frame.Ordinal > (1<<53)-1 || frame.Ordinal != wire.projectedOrdinal+1 ||
		(!wire.initial && frame.Delivery != "initial") || (wire.initial && frame.Delivery != "online") {
		return errors.New("native conversation envelope is foreign or malformed")
	}
	wire.projectionFormat = 3
	partial := &wire.partialProjection
	var logical json.RawMessage
	switch frame.Kind {
	case "complete":
		if partial.body != nil || len(frame.Frame) == 0 || frame.Index != nil || frame.Count != nil ||
			frame.Bytes != nil || frame.Checksum != nil || frame.Data != nil {
			return errors.New("native complete conversation envelope is invalid")
		}
		logical = frame.Frame
	case "fragment":
		if len(frame.Frame) != 0 || frame.Index == nil || frame.Count == nil || frame.Bytes == nil ||
			frame.Checksum == nil || frame.Data == nil || *frame.Index < 0 || *frame.Index >= *frame.Count ||
			*frame.Count > 1024 || *frame.Count > *frame.Bytes || *frame.Bytes > nativeFrameLimit ||
			frame.Checksum.Algorithm != "crc32" || len(frame.Checksum.Value) != 8 ||
			strings.ContainsAny(*frame.Data, "\r\n") {
			return errors.New("native conversation fragment envelope is invalid")
		}
		expected, err := strconv.ParseUint(frame.Checksum.Value, 16, 32)
		if err != nil || strings.ToLower(frame.Checksum.Value) != frame.Checksum.Value {
			return errors.New("native conversation fragment checksum is invalid")
		}
		if partial.body == nil {
			if *frame.Index != 0 {
				return errors.New("native conversation fragment starts with a sequence gap")
			}
			*partial = nativeProjectionAssembly{id: frame.ID, delivery: frame.Delivery,
				count: *frame.Count, size: *frame.Bytes, checksum: frame.Checksum.Value,
				body: make([]byte, 0, *frame.Bytes)}
		}
		if frame.ID != partial.id || frame.Delivery != partial.delivery || *frame.Count != partial.count ||
			*frame.Bytes != partial.size || frame.Checksum.Value != partial.checksum || *frame.Index != partial.next {
			return errors.New("native conversation fragment changed its assembly identity")
		}
		chunk, err := base64.StdEncoding.Strict().DecodeString(*frame.Data)
		if err != nil || len(chunk) == 0 || len(chunk) > partial.size-len(partial.body) {
			return errors.New("native conversation fragment bytes are invalid")
		}
		partial.body = append(partial.body, chunk...)
		partial.next++
		if partial.next < partial.count {
			return nil
		}
		logical = partial.body
		if len(logical) != partial.size || !utf8.Valid(logical) || crc32.ChecksumIEEE(logical) != uint32(expected) {
			return errors.New("native conversation fragment assembly does not match its checksum or size")
		}
		if _, err := protocol.ReadObject(logical); err != nil {
			return errors.New("native conversation fragment assembly is not a valid object")
		}
	default:
		return errors.New("native conversation envelope has an unknown kind")
	}
	if err := wire.projection(logical); err != nil {
		return err
	}
	wire.partialProjection = nativeProjectionAssembly{}
	wire.projectedOrdinal = frame.Ordinal
	return nil
}
