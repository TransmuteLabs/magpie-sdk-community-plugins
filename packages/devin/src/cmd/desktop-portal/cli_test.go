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
	sessions := cliSessionProfile{root: filepath.Join(t.TempDir(), "devin"), database: filepath.Join(t.TempDir(), "sessions.db"), store: "files"}
	t.Setenv("DEVIN_API_KEY", "gateway-fixture-key")
	t.Setenv("WINDSURF_API_KEY", "unrelated-fixture-key")
	t.Setenv("HTTPS_PROXY", "http://other.invalid")
	t.Setenv("DEVIN_TEST_KEEP", "unrelated-devin-option")
	t.Setenv("DEVIN_SESSIONS_DIR", "ignored-duplicate")
	t.Setenv("DEVIN_SESSION_STORE", "ignored-store")
	t.Setenv("CHISEL_SESSION_DB", "ignored-database")
	t.Setenv("CHISEL_MOCK_BACKEND_ADDR", "external-fixture")
	firstRoot, nextRoot := t.TempDir(), t.TempDir()
	firstKey, nextKey := "first-local-fixture-key", "second-local-fixture-key"
	first, env, err := prepareCLIProfile(profile, firstRoot, sessions, "http://127.0.0.1:1234", firstKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, []byte("{\"test\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(first, 0o644); err != nil {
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
		!slices.Contains(env, "DEVIN_SESSIONS_DIR="+sessions.root) || !slices.Contains(env, "DEVIN_SESSION_STORE=files") ||
		!slices.Contains(env, "CHISEL_SESSION_DB="+sessions.database) ||
		slices.ContainsFunc(env, func(value string) bool {
			return strings.Contains(value, "fixture-key") && value != "WINDSURF_API_KEY="+firstKey ||
				value == "DEVIN_SESSIONS_DIR=ignored-duplicate" || value == "CHISEL_SESSION_DB=ignored-database" ||
				value == "DEVIN_SESSION_STORE=ignored-store" || strings.HasPrefix(value, "CHISEL_MOCK_BACKEND_ADDR=") ||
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

func TestCLISessionsKeepStandaloneStoreAndDatabaseOverride(t *testing.T) {
	home, config := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("DEVIN_SESSION_STORE", "")
	database := filepath.Join(home, "override.db")
	t.Setenv("CHISEL_SESSION_DB", database)
	path := filepath.Join(config, "devin")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "config.json"), []byte(`{
		// Match standalone settings with comments, trailing commas and quoted delimiters.
		"session_store": "files",
		"unrelated": { "url": "https://example.invalid/*", },
		/* closing */ }
	`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := cliSessions(home)
	if err != nil || got.store != "files" || got.database != database {
		t.Fatalf("standalone session configuration = %+v, %v", got, err)
	}
	t.Setenv("DEVIN_SESSION_STORE", "sqlite")
	got, err = cliSessions(home)
	if err != nil || got.store != "sqlite" {
		t.Fatalf("explicit store selection = %+v, %v", got, err)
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
	for _, args := range [][]string{
		{"--model", "group/selected", "cloud"},
		{".", "cloud"},
		{"-p", "cloud"},
		{"-r", "cloud"},
		{"--model", "cloud"},
		{"--model", "help", "cloud"},
		{"--model", "help", "auth", "login"},
		{"--model", "auth", "login"},
		{"--harness", "list", "ssh", "session"},
		{"ssh", "session"},
		{"forward", "session", "3000"},
		{"connect", "code"},
		{"worker"},
		{"acp", "--login"},
		{"setup"},
		{"desktop"},
		{"uninstall"},
		{"update"},
		{"--model=group/selected", "auth", "login"},
		{"auth", "logout"},
	} {
		if err := validateCLIArgs(args); err == nil {
			t.Errorf("%v: external launch command accepted", args)
		}
	}
	for _, args := range [][]string{
		{"--model", "group/selected", "models"},
		{"-p=cloud"},
		{"-p=--cloud"},
		{"-r=cloud"},
		{"-r"},
		{"auth", "status"},
		{"help", "cloud"},
		{"mcp", "get", "cloud"},
		{"--model", "group/selected", "mcp", "get", "cloud"},
		{"--", "cloud"},
		{"--", "auth", "--help"},
	} {
		if err := validateCLIArgs(args); err != nil {
			t.Errorf("%v: ordinary local command refused: %v", args, err)
		}
	}
}

func TestCLILaunchKeepsExplicitInProcessMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", home)
	t.Setenv("DEVIN_API_KEY", "gateway-fixture-key")
	t.Setenv("WINDSURF_API_SERVER_URL", "http://127.0.0.1:3425")
	executable := filepath.Join(home, "devin", "cli", "_versions", "current", "bin", "devin")
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatal(err)
	}
	const child = `#!/bin/sh
[ "$1" = --config ] && [ -r "$2" ] &&
[ "$3" = --process-model ] && [ "$4" = in-process ] &&
[ "$5" = -p ] && [ "$6" = -- ] && [ "$7" = --process-model=daemon ] &&
[ "$#" = 7 ]
`
	if err := os.WriteFile(executable, []byte(child), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-p", "--process-model", "in-process", "--", "--process-model=daemon"},
		{"--process-model=in-process", "-p", "--", "--process-model=daemon"},
	} {
		if err := runCLI(t.Context(), args); err != nil {
			t.Errorf("%v: equivalent process mode did not launch: %v", args, err)
		}
	}
}

func TestCLIModelIgnoresPromptArguments(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"separate", []string{"--model", "group/model", "-r"}, "group/model"},
		{"attached", []string{"--model=group/model", "-c"}, "group/model"},
		{"last model", []string{"--model", "first", "--model=group/model", "-c"}, "group/model"},
		{"literal", []string{"-p", "--", "--model", "literal"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := cliModel(tt.args); got != tt.want {
				t.Fatalf("CLI model = %q, want %q", got, tt.want)
			}
		})
	}
}
