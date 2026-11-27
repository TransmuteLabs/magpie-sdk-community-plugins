package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/desktop"
)

func main() {
	var webAddress string
	config := desktop.PortalConfig{
		ClientKey:  os.Getenv("MAGPIE_DEVIN_DESKTOP_KEY"),
		GatewayKey: os.Getenv("MAGPIE_GATEWAY_KEY"),
		LoginCode:  os.Getenv("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"),
	}
	flag.StringVar(&config.Address, "listen", "127.0.0.1:3001", "numeric loopback address for the local Desktop portal")
	flag.StringVar(&config.GatewayURL, "gateway", "", "numeric loopback HTTP address of Magpie")
	flag.StringVar(&config.Origin, "origin", "", "optional exact Desktop client origin")
	flag.StringVar(&webAddress, "web-listen", "", "optional separate numeric loopback address for Desktop sign-in help")
	flag.Parse()
	if err := run(config, webAddress); err != nil {
		log.Fatal(err)
	}
}

func run(config desktop.PortalConfig, webAddress string) error {
	portal, err := desktop.NewPortal(config)
	if err != nil {
		return err
	}
	servers := []*http.Server{portalServer(config.Address, portal)}
	if webAddress != "" {
		handler, err := portal.BootstrapWeb(webAddress)
		if err != nil {
			return err
		}
		servers = append(servers, portalServer(webAddress, handler))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var listeners []net.Listener
	for _, server := range servers {
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", server.Addr)
		if err != nil {
			return err
		}
		defer listener.Close()
		listeners = append(listeners, listener)
	}
	done := make(chan error, len(servers))
	for index, server := range servers {
		go func() {
			done <- server.Serve(listeners[index])
		}()
	}
	var result error
	remaining := len(servers)
	select {
	case result = <-done:
		remaining--
	case <-ctx.Done():
	}
	timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, server := range servers {
		if err := server.Shutdown(timeout); err != nil {
			result = errors.Join(result, err, server.Close())
		}
	}
	for range remaining {
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func portalServer(address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: address, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10,
	}
}
