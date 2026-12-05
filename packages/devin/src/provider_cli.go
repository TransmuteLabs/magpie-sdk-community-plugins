package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	cliCredentialsFile    = "devin/credentials.toml"
	cliCredentialsArchive = "devin/.magpie-cli-credentials.toml"
	cliCredentialsMax     = 64 << 10
)

type cliImportIdentity struct {
	TeamID string `json:"teamId,omitempty"`
	OrgID  string `json:"orgId,omitempty"`
}

func cliImportFrom(metadata map[string]json.RawMessage) (*cliImportIdentity, error) {
	marker, present := metadata["cli"]
	if !present {
		return nil, nil
	}
	var text string
	if string(marker) != "true" && (json.Unmarshal(marker, &text) != nil || text != "true") {
		return nil, &sdk.Error{Code: "invalid_params", Message: "Saved Devin CLI sign-in has an invalid link marker"}
	}
	var identity cliImportIdentity
	for _, field := range []struct {
		name  string
		value *string
	}{{"teamId", &identity.TeamID}, {"orgId", &identity.OrgID}} {
		if raw, exists := metadata[field.name]; exists &&
			(json.Unmarshal(raw, field.value) != nil || *field.value == "") {
			return nil, &sdk.Error{Code: "invalid_params", Message: "Saved Devin CLI sign-in has invalid tenant metadata"}
		}
	}
	return &identity, nil
}

func cliIdentityNotVerified() *sdk.Error {
	return &sdk.Error{Code: "permission_denied", Message: "Could not verify the same Devin CLI user, team and organization", Outcome: "not-started"}
}

func cliSubject(server string, status outbound.Status) string {
	if status.TeamID == "" || status.OrgID == "" {
		return ""
	}
	return accountSubject(server, status)
}

func (identity cliImportIdentity) verify(ctx context.Context, client *outbound.Client, server string, saved outbound.Credentials) (outbound.Credentials, outbound.Status, error) {
	current, err := readCLICredentials(server)
	if err != nil {
		return outbound.Credentials{}, outbound.Status{}, err
	}
	previous, err := client.Status(ctx, saved, nil)
	subject := cliSubject(server, previous)
	if err != nil || subject == "" ||
		identity.TeamID != "" && identity.TeamID != previous.TeamID || identity.OrgID != "" && identity.OrgID != previous.OrgID {
		return outbound.Credentials{}, outbound.Status{}, cliIdentityNotVerified()
	}
	if current.Key == saved.Key {
		return current, previous, nil
	}
	status, err := client.Status(ctx, current, nil)
	if err != nil || cliSubject(server, status) != subject {
		return outbound.Credentials{}, outbound.Status{}, cliIdentityNotVerified()
	}
	return current, status, nil
}

func cliCredentialsUnavailable() *sdk.Error {
	return &sdk.Error{Code: "not_found", Message: "Devin CLI credentials.toml is unavailable or unsupported", Outcome: "not-started"}
}

func readCLICredentials(server string) (outbound.Credentials, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if appdata := os.Getenv("APPDATA"); runtime.GOOS == "windows" && appdata != "" {
		base = appdata
	}
	implicitDefault := base == ""
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return outbound.Credentials{}, cliCredentialsUnavailable()
		}
		base = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(base) {
		return outbound.Credentials{}, cliCredentialsUnavailable()
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return outbound.Credentials{}, cliCredentialsUnavailable()
	}
	defer root.Close()
	stock, mode, err := readCLIFile(root, cliCredentialsFile, false)
	if err != nil {
		return outbound.Credentials{}, err
	}
	fields, ok := parseCLICredentials(string(stock))
	if !ok {
		return outbound.Credentials{}, cliCredentialsUnavailable()
	}
	if override := os.Getenv("WINDSURF_API_SERVER_URL"); override != "" && strings.TrimRight(override, "/") != server {
		return outbound.Credentials{}, cliCredentialsWrongServer()
	}
	if runtime.GOOS == "windows" || server != outbound.DefaultServer ||
		mode != cliProfileCredentialMode || !markedCLIProfile(fields) ||
		!implicitDefault && !isDefaultCLIDataRoot(root) {
		return cliVendorCredentials(fields, server)
	}
	archive, _, err := readCLIFile(root, cliCredentialsArchive, true)
	if err != nil {
		return outbound.Credentials{}, err
	}
	// An official sign-in or a disconnect may replace stock while the
	// archive is being read. Its authorization must still be active.
	again, mode, err := readCLIFile(root, cliCredentialsFile, true)
	if err != nil || mode != cliProfileCredentialMode || !bytes.Equal(stock, again) {
		return outbound.Credentials{}, cliCredentialsUnavailable()
	}
	return officialCLIArchive(archive)
}

