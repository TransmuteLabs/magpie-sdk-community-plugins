package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode"

	devin "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin"
	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/desktop"
	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const cliPortalConfigure = "devin-cli-portal.configure"

type cliPortalConfiguration struct {
	Revision   string `json:"revision"`
	Gateway    string `json:"gateway"`
	GatewayKey string `json:"gatewayKey"`
	PortalKey  string `json:"portalKey"`
	Model      string `json:"model"`
}

type cliPortalService struct {
	mu       sync.RWMutex
	address  string
	portal   *desktop.Portal
	config   cliPortalConfiguration
	revision uint64
	stopped  bool
}

func runCLIService() error {
	manifest, err := devin.StockCLIPortalManifest()
	if err != nil {
		return err
	}
	service := &cliPortalService{}
	return sdk.Serve(context.Background(), os.Stdin, os.Stdout, sdk.Module{
		Manifest: manifest,
		Start:    service.start,
		Actions:  map[string]sdk.Handler{cliPortalConfigure: service.configure},
	})
}

func (service *cliPortalService) start(ctx context.Context, module sdk.ModuleContext) (sdk.ModuleReady, func(), error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return sdk.ModuleReady{}, nil, err
	}
	service.address = listener.Addr().String()
	server := portalServer(service.address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, values := range module.HTTPHeaders() {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
		service.mu.RLock()
		portal := service.portal
		service.mu.RUnlock()
		if portal == nil {
			http.Error(w, "Devin CLI portal is not configured", http.StatusServiceUnavailable)
			return
		}
		portal.ServeHTTP(w, r)
	}))
	server.BaseContext = func(net.Listener) context.Context { return ctx }
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	dispose := func() {
		service.mu.Lock()
		service.stopped = true
		portal := service.portal
		service.portal = nil
		service.config = cliPortalConfiguration{}
		service.mu.Unlock()
		_ = server.Close()
		_ = listener.Close()
		<-done
		if portal != nil {
			portal.CloseIdleConnections()
		}
	}
	return sdk.ModuleReady{Endpoints: map[string]string{"native": "http://" + service.address}}, dispose, nil
}

func (service *cliPortalService) configure(ctx context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
	var config cliPortalConfiguration
	if err := outbound.DecodeParameters(call.Params, &config); err != nil {
		return nil, errors.New("invalid Devin CLI portal configuration")
	}
	revision, err := strconv.ParseUint(config.Revision, 10, 64)
	endpoint, urlErr := url.Parse(config.Gateway)
	if err != nil || revision == 0 || strconv.FormatUint(revision, 10) != config.Revision ||
		urlErr != nil || endpoint.Path != desktop.CLIAgentGatewayPath || endpoint.RawPath != "" ||
		!validServicePortalKey(config.PortalKey) || config.Model == "" || len(config.Model) > 8192 ||
		strings.HasPrefix(config.Model, "-") || strings.HasPrefix(config.Model, "/") ||
		strings.HasSuffix(config.Model, "/") || strings.ContainsFunc(config.Model, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		return nil, errors.New("invalid Devin CLI portal configuration")
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if service.stopped || revision < service.revision ||
		revision == service.revision && config != service.config {
		return nil, errors.New("stale Devin CLI portal configuration")
	}
	if revision != service.revision {
		portal, err := desktop.NewPortal(desktop.PortalConfig{
			Address: service.address, GatewayURL: config.Gateway, GatewayKey: config.GatewayKey,
			ClientKey: config.PortalKey, CLI: true, CLIModel: config.Model,
		})
		if err != nil {
			return nil, err
		}
		if service.portal != nil {
			service.portal.CloseIdleConnections()
		}
		service.portal, service.config, service.revision = portal, config, revision
	}
	return map[string]string{"revision": config.Revision}, nil
}

func validServicePortalKey(key string) bool {
	suffix, ok := strings.CutPrefix(key, "sk-magpie-devin-cli-")
	return ok && len(suffix) >= 24 && len(key) <= 256 &&
		strings.Trim(suffix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}
