package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCLIProfileKeepsCredentialsPerLaunchAndDeviceStateShared(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "share", "devin-cli")
	sessions := filepath.Join(t.TempDir(), "devin")
	t.Setenv("DEVIN_API_KEY", "gateway-fixture-key")
	t.Setenv("WINDSURF_API_KEY", "unrelated-fixture-key")
	t.Setenv("HTTPS_PROXY", "http://other.invalid")
	t.Setenv("DEVIN_TEST_KEEP", "unrelated-devin-option")
	t.Setenv("DEVIN_SESSIONS_DIR", "ignored-duplicate")
	t.Setenv("DEVIN_SESSION_STORE", "files")
	firstRoot, nextRoot := t.TempDir(), t.TempDir()
	firstKey, nextKey := "first-local-fixture-key", "second-local-fixture-key"
	first, env, err := prepareCLIProfile(profile, firstRoot, sessions, "http://127.0.0.1:1234", firstKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, []byte("{\"test\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join("devin", "cli", "trusted_workspaces.json")
	if err := os.WriteFile(filepath.Join(firstRoot, state), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	next, _, err := prepareCLIProfile(profile, nextRoot, sessions, "http://127.0.0.1:4321", nextKey)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(next); err != nil || string(body) != "{\"test\":true}\n" || next != first {
		t.Fatalf("profile settings changed across launches: %s %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(nextRoot, state)); err != nil || string(body) != "first" {
		t.Fatalf("profile device state not shared: %s %v", body, err)
	}
	for _, item := range []struct {
		root string
		key  string
		port string
	}{{firstRoot, firstKey, "1234"}, {nextRoot, nextKey, "4321"}} {
		path := filepath.Join(item.root, "devin", "credentials.toml")
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("credential is not private: %v", err)
		}
		body, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(body), "windsurf_api_key = \""+item.key+"\"\n") ||
			strings.Count(string(body), "http://127.0.0.1:"+item.port) != 3 {
			t.Fatal("credential does not bind this launch's client and endpoints")
		}
	}
	if !slices.Contains(env, "WINDSURF_API_KEY="+firstKey) || !slices.Contains(env, "XDG_DATA_HOME="+firstRoot) ||
		!slices.Contains(env, "DEVIN_SESSIONS_DIR="+sessions) || !slices.Contains(env, "DEVIN_SESSION_STORE=files") ||
		slices.ContainsFunc(env, func(value string) bool {
			return strings.Contains(value, "fixture-key") && value != "WINDSURF_API_KEY="+firstKey ||
				value == "DEVIN_SESSIONS_DIR=ignored-duplicate" ||
				strings.HasPrefix(value, "HTTPS_PROXY=") || strings.HasPrefix(value, "DEVIN_TEST_KEEP=")
		}) {
		t.Fatal("child environment does not isolate credentials and routing")
	}
}

func TestCLISessionsRootMatchesStandaloneClient(t *testing.T) {
	home, xdg, override := t.TempDir(), t.TempDir(), t.TempDir()
	for _, test := range []struct {
		name, xdg, override, want string
	}{
		{name: "default", want: filepath.Join(home, ".local", "share", "devin")},
		{name: "xdg", xdg: xdg, want: filepath.Join(xdg, "devin")},
		{name: "explicit", xdg: xdg, override: override, want: override},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", test.xdg)
			t.Setenv("DEVIN_SESSIONS_DIR", test.override)
			got, err := cliSessionsRoot(home)
			if err != nil || got != test.want {
				t.Fatalf("session root = %q, %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestCLILaunchRejectsExternalOverrides(t *testing.T) {
	t.Setenv("DEVIN_API_KEY", "gateway-fixture-key")
	t.Setenv("WINDSURF_API_SERVER_URL", "http://127.0.0.1:3425")
	for _, arg := range []string{"--cloud", "--config=elsewhere", "--process-model=daemon"} {
		if err := runCLI(t.Context(), []string{arg}); err == nil || !strings.Contains(err.Error(), "is managed") {
			t.Errorf("%s: launch override accepted (%v)", arg, err)
		}
	}
}
