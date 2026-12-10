package devin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	cliProfileTestEndpoint = "http://127.0.0.1:41873" + cliProfilePortalMount
	cliProfileTestKey      = cliProfileKeyPrefix + "synthetic-local-client-key"
)

func cliProfileTestSnapshot(path string, body []byte, mode uint32) sdk.ActionSettingFile {
	if mode == 0 && body == nil {
		return sdk.ActionSettingFile{Path: path, BeforeHash: sdk.MissingActionHash}
	}
	sum := sha256.Sum256(body)
	return sdk.ActionSettingFile{
		Path: path, Body: body, BeforeHash: hex.EncodeToString(sum[:]), Mode: mode, Exists: true,
	}
}

func cliProfileTestApply(files cliProfileSnapshots, changes []sdk.FileChange) cliProfileSnapshots {
	for _, change := range changes {
		snapshot := cliProfileTestSnapshot(change.Path, change.Body, change.Mode)
		if change.Path == cliProfileCredentialPath {
			files.Stock = snapshot
		} else {
			files.Archive = snapshot
		}
	}
	return files
}

func TestCLIProfileFilesRoundTrip(t *testing.T) {
	for _, test := range []struct {
		name string
		body []byte
		mode uint32
	}{
		{"restore", []byte("# stock\r\nwindsurf_api_key = 'synthetic-original'\r\napi_server_url = 'https://org.example.invalid'\r\nextra = 'preserved'\r\n"), 0o640},
		{"delete", nil, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := cliProfileSnapshots{
				Stock:   cliProfileTestSnapshot(cliProfileCredentialPath, test.body, test.mode),
				Archive: cliProfileTestSnapshot(cliProfileArchivePath, nil, 0),
			}
			count := 1
			if original.Stock.Exists {
				count++
			}
			files, err := cliProfileFiles(original, cliProfileSnapshots{}, nil, true, cliProfileTestEndpoint, cliProfileTestKey)
			if err != nil || len(files) != count {
				t.Fatalf("connect: %d changes, %v", len(files), err)
			}
			want := "windsurf_api_key = \"" + cliProfileTestKey + "\"\n" +
				"api_server_url = \"http://127.0.0.1:41873/agent/devin-native/native\"\n" +
				"devin_webapp_host = \"http://127.0.0.1:41873/agent/devin-native/native\"\n" +
				"devin_api_url = \"http://127.0.0.1:41873/agent/devin-native/native\"\n"
			if stock := files[0]; stock.Path != ".local/share/devin/credentials.toml" || stock.BeforeHash != original.Stock.BeforeHash ||
				stock.Mode != 0o600 || stock.Remove || string(stock.Body) != want {
				t.Fatal("connect did not emit exactly the private portal credentials")
			}
			if count == 2 {
				archive := files[1]
				if archive.Path != ".local/share/devin/.magpie-cli-credentials.toml" || archive.BeforeHash != sdk.MissingActionHash ||
					archive.Remove || archive.Mode != 0o600 || !bytes.Equal(archive.Body, test.body) {
					t.Fatal("connect did not preserve exact original bytes in a private archive")
				}
			}
			owned := cliProfileTestApply(original, files)
			if again, err := cliProfileFiles(owned, original, &owned, true, cliProfileTestEndpoint, cliProfileTestKey); err != nil || len(again) != 0 {
				t.Fatalf("unchanged sync: %d changes, %v", len(again), err)
			}
			updates, err := cliProfileFiles(owned, original, &owned, true, cliProfileTestEndpoint, cliProfileTestKey+"-rotated")
			if err != nil || len(updates) != 1 || updates[0].Path != owned.Stock.Path ||
				updates[0].BeforeHash != owned.Stock.BeforeHash || updates[0].Mode != 0o600 ||
				!bytes.Contains(updates[0].Body, []byte(cliProfileTestKey+"-rotated")) {
				t.Fatalf("key change should write stock only: %d changes, %v", len(updates), err)
			}
			owned = cliProfileTestApply(owned, updates)
			files, err = cliProfileFiles(owned, original, &owned, false, "", "")
			if err != nil || len(files) != count {
				t.Fatalf("disconnect: %d changes, %v", len(files), err)
			}
			if stock := files[0]; stock.Path != owned.Stock.Path || stock.BeforeHash != owned.Stock.BeforeHash ||
				stock.Remove == original.Stock.Exists || stock.Mode != original.Stock.Mode || !bytes.Equal(stock.Body, test.body) {
				t.Fatal("disconnect did not restore the exact stock snapshot")
			}
			if count == 2 {
				archive := files[1]
				if archive.Path != owned.Archive.Path || archive.BeforeHash != owned.Archive.BeforeHash ||
					!archive.Remove || archive.Mode != 0 || len(archive.Body) != 0 {
					t.Fatal("disconnect did not remove the owned archive")
				}
			}
		})
	}
}

