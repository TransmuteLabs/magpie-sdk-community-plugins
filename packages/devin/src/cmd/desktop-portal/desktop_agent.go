package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/desktop"
)

const stableDesktop = "/Applications/Devin.app"
const stableDesktopVersion = "3.15.14"

func runDesktopAgent(ctx context.Context, args []string) error {
	if runtime.GOOS != "darwin" || len(args) != 0 {
		return errors.New("the Devin Desktop local agent requires the standard macOS app and no extra arguments")
	}
	gatewayKey := os.Getenv("MAGPIE_GATEWAY_KEY")
	gateway, err := url.Parse(os.Getenv("MAGPIE_DEVIN_GATEWAY_URL"))
	if err != nil || gatewayKey == "" {
		return errors.New("connect Devin Desktop in Magpie before launching its local agent")
	}
	if gateway.Hostname() == "localhost" {
		gateway.Host = net.JoinHostPort("127.0.0.1", gateway.Port())
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("Devin Desktop requires the original absolute home directory")
	}
	registry := os.Getenv("MAGPIE_DEVIN_DESKTOP_REGISTRY")
	if registry != filepath.Join(home, ".windsurf", "acp", "registry.json") {
		return errors.New("Devin Desktop requires the checked local ACP registry")
	}
	registered, err := os.Lstat(registry)
	if err != nil || !registered.Mode().IsRegular() {
		return errors.New("Devin Desktop's local ACP registry is unavailable")
	}
	executable := filepath.Join(stableDesktop, "Contents/Resources/app/extensions/windsurf/devin/bin/devin")
	// codesign distinguishes an inline requirement from a file by the leading '='.
	requirement := "=anchor apple generic and certificate leaf[subject.OU] = \"83Z2LHX6XW\" and identifier "
	for _, component := range []struct{ path, id string }{
		{stableDesktop, "com.exafunction.windsurf"}, {executable, "devin"},
	} {
		verifyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		verify := exec.CommandContext(verifyCtx, "/usr/bin/codesign", "--verify", "--strict", "-R",
			requirement+fmt.Sprintf("%q", component.id), component.path)
		verify.Stderr = os.Stderr
		err := verify.Run()
		cancel()
		if err != nil {
			return fmt.Errorf("verify the signed Devin Desktop component %s: %w", component.id, err)
		}
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	version, err := exec.CommandContext(verifyCtx, "/usr/libexec/PlistBuddy", "-c", "Print :CFBundleShortVersionString",
		filepath.Join(stableDesktop, "Contents", "Info.plist")).Output()
	cancel()
	if err != nil || strings.TrimSpace(string(version)) != stableDesktopVersion {
		return fmt.Errorf("the existing-profile route requires Devin Desktop Stable %s", stableDesktopVersion)
	}
	routeCtx, disconnected := context.WithCancel(ctx)
	released := make(chan struct{})
	go func() {
		defer close(released)
		watchDesktopRegistry(routeCtx, registry, registered, disconnected)
	}()
	defer func() {
		disconnected()
		<-released
	}()
	return serveDesktopAgent(routeCtx, executable, home, gateway.String(), gatewayKey)
}

func watchDesktopRegistry(ctx context.Context, path string, original os.FileInfo, changed func()) {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, err := os.Lstat(path)
		if err != nil || !os.SameFile(info, original) ||
			info.Size() != original.Size() || !info.ModTime().Equal(original.ModTime()) {
			changed()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func desktopDataHome(home, data string) (string, error) {
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(data) {
		return "", errors.New("Devin Desktop requires an absolute XDG data directory")
	}
	return filepath.Join(data, "devin"), nil
}

func serveDesktopAgent(ctx context.Context, executable, home, gateway, gatewayKey string) (result error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for Devin Desktop: %w", err)
	}
	defer listener.Close()
	address, key := listener.Addr().String(), rand.Text()
	portal, err := desktop.NewPortal(desktop.PortalConfig{
		Address: address, GatewayURL: gateway, GatewayKey: gatewayKey, ClientKey: key,
	})
	if err != nil {
		return err
	}
	signIn, release, err := startDesktopSignInLease(ctx, home)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, release()) }()

	server := portalServer(address, portal)
	serverDone := make(chan error, 1)
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		serverDone <- server.Serve(listener)
		cancel()
	}()

	command := exec.CommandContext(childCtx, executable, "--process-model", "in-process", "acp")
	command.Env = desktopAgentEnvironment(os.Environ(), home, "http://"+address, key)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Keep the lease while Devin is still alive even if its launcher exits.
	command.ExtraFiles = []*os.File{signIn}
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	// Desktop signals the ACP process group with SIGKILL after four seconds.
	command.WaitDelay = 2500 * time.Millisecond
	childErr := command.Run()
	closeErr := server.Close()
	serverErr := <-serverDone
	if errors.Is(serverErr, http.ErrServerClosed) || errors.Is(serverErr, net.ErrClosed) {
		serverErr = nil
	}
	return errors.Join(childErr, closeErr, serverErr)
}

