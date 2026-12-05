package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	if len(os.Args) == 3 && os.Args[1] == "--magpie-mode" && os.Args[2] == "cli-service" {
		if err := runCLIService(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "--magpie-mode" && os.Args[2] == "desktop-signin-recover" {
		data, err := desktopSignInDataHome()
		if err == nil {
			err = recoverDesktopSignIn(data)
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "--magpie-mode" && os.Args[2] == "desktop-signin-lease" {
		if err := runDesktopSignInLease(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) >= 3 && os.Args[1] == "--magpie-mode" && os.Args[2] == "desktop-agent" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := runDesktopAgent(ctx, os.Args[3:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) >= 3 && os.Args[1] == "--magpie-mode" && os.Args[2] == "cli" {
		runCLIMain(os.Args[3:])
		return
	}
	var webAddress string
	var readyFD int
	config := desktop.PortalConfig{
		ClientKey:      os.Getenv("MAGPIE_DEVIN_DESKTOP_KEY"),
		GatewayKey:     os.Getenv("MAGPIE_GATEWAY_KEY"),
		LoginCode:      os.Getenv("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"),
		AccountCatalog: true,
	}
	flag.StringVar(&config.Address, "listen", "127.0.0.1:3001", "numeric loopback address for the local Desktop portal")
	flag.StringVar(&config.GatewayURL, "gateway", "", "numeric loopback HTTP address of Magpie")
	flag.StringVar(&config.Origin, "origin", "", "optional exact Desktop client origin")
	flag.StringVar(&webAddress, "web-listen", "", "optional separate numeric loopback address for Desktop sign-in help")
	flag.IntVar(&readyFD, "ready-fd", 0, "inherited launcher pipe to signal that all listeners are bound")
	flag.Parse()
	if err := run(config, webAddress, readyFD); err != nil {
		log.Fatal(err)
	}
}

func run(config desktop.PortalConfig, webAddress string, readyFD int) error {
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
	if err := signalLauncherReady(readyFD); err != nil {
		return err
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

func signalLauncherReady(fd int) error {
	if fd == 0 {
		return nil
	}
	if fd < 3 {
		return fmt.Errorf("invalid launcher readiness descriptor %d", fd)
	}
	pipe := os.NewFile(uintptr(fd), "launcher-ready")
	if pipe == nil {
		return errors.New("launcher readiness descriptor is unavailable")
	}
	defer pipe.Close()
	info, err := pipe.Stat()
	if err != nil {
		return fmt.Errorf("inspect launcher readiness pipe: %w", err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("launcher readiness descriptor is not a pipe")
	}
	if _, err := pipe.Write([]byte{1}); err != nil {
		return fmt.Errorf("signal launcher readiness: %w", err)
	}
	return nil
}

func portalServer(address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: address, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10,
	}
}