func TestCLIProfileFilesRejectsDrift(t *testing.T) {
	prior := cliProfileSnapshots{
		Stock:   cliProfileTestSnapshot(cliProfileCredentialPath, []byte("windsurf_api_key = 'synthetic-original'\n"), 0o640),
		Archive: cliProfileTestSnapshot(cliProfileArchivePath, nil, 0),
	}
	files, err := cliProfileFiles(prior, cliProfileSnapshots{}, nil, true, cliProfileTestEndpoint, cliProfileTestKey)
	if err != nil {
		t.Fatal(err)
	}
	owned := cliProfileTestApply(prior, files)
	for _, test := range []struct {
		name    string
		current cliProfileSnapshots
	}{
		{"stock bytes", cliProfileSnapshots{cliProfileTestSnapshot(cliProfileCredentialPath, []byte("edited"), 0o600), owned.Archive}},
		{"stock mode", cliProfileSnapshots{cliProfileTestSnapshot(cliProfileCredentialPath, owned.Stock.Body, 0o640), owned.Archive}},
		{"stock missing", cliProfileSnapshots{cliProfileTestSnapshot(cliProfileCredentialPath, nil, 0), owned.Archive}},
		{"archive bytes", cliProfileSnapshots{owned.Stock, cliProfileTestSnapshot(cliProfileArchivePath, []byte("edited"), 0o600)}},
		{"archive mode", cliProfileSnapshots{owned.Stock, cliProfileTestSnapshot(cliProfileArchivePath, owned.Archive.Body, 0o640)}},
		{"archive missing", cliProfileSnapshots{owned.Stock, prior.Archive}},
		{"outside profile", cliProfileSnapshots{cliProfileTestSnapshot(".local/share/devin/cli/session.json", owned.Stock.Body, 0o600), owned.Archive}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, connect := range []bool{true, false} {
				if files, err := cliProfileFiles(test.current, prior, &owned, connect, cliProfileTestEndpoint, cliProfileTestKey); err == nil || len(files) != 0 {
					t.Fatalf("drift with connect=%v produced %d changes, %v", connect, len(files), err)
				}
			}
		})
	}
	collision := cliProfileSnapshots{prior.Stock, owned.Archive}
	if files, err := cliProfileFiles(collision, cliProfileSnapshots{}, nil, true, cliProfileTestEndpoint, cliProfileTestKey); err == nil || len(files) != 0 {
		t.Fatalf("unowned archive: %d changes, %v", len(files), err)
	}
	marked := cliProfileSnapshots{owned.Stock, prior.Archive}
	if files, err := cliProfileFiles(marked, cliProfileSnapshots{}, nil, true, cliProfileTestEndpoint, cliProfileTestKey+"-different"); err == nil || len(files) != 0 {
		t.Fatalf("unowned portal profile: %d changes, %v", len(files), err)
	}
	if files, err := cliProfileFiles(owned, cliProfileSnapshots{}, &owned, false, "", ""); err == nil || len(files) != 0 {
		t.Fatalf("missing original: %d changes, %v", len(files), err)
	}
}