// The lease owner waits for both the launcher and its child to close the pipe.
// This also restores the file if the launcher exits without a deferred cleanup.
func startDesktopSignInLease(ctx context.Context, home string) (*os.File, func() error, error) {
	program, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	ready, notify, err := os.Pipe()
	if err != nil {
		return nil, nil, errors.Join(err, read.Close(), write.Close())
	}
	defer ready.Close()
	command := exec.Command(program, "--magpie-mode", "desktop-signin-lease")
	detachDesktopSignInLease(command)
	command.Stdin, command.Stdout, command.Stderr = read, notify, os.Stderr
	command.Env = []string{"HOME=" + home, "XDG_DATA_HOME=" + os.Getenv("XDG_DATA_HOME")}
	if err := command.Start(); err != nil {
		return nil, nil, errors.Join(err, read.Close(), write.Close(), notify.Close())
	}
	wait := make(chan error, 1)
	go func() { wait <- command.Wait() }()
	release := func() error {
		closeErr := write.Close()
		timer := time.NewTimer(6 * time.Second)
		defer timer.Stop()
		select {
		case err := <-wait:
			return errors.Join(closeErr, err)
		case <-timer.C:
			return errors.Join(closeErr, errors.New("waiting for remaining Devin processes to release the sign-in backup"))
		}
	}
	if err := errors.Join(read.Close(), notify.Close()); err != nil {
		return nil, nil, errors.Join(err, release())
	}
	startup, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	stop := context.AfterFunc(startup, func() { _ = ready.Close() })
	defer stop()
	var marker [1]byte
	if _, err := io.ReadFull(ready, marker[:]); err != nil {
		return nil, nil, errors.Join(err, startup.Err(), release())
	}
	if marker[0] != 1 || startup.Err() != nil {
		return nil, nil, errors.Join(errors.New("Devin sign-in lease did not become ready"), startup.Err(), release())
	}
	return write, release, nil
}

func desktopSignInDataHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errors.New("Devin Desktop requires the original absolute home directory")
	}
	return desktopDataHome(home, os.Getenv("XDG_DATA_HOME"))
}

func runDesktopSignInLease() (result error) {
	ignoreDesktopSignInSignals()
	data, err := desktopSignInDataHome()
	if err != nil {
		return err
	}
	_, release, err := holdDesktopSignIn(data)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, release()) }()
	if _, err := os.Stdout.Write([]byte{1}); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}

func desktopAgentEnvironment(parent []string, home, endpoint, key string) []string {
	env := make([]string, 0, len(parent)+8)
	for _, setting := range parent {
		name, _, _ := strings.Cut(setting, "=")
		switch name {
		case "DEVIN_SESSIONS_DIR", "DEVIN_SESSION_STORE", "CHISEL_SESSION_DB":
			env = append(env, setting)
		default:
			if name != "HOME" && name != "ACP_BACKEND" && !strings.HasPrefix(name, "MAGPIE_") &&
				!strings.HasPrefix(name, "WINDSURF_") && !strings.HasPrefix(name, "DEVIN_") &&
				!strings.HasPrefix(name, "CHISEL_") && !strings.HasSuffix(strings.ToUpper(name), "_PROXY") {
				env = append(env, setting)
			}
		}
	}
	return append(env, "HOME="+home,
		"WINDSURF_CODEIUM_DIR="+filepath.Join(home, ".codeium", "windsurf"), "WINDSURF_IDE_TYPE=devin",
		"WINDSURF_API_SERVER_URL="+endpoint, "WINDSURF_HOST_API_SERVER_URL="+endpoint,
		"DEVIN_WEBAPP_URL="+endpoint, "DEVIN_API_URL="+endpoint,
		"WINDSURF_API_KEY="+key, "DEVIN_API_KEY="+key)
}
