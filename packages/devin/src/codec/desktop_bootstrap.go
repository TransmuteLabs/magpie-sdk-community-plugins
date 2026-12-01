package devin

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"

	"github.com/yetone/magpie/pkg/protocolext"
)

const DesktopChatPath = "/magpie.devin_local.DesktopService/GetChatMessage"
const DesktopRegisterPath = "/exa.seat_management_pb.SeatManagementService/RegisterUser"
const desktopLocalName = "Magpie Local"

type DesktopChatAdapter struct{ Adapter }

type desktopHistory struct {
	model        string
	claims       []NativeClaim
	omitThinking map[int]bool // prompt index; true when no visible content remains
	signed       bool
}

func (DesktopChatAdapter) ID() string   { return "devin.desktop-local" }
func (DesktopChatAdapter) Path() string { return DesktopChatPath }

func (DesktopChatAdapter) Decode(ctx context.Context, header http.Header, body []byte) (protocolext.Request, error) {
	return decodeChat(ctx, header, body, true, nil)
}

func DecodeDesktopChat(ctx context.Context, header http.Header, body []byte) (protocolext.Request, NativeEnvelope, error) {
	var envelope NativeEnvelope
	request, err := decodeChat(ctx, header, body, true, &envelope)
	if err != nil {
		return protocolext.Request{}, NativeEnvelope{}, err
	}
	return request, envelope, nil
}

func desktopNativePayload(payload []byte, omitThinking map[int]bool) ([]byte, error) {
	chunks, err := orderedChunks(payload)
	if err != nil {
		return nil, err
	}
	var result []byte
	index := 0
	for _, chunk := range chunks {
		if chunk.number == 1 || chunk.number == 15 {
			continue
		}
		if chunk.number == 3 {
			empty, omit := omitThinking[index]
			index++
			if omit {
				if empty {
					continue
				}
				parts, err := orderedChunks(chunk.value)
				if err != nil {
					return nil, err
				}
				var visible []byte
				for _, part := range parts {
					switch part.number {
					case 11, 12, 18, 22: // thinking, signature, format and origin
					default:
						visible = append(visible, part.raw...)
					}
				}
				result = addBytes(result, 3, visible)
				continue
			}
		}
		result = append(result, chunk.raw...)
	}
	return result, nil
}

func ReplaceDesktopHistoryAliases(payload []byte, publicModel, nativeModel string, origins map[string]string) ([]byte, error) {
	chunks, err := orderedChunks(payload)
	if err != nil {
		return nil, err
	}
	result := make([]byte, 0, len(payload))
	for _, chunk := range chunks {
		if chunk.number != 3 {
			result = append(result, chunk.raw...)
			continue
		}
		prompt, err := projectedMessage(chunk.value, map[int]int{2: 0, 12: textField, 22: textField})
		if err != nil {
			return nil, err
		}
		if prompt.number(2) != 2 || prompt.text(22) != publicModel {
			result = append(result, chunk.raw...)
			continue
		}
		actual := nativeModel
		if signature := prompt.data(12); len(signature) != 0 {
			previous, found := origins[SignatureDigest(signature)]
			if !found {
				return nil, errors.New("missing verified Desktop history model")
			}
			if previous != "" {
				actual = previous
			}
		}
		parts, err := orderedChunks(chunk.value)
		if err != nil {
			return nil, err
		}
		var rewritten []byte
		for _, part := range parts {
			if part.number == 22 {
				rewritten = addText(rewritten, 22, actual)
			} else {
				rewritten = append(rewritten, part.raw...)
			}
		}
		result = addBytes(result, 3, rewritten)
	}
	if len(result) > maxBody {
		return nil, errors.New("Desktop native history exceeds its byte limit")
	}
	return result, nil
}

func DesktopRequest(body []byte, framed bool) (string, []byte, error) {
	if framed {
		var err error
		body, err = unframe(body)
		if err != nil {
			return "", nil, err
		}
	}
	chunks, err := orderedChunks(body)
	if err != nil {
		return "", nil, err
	}
	var filtered []byte
	if framed {
		filtered = make([]byte, 5, len(body)+5)
	}
	var credential string
	var metadataSeen bool
	for _, chunk := range chunks {
		if chunk.number != 1 {
			filtered = append(filtered, chunk.raw...)
			continue
		}
		tag, _ := binary.Uvarint(chunk.raw)
		if metadataSeen || tag&7 != 2 {
			return "", nil, errors.New("invalid Desktop request metadata")
		}
		metadataSeen = true
		metadata, err := readMessage(chunk.value, nil)
		if err != nil || len(metadata[3]) > 1 || len(metadata[3]) == 1 && metadata[3][0].w != 2 {
			return "", nil, errors.New("invalid Desktop credential metadata")
		}
		credential = metadata.text(3)
	}
	if framed {
		binary.BigEndian.PutUint32(filtered[1:5], uint32(len(filtered)-5))
	}
	return credential, filtered, nil
}

func DesktopLocalUserStatus() []byte {
	return desktopLocalUserStatus(nil)
}

// DesktopLocalUserStatusWithModels wraps the portal's own native model listing
// as the account catalog read by the Desktop model picker.
func DesktopLocalUserStatusWithModels(models []byte) ([]byte, error) {
	list, err := readMessage(models, map[int]int{1: 2 | repeated})
	if err != nil {
		return nil, err
	}
	if len(list[1]) == 0 {
		return DesktopLocalUserStatus(), nil
	}
	group := addText(nil, 1, desktopLocalName)
	for _, row := range list[1] {
		fields, err := projectedMessage(row.b, map[int]int{1: textField, 22: textField})
		if err != nil || fields.text(1) == "" || fields.text(22) == "" {
			return nil, errors.New("invalid Desktop model catalog entry")
		}
		group = addText(group, 2, fields.text(1))
	}
	sort := addBytes(addText(nil, 1, "Default"), 2, group)
	return desktopLocalUserStatus(addBytes(models, 2, sort)), nil
}

func desktopLocalUserStatus(catalog []byte) []byte {
	plan := addText(nil, 2, desktopLocalName)
	plan = addNumber(plan, 11, 1)
	user := addNumber(nil, 2, 1)
	user = addText(user, 3, desktopLocalName)
	user = addBytes(user, 13, addBytes(nil, 1, plan))
	if len(catalog) > 0 {
		user = addBytes(user, 33, catalog)
	}
	user = addText(user, 36, "magpie-local")
	return addBytes(addBytes(nil, 1, user), 2, plan)
}

// DesktopAnalyticsKey reads the batch credential and treats events as opaque.
func DesktopAnalyticsKey(body []byte) (string, error) {
	fields, err := readMessage(body, map[int]int{1: 2 | repeated, 2: textField})
	if err != nil {
		return "", err
	}
	return fields.text(2), nil
}

func DesktopProfileKey(body []byte) (string, error) {
	fields, err := readMessage(body, map[int]int{1: textField})
	if err != nil || fields.text(1) == "" {
		return "", errors.New("invalid Desktop profile request")
	}
	return fields.text(1), nil
}

func DesktopRegistrationCode(body []byte) (string, error) {
	fields, err := readMessage(body, map[int]int{1: textField})
	if err != nil || fields.text(1) == "" {
		return "", errors.New("invalid Desktop registration request")
	}
	return fields.text(1), nil
}

func DesktopRegistered(key, apiURL string) []byte {
	identity := addText(nil, 1, key)
	identity = addText(identity, 2, desktopLocalName)
	return addText(identity, 3, apiURL)
}
