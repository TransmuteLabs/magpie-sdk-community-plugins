package desktop

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
)

func TestStockCLIPortalOrdersCatalogWithoutRewritingResume(t *testing.T) {
	const selected = "group/selected"
	const other = "group/other"
	const retired = "retired/vendor"
	const session = "existing-session"
	rows := func(id string) []byte { return protoBytes(1, protoText(22, id)) }
	catalog := append(rows(other), rows(selected)...)
	wantCatalog := append(rows(selected), rows(other)...)
	var chatCalls, catalogCalls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+gatewayKey {
			t.Error("gateway request lacked the scoped key")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case CLIAgentGatewayPath + codec.CliModelsPath, CLIAgentGatewayPath + codec.CliModelsSitePath:
			catalogCalls.Add(1)
			w.Header().Set("Content-Type", "application/proto")
			_, _ = w.Write(catalog)
		case CLIAgentGatewayPath + codec.DesktopChatPath:
			chatCalls.Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Contains(body, protoText(21, other)) ||
				!bytes.Contains(body, protoText(28, session)) ||
				!bytes.Contains(body, []byte("old user message")) ||
				!bytes.Contains(body, []byte("old assistant reply")) ||
				bytes.Contains(body, protoText(21, selected)) {
				t.Error("resume changed the active UID, session, or prior visible turns")
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected gateway route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(backend.Close)
	frontend := httptest.NewUnstartedServer(nil)
	t.Cleanup(frontend.Close)
	portal, err := NewPortal(PortalConfig{
		Address: frontend.Listener.Addr().String(), GatewayURL: backend.URL + CLIAgentGatewayPath,
		ClientKey: clientKey, GatewayKey: gatewayKey, CLI: true, CLIModel: selected,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(portal.CloseIdleConnections)
	frontend.Config.Handler = portal
	frontend.Start()
	send := func(path string, body []byte, stream bool) []byte {
		t.Helper()
		request := portalRequest(t, t.Context(), frontend.URL+path, body, stream)
		request.Header.Set("X-Api-Key", clientKey)
		response, err := frontend.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		got, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("portal returned HTTP %d, read error %v", response.StatusCode, err)
		}
		return got
	}
	resume := connectFrame(bytes.Join([][]byte{
		metadataMessage(clientKey), protoText(21, other), protoText(28, session),
		protoBytes(3, protoPrompt(1, "old user message")),
		protoBytes(3, protoPrompt(2, "old assistant reply", protoText(22, retired))),
		protoBytes(3, protoPrompt(1, "next user message")),
	}, nil))
	send(codec.Path, resume, true)
	if chatCalls.Load() != 1 || catalogCalls.Load() != 0 {
		t.Fatal("resume did not dispatch exactly once without a catalog preflight")
	}
	for _, path := range []string{codec.CliModelsPath, codec.CliModelsSitePath} {
		if got := send(path, nil, false); !bytes.Equal(got, wantCatalog) {
			t.Fatalf("selected route was not first in %s", path)
		}
	}
}