func TestCLIProfileCredentialsRequiresPortalOriginAndKey(t *testing.T) {
	for _, endpoint := range []string{
		"http://127.0.0.1:41873", "http://example.com:41873" + cliProfilePortalMount, "http://localhost:41873" + cliProfilePortalMount,
		"http://127.0.0.1" + cliProfilePortalMount, "http://127.0.0.1:0" + cliProfilePortalMount, "https://127.0.0.1:41873" + cliProfilePortalMount,
		cliProfileTestEndpoint + "/", cliProfileTestEndpoint + "?", cliProfileTestEndpoint + "#", "http://user@127.0.0.1:41873",
	} {
		if body, err := cliProfileCredentials(endpoint, cliProfileTestKey); err == nil || body != nil {
			t.Fatalf("invalid endpoint %q accepted", endpoint)
		}
	}
	for _, key := range []string{"", "synthetic-unmarked-client-key", cliProfileKeyPrefix + "short", cliProfileTestKey + "\n", strings.Repeat("a", 257)} {
		if body, err := cliProfileCredentials(cliProfileTestEndpoint, key); err == nil || body != nil {
			t.Fatal("invalid portal key accepted")
		}
	}
	if _, err := cliProfileCredentials("http://[::1]:41873"+cliProfilePortalMount, cliProfileTestKey); err != nil {
		t.Fatalf("numeric IPv6 loopback: %v", err)
	}
}

func TestStockCLIProfileAgentPlan(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the stock CLI profile requires Linux or macOS")
	}
	for _, withDesktop := range []bool{false, true} {
		module, err := NewStockCLIAgent(ModuleOptions{}, withDesktop)
		if err != nil {
			t.Fatal(err)
		}
		agent := module.Manifest.Agents[0]
		if agent.ID != AgentID || agent.Launch != nil || len(agent.ConfigFiles) != 2 ||
			module.Manifest.Contract.Version.Minor != 26 || module.Manifest.Version != "0.8.17" {
			t.Fatal("stock package lost its direct profile contract")
		}
		if module.Manifest.Contract.Has(sdk.NativeAccountOperations) || len(module.Manifest.AccountOperations) != 0 {
			t.Fatal("stock package advertises legacy account operations")
		}
		legacy, err := NewAgent(ModuleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, operation := range legacy.Manifest.AccountOperations {
			if _, declared := module.Manifest.ResolveAction(operation.Action); declared || module.Actions[operation.Action] != nil {
				t.Errorf("stock package includes legacy account action %s", operation.Action)
			}
		}
		for _, inbound := range module.Inbounds {
			if _, legacy := inbound.(codec.AccountAdapter); legacy {
				t.Errorf("stock package includes legacy account inbound %s", inbound.ID())
			}
		}
		component, err := StockCLIPortalManifest()
		if err != nil || component.Component == nil || component.Component.ID != "devin-cli-portal" {
			t.Fatalf("invalid stock service manifest, %v", err)
		}
		initial := []sdk.ActionSettingFile{
			cliProfileTestSnapshot(cliProfileCredentialPath, nil, 0),
			cliProfileTestSnapshot(cliProfileArchivePath, nil, 0),
		}
		settings, err := json.Marshal(sdk.ActionSettings{Files: initial})
		if err != nil {
			t.Fatal(err)
		}
		options, err := json.Marshal(agentOptions{PortalEndpoint: cliProfileTestEndpoint, PortalKey: cliProfileTestKey})
		if err != nil {
			t.Fatal(err)
		}
		binding := &sdk.AgentBindingSnapshot{
			Target: "devin", Revision: "0", Values: map[string]string{"model": "group/fixture"},
		}
		result, err := agentRequest(t, module, sdk.MethodAgentPlan, sdk.AgentPlanRequest{
			ID: AgentID, Action: "connect", Binding: binding, Settings: settings, Options: options,
		})
		plan, ok := result.(sdk.AgentPlan)
		if err != nil || !ok || plan.Binding == nil || !plan.Binding.Connected || len(plan.Files) != 1 ||
			plan.Files[0].Path != cliProfileCredentialPath || plan.Files[0].Mode != 0o600 {
			t.Fatalf("stock plan did not return a private credential write, %v", err)
		}
	}
}