// Compare the open directory against the stock location so an explicit XDG
// spelling can use the archive only when it resolves to that same directory.
func isDefaultCLIDataRoot(root *os.Root) bool {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return false
	}
	stock, err := os.Stat(filepath.Join(home, ".local", "share"))
	if err != nil {
		return false
	}
	active, err := root.Stat(".")
	return err == nil && os.SameFile(stock, active)
}

func readCLIFile(root *os.Root, name string, private bool) ([]byte, os.FileMode, error) {
	unavailable := cliCredentialsUnavailable()
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return nil, 0, unavailable
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, unavailable
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) || after.Size() > cliCredentialsMax ||
		private && after.Mode() != cliProfileCredentialMode {
		return nil, 0, unavailable
	}
	body, err := io.ReadAll(io.LimitReader(file, cliCredentialsMax+1))
	if err != nil || len(body) > cliCredentialsMax {
		return nil, 0, unavailable
	}
	afterRead, err := root.Lstat(name)
	if err != nil || !os.SameFile(after, afterRead) || afterRead.Mode() != after.Mode() ||
		afterRead.Size() != after.Size() || !afterRead.ModTime().Equal(after.ModTime()) {
		return nil, 0, unavailable
	}
	return body, after.Mode(), nil
}

func cliCredentialsWrongServer() *sdk.Error {
	return &sdk.Error{Code: "permission_denied", Message: "Devin CLI sign-in belongs to a different server", Outcome: "not-started"}
}

func cliVendorCredentials(values map[string]string, server string) (outbound.Credentials, error) {
	credentials := outbound.Credentials{Key: values["windsurf_api_key"]}
	if strings.HasPrefix(credentials.Key, cliProfileKeyPrefix) || credentials.Validate() != nil {
		return outbound.Credentials{}, cliCredentialsUnavailable()
	}
	origin, exists := values["api_server_url"]
	if !exists {
		origin = outbound.DefaultServer
	}
	if strings.TrimRight(origin, "/") != server {
		return outbound.Credentials{}, cliCredentialsWrongServer()
	}
	return credentials, nil
}

func parseCLICredentials(body string) (map[string]string, bool) {
	if !utf8.ValidString(body) || strings.ContainsRune(body, 0) {
		return nil, false
	}
	values := make(map[string]string)
	for raw := range strings.Lines(body) {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		field, value, found := strings.Cut(line, "=")
		field, value = strings.TrimSpace(field), strings.TrimSpace(value)
		if !found || field == "" || strings.Trim(field, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			return nil, false
		}
		if _, duplicate := values[field]; duplicate {
			return nil, false
		}
		switch {
		case strings.HasPrefix(value, `"`):
			var decoded string
			if json.Unmarshal([]byte(value), &decoded) != nil {
				return nil, false
			}
			values[field] = decoded
		case strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'") && strings.Count(value, "'") == 2:
			values[field] = value[1 : len(value)-1]
		case field == "dangerously_skip_plugin_authentication" && (value == "true" || value == "false"):
			values[field] = value
		default:
			return nil, false
		}
	}
	return values, true
}
