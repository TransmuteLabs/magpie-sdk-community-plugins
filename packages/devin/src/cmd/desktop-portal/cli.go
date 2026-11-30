package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/desktop"
)

func runCLIMain(args []string) {
	// The terminal delivers Ctrl-C to Devin as well. Keep the portal alive
	// for Devin's own turn-cancel handling.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if err := runCLI(ctx, args); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			os.Exit(exit.ExitCode())
		}
		log.Fatal(err)
	}
}

func runCLI(ctx context.Context, args []string) error {
	gatewayURL := os.Getenv("WINDSURF_API_SERVER_URL")
	gatewayKey := os.Getenv("DEVIN_API_KEY")
	if gatewayURL == "" || gatewayKey == "" {
		return errors.New("connect Devin CLI in Magpie before opening its local profile")
	}
	gateway, err := url.Parse(gatewayURL)
	if err != nil {
		return errors.New("Devin CLI requires a local Magpie gateway")
	}
	if gateway.Hostname() == "localhost" {
		gateway.Host = net.JoinHostPort("127.0.0.1", gateway.Port())
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--cloud", "--config", "--process-model":
			return fmt.Errorf("%s is managed by the Magpie Devin CLI profile", flag)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	sessions, err := cliSessionsRoot(home)
	if err != nil {
		return err
	}
	executable := filepath.Join(home, ".local", "share", "devin", "cli", "_versions", "current", "bin", "devin")
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return errors.New("the standalone Devin CLI is missing from its standard installation directory")
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	clientKey := rand.Text()
	address := listener.Addr().String()
	portal, err := desktop.NewPortal(desktop.PortalConfig{
		Address: address, GatewayURL: gateway.String(), GatewayKey: gatewayKey, ClientKey: clientKey,
	})
	if err != nil {
		return err
	}

	root, err := os.MkdirTemp("", "magpie-devin-cli-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	profile := filepath.Join(home, ".local", "share", "magpie", "devin-cli")
	endpoint := "http://" + address
	config, env, err := prepareCLIProfile(profile, root, sessions, endpoint, clientKey)
	if err != nil {
		return err
	}

	server := portalServer(address, portal)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	defer func() {
		_ = server.Close()
		<-done
	}()

	command := exec.CommandContext(ctx, executable, append([]string{
		"--config", config, "--process-model", "in-process",
	}, args...)...)
	command.Env = env
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 5 * time.Second
	return command.Run()
}

func cliSessionsRoot(home string) (string, error) {
	if directory := os.Getenv("DEVIN_SESSIONS_DIR"); directory != "" {
		return filepath.Abs(directory)
	}
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		data = filepath.Join(home, ".local", "share")
	}
	// The standalone client appends "cli" to this directory. Point only
	// its session store at the existing home, keeping credentials private.
	return filepath.Join(data, "devin"), nil
}

func prepareCLIProfile(profile, root, sessions, endpoint, key string) (string, []string, error) {
	if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
		return "", nil, err
	}
	directories := []string{
		profile, filepath.Join(profile, "home"), filepath.Join(profile, "config"),
		filepath.Join(profile, "cache"), filepath.Join(profile, "state"), filepath.Join(profile, "cli"),
		filepath.Join(root, "devin"), filepath.Join(root, "tmp"),
	}
	for _, dir := range directories {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			return "", nil, errors.New("Devin CLI requires private profile directories")
		}
	}
	data := filepath.Join(root, "devin")
	if err := os.Symlink(filepath.Join(profile, "cli"), filepath.Join(data, "cli")); err != nil {
		return "", nil, err
	}
	endpointValue := strconv.Quote(endpoint)
	credential := "windsurf_api_key = " + strconv.Quote(key) + "\n" +
		"api_server_url = " + endpointValue + "\n" +
		"devin_webapp_host = " + endpointValue + "\n" +
		"devin_api_url = " + endpointValue + "\n"
	if err := os.WriteFile(filepath.Join(data, "credentials.toml"), []byte(credential), 0o600); err != nil {
		return "", nil, err
	}

	config := filepath.Join(profile, "config", "config.json")
	info, err := os.Lstat(config)
	if errors.Is(err, os.ErrNotExist) {
		file, createErr := os.CreateTemp(filepath.Dir(config), ".config-")
		if createErr != nil {
			return "", nil, createErr
		}
		defer os.Remove(file.Name())
		_, writeErr := file.WriteString("{}\n")
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return "", nil, err
		}
		if err := os.Link(file.Name(), config); err != nil && !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
		info, err = os.Lstat(config)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return "", nil, errors.New("Devin CLI requires a private configuration file")
	}
	env := []string{
		"HOME=" + filepath.Join(profile, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(profile, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(profile, "cache"),
		"XDG_STATE_HOME=" + filepath.Join(profile, "state"),
		"XDG_DATA_HOME=" + root,
		"XDG_RUNTIME_DIR=" + filepath.Join(root, "tmp"),
		"TMPDIR=" + filepath.Join(root, "tmp"),
		"DEVIN_SESSIONS_DIR=" + sessions,
		"WINDSURF_API_SERVER_URL=" + endpoint,
		"WINDSURF_API_KEY=" + key,
	}
	switch store := os.Getenv("DEVIN_SESSION_STORE"); store {
	case "files", "sqlite":
		env = append(env, "DEVIN_SESSION_STORE="+store)
	}
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		name = strings.ToUpper(name)
		if name == "HOME" || name == "TMPDIR" || name == "MAGPIE_GATEWAY_KEY" ||
			name == "MAGPIE_DEVIN_DESKTOP_KEY" || name == "MAGPIE_DEVIN_DESKTOP_LOGIN_CODE" ||
			strings.HasPrefix(name, "XDG_") || strings.HasPrefix(name, "DEVIN_") ||
			strings.HasPrefix(name, "WINDSURF_") || strings.HasSuffix(name, "_PROXY") {
			continue
		}
		env = append(env, variable)
	}
	return config, env, nil
}
