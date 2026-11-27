package desktop

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
)

type enrollment struct {
	code    [sha256.Size]byte
	expires time.Time
	used    atomic.Bool
	reply   []byte
}

func newEnrollment(config PortalConfig) (*enrollment, error) {
	if config.LoginCode == "" {
		return nil, nil
	}
	secret, prefixed := strings.CutPrefix(config.LoginCode, "ott$")
	if _, err := hex.DecodeString(secret); err != nil || !prefixed || len(secret) != 64 ||
		config.LoginCode == config.GatewayKey || secret == config.ClientKey || secret == config.GatewayKey {
		return nil, errors.New("Desktop enrollment needs an independent ott$ code with 64 hexadecimal digits")
	}
	return &enrollment{
		code: sha256.Sum256([]byte(config.LoginCode)), expires: time.Now().Add(10 * time.Minute),
		reply: codec.DesktopRegistered(config.ClientKey, "http://"+config.Address),
	}, nil
}

func (login *enrollment) register(writer http.ResponseWriter, request *http.Request) {
	if request.URL.ForceQuery || request.URL.RawQuery != "" {
		http.NotFound(writer, request)
		return
	}
	for _, header := range []string{"Origin", "Authorization", "X-Api-Key", "Cookie"} {
		if len(request.Header.Values(header)) != 0 {
			connectError(writer, http.StatusForbidden, "permission_denied")
			return
		}
	}
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		connectError(writer, http.StatusMethodNotAllowed, "unimplemented")
		return
	}
	contentTypes, versions := request.Header.Values("Content-Type"), request.Header.Values("Connect-Protocol-Version")
	if len(contentTypes) != 1 || contentTypes[0] != "application/proto" ||
		len(versions) != 1 || versions[0] != "1" || !validEncoding(request.Header, false, false) {
		connectError(writer, http.StatusUnsupportedMediaType, "invalid_argument")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, 256))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			connectError(writer, http.StatusRequestEntityTooLarge, "resource_exhausted")
			return
		}
		connectError(writer, http.StatusBadRequest, "invalid_argument")
		return
	}
	code, err := codec.DesktopRegistrationCode(body)
	if err != nil {
		connectError(writer, http.StatusBadRequest, "invalid_argument")
		return
	}
	digest := sha256.Sum256([]byte(code))
	if subtle.ConstantTimeCompare(digest[:], login.code[:]) != 1 || !time.Now().Before(login.expires) ||
		!login.used.CompareAndSwap(false, true) {
		connectError(writer, http.StatusUnauthorized, "unauthenticated")
		return
	}
	writer.Header().Set("Content-Type", "application/proto")
	_, _ = writer.Write(login.reply)
}

func (portal *Portal) BootstrapWeb(address string) (http.Handler, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil || !loopbackAddress(address) || portal.login == nil || address == portal.address {
		return nil, errors.New("Desktop bootstrap web listener needs a separate numeric loopback address and enrollment")
	}
	localhost := net.JoinHostPort("localhost", port)
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Referrer-Policy", "no-referrer")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		if !localRequest(request, address, localhost) || len(request.Header.Values("Origin")) != 0 {
			connectError(writer, http.StatusForbidden, "permission_denied")
			return
		}
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			connectError(writer, http.StatusMethodNotAllowed, "unimplemented")
			return
		}
		switch request.URL.Path {
		case healthPath:
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, "\"OK\"\n")
		case "/auth/windsurf/continue", "/auth/windsurf/show-auth-code", "/devin/account/login":
			writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(writer, "Magpie Local: open the Desktop command palette, choose “Provide Devin auth token” and paste the one-time local code supplied by the portal operator.\n")
		default:
			http.NotFound(writer, request)
		}
	}), nil
}
