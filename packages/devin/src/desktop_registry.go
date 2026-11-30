package devin

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	desktopRegistryPath = ".windsurf/acp/registry.json"
	desktopRegistryID   = "devin-cli"
)

const emptyDesktopRegistry = "{\"version\":\"1.0.0\",\"agents\":[],\"extensions\":[]}\n"

type desktopRegistryArray struct {
	open, entryStart, entryEnd, comma int
	entry                             json.RawMessage
	count                             int
}

// Keep byte offsets while stripping JSONC comments and trailing commas.
func desktopRegistryJSON(body []byte) ([]byte, map[int]bool, error) {
	view := bytes.Clone(body)
	trailing := map[int]bool{}
	for index := 0; index < len(view); index++ {
		switch view[index] {
		case '"':
			index = desktopRegistryStringEnd(view, index)
		case '/':
			if index+1 == len(view) {
				continue
			}
			end := index
			switch view[index+1] {
			case '/':
				for end < len(view) && view[end] != '\n' && view[end] != '\r' {
					end++
				}
			case '*':
				length := bytes.Index(view[index+2:], []byte("*/"))
				if length < 0 {
					return nil, nil, errors.New("unterminated comment in the Devin Desktop local registry")
				}
				end = index + 4 + length
			default:
				continue
			}
			for ; index < end; index++ {
				view[index] = ' '
			}
			index--
		}
	}
	for index := 0; index < len(view); index++ {
		switch view[index] {
		case '"':
			index = desktopRegistryStringEnd(view, index)
		case ',':
			next := bytes.TrimLeft(view[index+1:], " \r\n\t")
			previous := bytes.TrimRight(view[:index], " \r\n\t")
			if len(next) != 0 && (next[0] == ']' || next[0] == '}') &&
				len(previous) != 0 && !bytes.ContainsRune([]byte("[{,:"), rune(previous[len(previous)-1])) {
				trailing[index] = true
				view[index] = ' '
			}
		}
	}
	return view, trailing, nil
}

func desktopRegistryStringEnd(body []byte, index int) int {
	for index++; index < len(body) && body[index] != '"'; index++ {
		if body[index] == '\\' {
			index++
		}
	}
	return index
}

func parseDesktopRegistry(body []byte) (desktopRegistryArray, error) {
	normalized, trailing, err := desktopRegistryJSON(body)
	if err != nil {
		return desktopRegistryArray{}, err
	}
	var fields map[string]json.RawMessage
	if err := outbound.DecodeParameters(normalized, &fields); err != nil || fields == nil {
		return desktopRegistryArray{}, errors.New("the Devin Desktop local registry is not an unambiguous JSONC object")
	}
	var version string
	if err := json.Unmarshal(fields["version"], &version); err != nil || version != "1.0.0" {
		return desktopRegistryArray{}, errors.New("the Devin Desktop local registry requires version 1.0.0")
	}
	decoder := json.NewDecoder(bytes.NewReader(normalized))
	if _, err := decoder.Token(); err != nil {
		return desktopRegistryArray{}, err
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return desktopRegistryArray{}, err
		}
		if key == "agents" {
			return desktopRegistryAgents(decoder, normalized, trailing)
		}
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			return desktopRegistryArray{}, err
		}
	}
	return desktopRegistryArray{}, errors.New("the Devin Desktop local registry needs an agents array")
}

func desktopRegistryAgents(decoder *json.Decoder, normalized []byte, trailing map[int]bool) (desktopRegistryArray, error) {
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return desktopRegistryArray{}, errors.New("the Devin Desktop local registry needs an agents array")
	}
	result := desktopRegistryArray{open: int(decoder.InputOffset()), comma: -1}
	last := result.open
	for decoder.More() {
		var agent json.RawMessage
		if err := decoder.Decode(&agent); err != nil {
			return desktopRegistryArray{}, err
		}
		var fields map[string]json.RawMessage
		var id string
		if json.Unmarshal(agent, &fields) != nil || json.Unmarshal(fields["id"], &id) != nil || id == "" {
			return desktopRegistryArray{}, errors.New("an entry in the Devin Desktop local registry has no agent ID")
		}
		end := int(decoder.InputOffset())
		start := end - len(agent)
		comma := bytes.IndexByte(normalized[last:start], ',')
		if id == desktopRegistryID {
			if result.entry != nil {
				return desktopRegistryArray{}, errors.New("the Devin Desktop local registry contains duplicate Devin Local entries")
			}
			result.entry, result.entryStart, result.entryEnd = agent, start, end
			if comma >= 0 {
				result.comma = last + comma
			}
		} else if result.entry != nil && result.comma < 0 && comma >= 0 {
			result.comma = last + comma
		}
		last = end
		result.count++
	}
	if result.entry != nil && result.count == 1 {
		for end := last; end < len(normalized) && normalized[end] != ']'; end++ {
			if trailing[end] {
				result.comma = end
				break
			}
		}
	}
	return result, nil
}

