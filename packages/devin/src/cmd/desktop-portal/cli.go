package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	args = withoutExplicitInProcess(args)
	if err := validateCLIArgs(args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	sessions, err := cliSessions(home)
	if err != nil {
		return err
	}
	executable, err := findCLI(home)
	if err != nil {
		return err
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
		CLI: true, CLIModel: cliModel(args),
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

func withoutExplicitInProcess(args []string) []string {
	var forwarded []string
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--":
			return append(forwarded, args[index:]...)
		case "--process-model=in-process":
			continue
		case "--process-model":
			if index+1 < len(args) && args[index+1] == "in-process" {
				index++
				continue
			}
		}
		forwarded = append(forwarded, args[index])
	}
	return forwarded
}

func validateCLIArgs(args []string) error {
	var command string
	var optionValue, possibleAuth bool
	for _, arg := range args {
		if arg == "--" {
			break
		}
		flag, _, attached := strings.Cut(arg, "=")
		switch flag {
		case "--cloud", "--config", "--process-model":
			return fmt.Errorf("%s is managed by the Magpie Devin CLI profile", flag)
		}
		if possibleAuth && (arg == "login" || arg == "logout") {
			return errors.New("the local Devin CLI sign-in is managed by Magpie")
		}
		if command != "" {
			continue
		}
		// Devin can interpret a reserved token as a subcommand even where
		// an option takes a value. An ambiguous token cannot suppress checks.
		switch arg {
		case "cloud", "ssh", "forward", "connect", "worker":
			return fmt.Errorf("%s requires a Devin Cloud session", arg)
		case "setup", "desktop", "update", "uninstall", "acp", "daemon":
			return fmt.Errorf("%s is outside the local Magpie CLI profile", arg)
		case "auth":
			possibleAuth = true
		}
		if strings.HasPrefix(arg, "-") {
			switch flag {
			case "-c", "--continue", "--sandbox", "-h", "--help", "-V", "--version":
				optionValue = false
			default:
				optionValue = !attached
			}
			continue
		}
		if optionValue {
			optionValue = false
			continue
		}
		switch arg {
		case "auth", "mcp", "models", "doctor", "rules", "skills", "plugins",
			"list", "ls", "rm", "version", "migrate", "sandbox", "help":
			command = arg
		}
	}
	return nil
}

func cliModel(args []string) string {
	var model string
	for index, arg := range args {
		if arg == "--" {
			break
		}
		name, value, attached := strings.Cut(arg, "=")
		if name != "--model" {
			continue
		}
		if !attached && index+1 < len(args) && !strings.HasPrefix(args[index+1], "-") {
			value = args[index+1]
		}
		model = value
	}
	return model
}

func findCLI(home string) (string, error) {
	data := filepath.Join(home, ".local", "share")
	for _, directory := range []string{os.Getenv("XDG_DATA_HOME"), data} {
		if !filepath.IsAbs(directory) {
			continue
		}
		path := filepath.Join(directory, "devin", "cli", "_versions", "current", "bin", "devin")
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return path, nil
		}
	}
	path, err := exec.LookPath("devin")
	if err != nil || !filepath.IsAbs(path) {
		return "", errors.New("the standalone Devin CLI is not installed or on PATH")
	}
	return path, nil
}

type cliSessionProfile struct {
	root, database, store string
}

func cliSessions(home string) (cliSessionProfile, error) {
	root, err := cliSessionsRoot(home)
	if err != nil {
		return cliSessionProfile{}, err
	}
	profile := cliSessionProfile{root: root, store: cliSessionStore(home)}
	if database := os.Getenv("CHISEL_SESSION_DB"); database != "" {
		profile.database, err = filepath.Abs(database)
	}
	return profile, err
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

func cliSessionStore(home string) string {
	switch store := os.Getenv("DEVIN_SESSION_STORE"); store {
	case "files", "sqlite":
		return store
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		config = filepath.Join(home, ".config")
	}
	path := filepath.Join(config, "devin", "config.json")
	const limit = 1 << 20
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	var settings struct {
		SessionStore string `json:"session_store"`
	}
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(body) > limit || json.Unmarshal(cliConfigJSON(body), &settings) != nil {
		return ""
	}
	switch settings.SessionStore {
	case "files", "sqlite":
		return settings.SessionStore
	}
	return ""
}

// Standalone Devin accepts comments and trailing commas in its user config.
func cliConfigJSON(body []byte) []byte {
	body = bytes.TrimPrefix(body, []byte{0xef, 0xbb, 0xbf})
	out := body[:0]
	quoted := false
	comma := -1
	for i := 0; i < len(body); i++ {
		c := body[i]
		if quoted {
			out = append(out, c)
			if c == '\\' && i+1 < len(body) {
				i++
				out = append(out, body[i])
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '/' && i+1 < len(body) {
			switch body[i+1] {
			case '/':
				end := bytes.IndexAny(body[i+2:], "\r\n")
				if end < 0 {
					return out
				}
				i += end + 1
				out = append(out, ' ')
				continue
			case '*':
				end := bytes.Index(body[i+2:], []byte("*/"))
				if end < 0 {
					return nil
				}
				i += end + 3
				out = append(out, ' ')
				continue
			}
		}
		switch c {
		case ' ', '\r', '\n', '\t':
		case ',':
			comma = len(out)
		case '}', ']':
			if comma >= 0 {
				out[comma] = ' '
			}
			comma = -1
		default:
			comma = -1
			quoted = c == '"'
		}
		out = append(out, c)
	}
	return out
}

func prepareCLIProfile(profile, root string, sessions cliSessionProfile, endpoint, key string) (string, []string, error) {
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
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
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
		"DEVIN_SESSIONS_DIR=" + sessions.root,
		"WINDSURF_API_SERVER_URL=" + endpoint,
		"WINDSURF_API_KEY=" + key,
	}
	if sessions.store != "" {
		env = append(env, "DEVIN_SESSION_STORE="+sessions.store)
	}
	if sessions.database != "" {
		env = append(env, "CHISEL_SESSION_DB="+sessions.database)
	}
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		name = strings.ToUpper(name)
		if name == "HOME" || name == "TMPDIR" || name == "MAGPIE_GATEWAY_KEY" ||
			name == "MAGPIE_DEVIN_DESKTOP_KEY" || name == "MAGPIE_DEVIN_DESKTOP_LOGIN_CODE" ||
			strings.HasPrefix(name, "XDG_") || strings.HasPrefix(name, "DEVIN_") ||
			strings.HasPrefix(name, "WINDSURF_") || strings.HasPrefix(name, "CHISEL_") || strings.HasSuffix(name, "_PROXY") {
			continue
		}
		env = append(env, variable)
	}
	return config, env, nil
}
