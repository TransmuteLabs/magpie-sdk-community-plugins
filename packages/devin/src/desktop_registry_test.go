package devin

import (
	"bytes"
	"encoding/json"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestDesktopRegistryRestoresExactPreimage(t *testing.T) {
	for _, original := range []string{
		"",
		`{"version":"1.0.0","agents":[/* keep */],"extensions":[]}`,
		`{ // keep the URL and trailing commas
  "version": "1.0.0",
  "agents": [{"id":"one","website":"https://example.test/path//data"},],
  "extensions": [],
}`,
	} {
		entry := desktopRegistryTestEntry(t)
		before := sdk.ActionSettingFile{Path: desktopRegistryPath, BeforeHash: sdk.MissingActionHash, Mode: 0o640}
		if original != "" {
			before.Exists, before.Body = true, []byte(original)
		}
		connect, err := desktopRegistryFiles(before, sdk.ActionSettingFile{}, entry, true, false)
		if err != nil || len(connect) != 1 || connect[0].BeforeHash != before.BeforeHash {
			t.Fatalf("connect plan = %+v, %v", connect, err)
		}
		current := sdk.ActionSettingFile{Path: desktopRegistryPath, Exists: true, Body: connect[0].Body}
		changes, err := desktopRegistryFiles(current, before, entry, false, true)
		if err != nil || len(changes) != 1 || changes[0].Remove != !before.Exists ||
			changes[0].Mode != before.Mode || !bytes.Equal(changes[0].Body, before.Body) {
			t.Fatalf("disconnect plan = %+v, %v", changes, err)
		}
	}
}

func TestDesktopRegistryDisconnectPreservesConcurrentRegistryEdits(t *testing.T) {
	entry := desktopRegistryTestEntry(t)
	before := sdk.ActionSettingFile{Path: desktopRegistryPath}
	for _, form := range []struct{ current, restored string }{
		{`{"version":"1.0.0","agents":[ENTRY,/* keep, bracket ] */{"id":"other"},],"extensions":[]}`,
			`{"version":"1.0.0","agents":[/* keep, bracket ] */{"id":"other"},],"extensions":[]}`},
		{`{"version":"1.0.0","agents":[{"id":"other"},/* keep */ENTRY,],"extensions":[]}`,
			`{"version":"1.0.0","agents":[{"id":"other"}/* keep */,],"extensions":[]}`},
		{`{"version":"1.0.0","agents":[ENTRY/* keep, bracket ] */,],"extensions":[]}`,
			`{"version":"1.0.0","agents":[/* keep, bracket ] */],"extensions":[]}`},
	} {
		current := sdk.ActionSettingFile{Path: desktopRegistryPath, Exists: true,
			Body: bytes.ReplaceAll([]byte(form.current), []byte("ENTRY"), entry)}
		changes, err := desktopRegistryFiles(current, before, entry, false, true)
		if err != nil || len(changes) != 1 || changes[0].Remove || string(changes[0].Body) != form.restored {
			t.Fatalf("disconnect plan = %+v, %v, want %s", changes, err, form.restored)
		}
	}
}

func TestDesktopRegistrySwitchesAndRestoresAnExistingLocalRoute(t *testing.T) {
	entry := desktopRegistryTestEntry(t)
	const old = `{"id":"devin-cli", /* preserve this too */"distribution":{"binary":{"darwin-aarch64":{"archive":"","cmd":"/opt/bin/devin","args":["acp"]}}}}`
	const original = `{"version":"1.0.0","agents":[` + old + `,{"id":"other"}]}`
	before := sdk.ActionSettingFile{Path: desktopRegistryPath, Exists: true, Body: []byte(original), Mode: 0o640}
	connect, err := desktopRegistryFiles(before, sdk.ActionSettingFile{}, entry, true, false)
	if err != nil || len(connect) != 1 || !bytes.Equal(connect[0].Body, bytes.Replace(before.Body, []byte(old), entry, 1)) {
		t.Fatalf("existing route did not switch in place: %+v, %v", connect, err)
	}
	for _, peer := range []string{"other", "edited"} {
		current := sdk.ActionSettingFile{Path: desktopRegistryPath, Exists: true,
			Body: bytes.Replace(connect[0].Body, []byte(`"other"`), []byte(`"`+peer+`"`), 1)}
		disconnect, err := desktopRegistryFiles(current, before, entry, false, true)
		want := bytes.Replace(before.Body, []byte(`"other"`), []byte(`"`+peer+`"`), 1)
		if err != nil || len(disconnect) != 1 || !bytes.Equal(disconnect[0].Body, want) {
			t.Fatalf("disconnect did not restore the original route and retain sibling edits: %+v, %v", disconnect, err)
		}
	}
}

func TestDesktopRegistryRejectsUnownedOrMalformedEntries(t *testing.T) {
	entry := desktopRegistryTestEntry(t)
	for _, raw := range []string{
		`{"version":"1.0.0","agents":[{"id":"devin-cli"}]}`,
		`{"version":"1.0.0","agents":[{"id":"first","id":"second"}]}`,
		`{"version":"1.0.0","agents":[],"agents":[]}`,
		`{"version":"1.0.0","agents":[,]}`,
		`{"agents":[],/* incomplete`,
		`{"agents":[]}`,
	} {
		current := sdk.ActionSettingFile{Path: desktopRegistryPath, Exists: true, Body: []byte(raw)}
		if _, err := desktopRegistryFiles(current, sdk.ActionSettingFile{}, entry, true, false); err == nil {
			t.Fatalf("accepted an unowned or invalid registry: %s", raw)
		}
	}
}

func TestDesktopRegistryCanDisconnectAfterTheRouteIsReplaced(t *testing.T) {
	entry := desktopRegistryTestEntry(t)
	before := sdk.ActionSettingFile{Path: desktopRegistryPath}
	for _, body := range []string{"", `{"agents":[`,
		`{"version":"1.0.0","agents":[{"id":"devin-cli","distribution":{"binary":{}}}]}`} {
		current := sdk.ActionSettingFile{Path: desktopRegistryPath, Exists: body != "", Body: []byte(body)}
		if _, err := desktopRegistryFiles(current, before, entry, true, true); err == nil {
			t.Fatalf("drifted registry was accepted for launch: %q", body)
		}
		files, err := desktopRegistryFiles(current, before, entry, false, true)
		if err != nil || len(files) != 0 {
			t.Fatalf("drifted registry blocked release or requested a write: %v, %v", files, err)
		}
	}
}

func desktopRegistryTestEntry(t *testing.T) json.RawMessage {
	t.Helper()
	entry, err := devinLocalRegistryEntry("/Applications/Magpie Test.app/Contents/MacOS/magpie")
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func desktopRegistryTestSettings(t *testing.T, file sdk.ActionSettingFile) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(sdk.ActionSettings{Files: []sdk.ActionSettingFile{file}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}