func devinLocalRegistryEntry(program string) (json.RawMessage, error) {
	if !filepath.IsAbs(program) {
		return nil, errors.New("the Magpie executable path is unavailable")
	}
	launch := map[string]any{"archive": "", "cmd": program, "args": []string{DesktopAgentID, "run"}}
	return json.Marshal(map[string]any{
		"id": desktopRegistryID, "name": "Devin Local", "version": "1.0.0",
		"description": "Devin Local through Magpie",
		"authors":     []string{"Cognition AI"}, "license": "proprietary",
		"distribution": map[string]any{
			"binary": map[string]any{"darwin-aarch64": launch, "darwin-x86_64": launch},
		},
	})
}

func desktopRegistryFiles(current, prior sdk.ActionSettingFile, entry json.RawMessage, connect, owned bool) ([]sdk.FileChange, error) {
	files := []sdk.FileChange{}
	body := current.Body
	if !current.Exists {
		if owned && connect {
			return nil, errors.New("the registered Devin Local entry disappeared")
		}
		if !connect {
			return files, nil
		}
		body = []byte(emptyDesktopRegistry)
	}
	registry, err := parseDesktopRegistry(body)
	if err != nil {
		if owned && !connect {
			// The host can end the binding and revoke the launch key while
			// leaving an edited registry to its owner.
			return files, nil
		}
		return nil, err
	}
	var actual, expected bytes.Buffer
	if owned && (json.Compact(&actual, registry.entry) != nil ||
		json.Compact(&expected, entry) != nil || !bytes.Equal(actual.Bytes(), expected.Bytes())) {
		if connect {
			return nil, errors.New("the registered Devin Local entry changed")
		}
		if !sameDesktopRegistryDistribution(registry.entry, entry) {
			return files, nil
		}
	}
	change := sdk.FileChange{Path: current.Path, BeforeHash: current.BeforeHash, Mode: current.Mode}
	switch {
	case connect && owned:
		return files, nil
	case connect:
		if registry.entry != nil {
			if sameDesktopRegistryDistribution(registry.entry, entry) {
				return nil, errors.New("the local Devin Local entry already points to Magpie without an owned binding")
			}
			var existing struct {
				Distribution map[string]json.RawMessage
			}
			if json.Unmarshal(registry.entry, &existing) != nil || len(existing.Distribution) == 0 {
				return nil, errors.New("the existing Devin Local entry has no valid distribution")
			}
			change.Body = replaceDesktopRegistryEntry(body, registry, entry)
			break
		}
		insertion := []byte(entry)
		if registry.count != 0 {
			insertion = append(bytes.Clone(entry), ',')
		}
		change.Body = bytes.Join([][]byte{body[:registry.open], insertion, body[registry.open:]}, nil)
	case owned:
		if prior.Path != current.Path {
			return nil, errors.New("the original Devin Desktop registry snapshot is unavailable")
		}
		expected, err := desktopRegistryFiles(prior, sdk.ActionSettingFile{}, entry, true, false)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(body, expected[0].Body) {
			change.Body, change.Mode, change.Remove = prior.Body, prior.Mode, !prior.Exists
		} else {
			if prior.Exists {
				original, err := parseDesktopRegistry(prior.Body)
				if err != nil {
					return nil, err
				}
				if original.entry != nil {
					change.Body = replaceDesktopRegistryEntry(body, registry, prior.Body[original.entryStart:original.entryEnd])
					break
				}
			}
			change.Body = removeDesktopRegistryEntry(body, registry)
		}
	default:
		return files, nil
	}
	return append(files, change), nil
}

func replaceDesktopRegistryEntry(body []byte, registry desktopRegistryArray, entry []byte) []byte {
	return bytes.Join([][]byte{body[:registry.entryStart], entry, body[registry.entryEnd:]}, nil)
}

func sameDesktopRegistryDistribution(current, expected json.RawMessage) bool {
	var left, right map[string]json.RawMessage
	if json.Unmarshal(current, &left) != nil || json.Unmarshal(expected, &right) != nil {
		return false
	}
	var want, got bytes.Buffer
	return json.Compact(&want, right["distribution"]) == nil &&
		json.Compact(&got, left["distribution"]) == nil && bytes.Equal(want.Bytes(), got.Bytes())
}

func removeDesktopRegistryEntry(body []byte, registry desktopRegistryArray) []byte {
	start, end, comma := registry.entryStart, registry.entryEnd, registry.comma
	switch {
	case comma < 0:
		return bytes.Join([][]byte{body[:start], body[end:]}, nil)
	case comma >= end:
		return bytes.Join([][]byte{body[:start], body[end:comma], body[comma+1:]}, nil)
	default:
		return bytes.Join([][]byte{body[:comma], body[comma+1 : start], body[end:]}, nil)
	}
}

func desktopRegistrySnapshot(raw json.RawMessage) (sdk.ActionSettingFile, error) {
	var settings sdk.ActionSettings
	if err := decodeParams(raw, &settings); err != nil {
		return sdk.ActionSettingFile{}, err
	}
	return desktopRegistrySetting(settings.Files)
}

func desktopRegistrySetting(files []sdk.ActionSettingFile) (sdk.ActionSettingFile, error) {
	if len(files) != 1 || files[0].Path != desktopRegistryPath {
		return sdk.ActionSettingFile{}, agentFailure("Devin Desktop requires its checked local registry snapshot")
	}
	return files[0], nil
}
