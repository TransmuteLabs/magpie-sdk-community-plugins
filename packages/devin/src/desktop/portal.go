package desktop

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
)

type desktopAccountCatalogKey struct{}
type stockCLICatalogKey struct{}

const (
	CLIAgentGatewayPath  = "/agent/devin-native"
	nativePrefix         = "/_route/api_server"
	healthPath           = "/api/healthz"
	pingPath             = "/exa.api_server_pb.ApiServerService/Ping"
	statusPath           = "/exa.api_server_pb.ApiServerService/GetStatus"
	profilePath          = "/exa.seat_management_pb.SeatManagementService/GetProfileData"
	trajectoryEventsPath = "/exa.api_server_pb.ApiServerService/RecordTrajectorySegmentEvents"
	analyticsEventsPath  = "/exa.product_analytics_pb.ProductAnalyticsService/BatchRecordAnalyticsEvents"
	maxUnaryBody         = 1 << 20
	maxStreamBody        = (16 << 20) + 5
)

type PortalConfig struct {
	Address        string
	Origin         string
	GatewayURL     string
	ClientKey      string
	GatewayKey     string
	LoginCode      string
	AccountCatalog bool
	CLI            bool
	CLIModel       string
}

type Portal struct {
	address        string
	localhost      string
	origin         string
	accountCatalog bool
	cli            bool
	cliModel       string
	stockCLI       bool
	key            [sha256.Size]byte
	nativeKey      [sha256.Size]byte
	native         *httputil.ReverseProxy
	login          *enrollment
}

func NewPortal(config PortalConfig) (*Portal, error) {
	backend, err := url.Parse(config.GatewayURL)
	if err != nil || !loopbackAddress(config.Address) || backend.Scheme != "http" ||
		!loopbackAddress(backend.Host) || backend.Host == config.Address || !validPortalBackend(backend, config.CLI) {
		return nil, errors.New("Desktop portal needs distinct numeric loopback listener and Magpie gateway addresses")
	}
	if !validPortalKey(config.ClientKey) || len(config.ClientKey) < 24 ||
		strings.HasPrefix(config.ClientKey, "devin-session-token$") || strings.HasPrefix(config.ClientKey, "ott$") ||
		!validPortalKey(config.GatewayKey) || config.ClientKey == config.GatewayKey {
		return nil, errors.New("Desktop portal needs separate local and Magpie keys")
	}
	login, err := newEnrollment(config)
	if err != nil {
		return nil, err
	}
	if config.Origin != "" {
		origin, err := url.Parse(config.Origin)
		if err != nil || !bareOrigin(origin) || origin.Host == "" ||
			(origin.Scheme != "http" && origin.Scheme != "https" && origin.Scheme != "vscode-file") {
			return nil, errors.New("Desktop portal needs an exact client origin")
		}
	}
	stockCLI := config.CLI && backend.Path == CLIAgentGatewayPath
	native := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(backend)
			request.Out.Header = make(http.Header)
			for _, name := range []string{"Content-Type", "Content-Encoding", "Connect-Protocol-Version",
				"Connect-Content-Encoding", "Connect-Accept-Encoding", "Connect-Timeout-Ms"} {
				for _, value := range request.In.Header.Values(name) {
					request.Out.Header.Add(name, value)
				}
			}
			request.Out.Header.Set("Authorization", "Bearer "+config.GatewayKey)
		},
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			ResponseHeaderTimeout: 2 * time.Minute,
			DisableCompression:    true,
			IdleConnTimeout:       30 * time.Second,
		},
		ModifyResponse: func(response *http.Response) error {
			if response.StatusCode < 200 || response.StatusCode >= 300 && response.StatusCode < 400 {
				return errors.New("unexpected Magpie gateway response")
			}
			for _, name := range []string{"Set-Cookie", "Location", "Access-Control-Allow-Origin",
				"Access-Control-Allow-Credentials", "Cache-Control", "Referrer-Policy"} {
				response.Header.Del(name)
			}
			if response.StatusCode < 300 && response.Request.Context().Value(desktopAccountCatalogKey{}) == true {
				return desktopAccountCatalogResponse(response)
			}
			if response.StatusCode < 300 && response.Request.Context().Value(stockCLICatalogKey{}) == true {
				return orderStockCLIResponse(response, config.CLIModel)
			}
			return nil
		},
		ErrorHandler: func(writer http.ResponseWriter, _ *http.Request, _ error) {
			connectError(writer, http.StatusBadGateway, "unavailable")
		},
	}
	_, port, _ := net.SplitHostPort(config.Address)
	return &Portal{
		address: config.Address, localhost: net.JoinHostPort("localhost", port),
		origin: config.Origin, cli: config.CLI, cliModel: config.CLIModel, key: sha256.Sum256([]byte(config.ClientKey)),
		accountCatalog: config.AccountCatalog, stockCLI: stockCLI,
		nativeKey: sha256.Sum256([]byte("Basic " + config.ClientKey + "-" + config.ClientKey)),
		native:    native,
		login:     login,
	}, nil
}

func loopbackAddress(value string) bool {
	address, err := netip.ParseAddrPort(value)
	return err == nil && address.Port() != 0 && address.Addr().Zone() == "" && address.Addr().IsLoopback()
}

func validPortalBackend(value *url.URL, cli bool) bool {
	if cli && value.Path == CLIAgentGatewayPath && value.RawPath == "" {
		copy := *value
		copy.Path = ""
		return bareOrigin(&copy)
	}
	return value.RawPath == "" && bareOrigin(value)
}

func (portal *Portal) CloseIdleConnections() {
	portal.native.Transport.(*http.Transport).CloseIdleConnections()
}

func bareOrigin(value *url.URL) bool {
	return value.User == nil && value.Path == "" && value.Opaque == "" &&
		!value.ForceQuery && value.RawQuery == "" && value.Fragment == ""
}

func validPortalKey(value string) bool {
	return value != "" && len(value) <= 256 && utf8.ValidString(value) &&
		!strings.ContainsFunc(value, func(char rune) bool { return unicode.IsSpace(char) || unicode.IsControl(char) })
}

func (portal *Portal) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	if !localRequest(request, portal.address, portal.localhost) {
		connectError(writer, http.StatusForbidden, "permission_denied")
		return
	}
	path := strings.TrimPrefix(request.URL.Path, nativePrefix)
	if path == codec.DesktopRegisterPath {
		if portal.login == nil {
			http.NotFound(writer, request)
			return
		}
		portal.login.register(writer, request)
		return
	}
	origins := request.Header.Values("Origin")
	if len(origins) > 0 {
		if len(origins) != 1 || portal.origin == "" || origins[0] != portal.origin {
			connectError(writer, http.StatusForbidden, "permission_denied")
			return
		}
		writer.Header().Set("Access-Control-Allow-Origin", portal.origin)
		writer.Header().Add("Vary", "Origin")
	}
	status, streaming := path == codec.UserStatus.Path(), path == codec.Path
	ping := path == pingPath
	localUnary := status || path == codec.TeamSettings.Path() || path == statusPath || path == profilePath ||
		portal.cli && (path == trajectoryEventsPath || path == analyticsEventsPath)
	if request.URL.Path != healthPath && !ping && !localUnary && !streaming && !desktopCatalog(path) ||
		request.URL.RawQuery != "" || request.URL.ForceQuery {
		http.NotFound(writer, request)
		return
	}
	if request.URL.Path == healthPath {
		if request.Method != http.MethodGet {
			writer.Header().Set("Allow", http.MethodGet)
			connectError(writer, http.StatusMethodNotAllowed, "unimplemented")
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, "\"OK\"\n")
		return
	}
	if request.Method == http.MethodOptions && len(origins) == 1 {
		writer.Header().Set("Access-Control-Allow-Methods", "POST")
		writer.Header().Set("Access-Control-Allow-Headers", "X-Api-Key, Authorization, Content-Type, "+
			"Connect-Protocol-Version, Connect-Timeout-Ms, Connect-Content-Encoding, Connect-Accept-Encoding")
		writer.WriteHeader(http.StatusNoContent)
		return
	}
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		connectError(writer, http.StatusMethodNotAllowed, "unimplemented")
		return
	}
	limit, expected := int64(maxUnaryBody), "application/proto"
	if streaming {
		limit, expected = maxStreamBody, "application/connect+proto"
	} else if ping {
		limit = 0
	}
	contentType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	contentTypes := request.Header.Values("Content-Type")
	versions := request.Header.Values("Connect-Protocol-Version")
	unaryGzip := !streaming && strings.EqualFold(request.Header.Get("Content-Encoding"), "gzip")
	typed := err == nil && len(contentTypes) == 1 && contentType == expected &&
		len(versions) == 1 && versions[0] == "1"
	legacyPing := ping && len(contentTypes) == 0 && len(versions) == 0
	if !typed && !legacyPing || ping && unaryGzip || !validEncoding(request.Header, streaming, unaryGzip) {
		connectError(writer, http.StatusUnsupportedMediaType, "invalid_argument")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			connectError(writer, http.StatusRequestEntityTooLarge, "resource_exhausted")
		} else {
			connectError(writer, http.StatusBadRequest, "invalid_argument")
		}
		return
	}
	if ping {
		writer.Header().Set("Content-Type", expected)
		writer.WriteHeader(http.StatusOK)
		return
	}
	if unaryGzip {
		body, err = desktopUnaryGzip(body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				connectError(writer, http.StatusRequestEntityTooLarge, "resource_exhausted")
			} else {
				connectError(writer, http.StatusBadRequest, "invalid_argument")
			}
			return
		}
	}
	var credential string
	switch path {
	case codec.CliModelsSitePath, codec.CommandModelsSitePath, codec.CascadeModelsSitePath:
	case profilePath:
		credential, err = codec.DesktopProfileKey(body)
	case analyticsEventsPath:
		credential, err = codec.DesktopAnalyticsKey(body)
	default:
		if streaming && len(body) > 0 && body[0] == 1 &&
			!strings.EqualFold(request.Header.Get("Connect-Content-Encoding"), "gzip") {
			connectError(writer, http.StatusBadRequest, "invalid_argument")
			return
		}
		credential, body, err = codec.DesktopRequest(body, streaming)
	}
	if err != nil {
		connectError(writer, http.StatusBadRequest, "invalid_argument")
		return
	}
	if !portal.authorized(request.Header, credential) {
		connectError(writer, http.StatusUnauthorized, "unauthenticated")
		return
	}
	// Only the directly enrolled Desktop needs an account catalog. The CLI and
	// the registry child discover their models through the ordinary catalog RPCs.
	accountCatalog := status && portal.accountCatalog
	if localUnary && !accountCatalog {
		writer.Header().Set("Content-Type", expected)
		if status {
			_, _ = writer.Write(codec.DesktopLocalUserStatus())
		} else {
			writer.WriteHeader(http.StatusOK)
		}
		return
	}
	if streaming && portal.cli {
		body, err = codec.RouteCLICompaction(body, portal.cliModel)
		if err == nil {
			body, err = codec.ProjectCLIHistory(body)
		}
		if err != nil {
			connectError(writer, http.StatusBadRequest, "invalid_argument")
			return
		}
	}
	native := request.Clone(request.Context())
	if portal.stockCLI && desktopCatalog(path) && path != codec.ModelStatusesPath {
		native = native.WithContext(context.WithValue(native.Context(), stockCLICatalogKey{}, true))
	}
	if unaryGzip {
		native.Header.Del("Content-Encoding")
	}
	if accountCatalog {
		native = native.WithContext(context.WithValue(native.Context(), desktopAccountCatalogKey{}, true))
		path, body = codec.CascadeModelsPath, nil
	} else if streaming {
		path = codec.DesktopChatPath
		native.Header.Del("Connect-Content-Encoding")
	}
	native.URL.Path = path
	native.RequestURI = path
	native.Body = io.NopCloser(bytes.NewReader(body))
	native.ContentLength = int64(len(body))
	native.GetBody = nil
	native.TransferEncoding = nil
	native.Trailer = nil
	portal.native.ServeHTTP(writer, native)
}

func desktopAccountCatalogResponse(response *http.Response) error {
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || mediaType != "application/proto" ||
		len(response.Header.Values("Content-Type")) != 1 || !validEncoding(response.Header, false, false) {
		return errors.New("expected an uncompressed native model catalog")
	}
	const maxCatalog = 16 << 20
	models, err := io.ReadAll(io.LimitReader(response.Body, maxCatalog+1))
	if err != nil || len(models) > maxCatalog {
		return errors.New("could not read bounded native model catalog")
	}
	status, err := codec.DesktopLocalUserStatusWithModels(models)
	if err != nil || len(status) > maxCatalog {
		return errors.New("could not encode bounded Desktop account catalog")
	}
	if err := response.Body.Close(); err != nil {
		return err
	}
	response.Body = io.NopCloser(bytes.NewReader(status))
	response.ContentLength = int64(len(status))
	response.Header.Set("Content-Length", strconv.Itoa(len(status)))
	return nil
}

func localRequest(request *http.Request, address, localhost string) bool {
	return loopbackAddress(request.RemoteAddr) && (request.Host == address || request.Host == localhost) &&
		!request.URL.IsAbs() && request.URL.RawPath == "" && !hasForwardingHeaders(request.Header)
}

func desktopCatalog(path string) bool {
	switch path {
	case codec.CliModelsPath, codec.CommandModelsPath, codec.CascadeModelsPath, codec.CliModelsSitePath,
		codec.CommandModelsSitePath, codec.CascadeModelsSitePath, codec.ModelStatusesPath:
		return true
	}
	return false
}

func hasForwardingHeaders(headers http.Header) bool {
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
		"X-Real-IP", "CF-Connecting-IP", "Upgrade"} {
		if len(headers.Values(name)) > 0 {
			return true
		}
	}
	return false
}

func validEncoding(headers http.Header, streaming, unaryGzip bool) bool {
	for _, name := range []string{"Content-Encoding", "Connect-Content-Encoding"} {
		values := headers.Values(name)
		if len(values) > 1 {
			return false
		}
		if len(values) == 1 && values[0] != "" && !strings.EqualFold(values[0], "identity") &&
			!(name == "Content-Encoding" && unaryGzip) &&
			!(name == "Connect-Content-Encoding" && streaming && strings.EqualFold(values[0], "gzip")) {
			return false
		}
	}
	return true
}

func desktopUnaryGzip(body []byte) ([]byte, error) {
	source := bytes.NewReader(body)
	reader, err := gzip.NewReader(source)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	reader.Multistream(false)
	decoded, err := io.ReadAll(io.LimitReader(reader, maxUnaryBody+1))
	if len(decoded) > maxUnaryBody {
		return nil, &http.MaxBytesError{Limit: maxUnaryBody}
	}
	if err != nil || source.Len() != 0 {
		return nil, errors.New("invalid Desktop unary gzip")
	}
	return decoded, nil
}

func (portal *Portal) authorized(headers http.Header, metadata string) bool {
	authorization, apiKey := headers.Values("Authorization"), headers.Values("X-Api-Key")
	if len(authorization) > 1 || len(apiKey) > 1 {
		return false
	}
	keys := []string{}
	if metadata != "" {
		keys = append(keys, metadata)
	}
	if len(apiKey) == 1 {
		keys = append(keys, apiKey[0])
	}
	if len(authorization) == 1 {
		value, found := strings.CutPrefix(authorization[0], "Bearer ")
		if found {
			keys = append(keys, value)
		} else {
			digest := sha256.Sum256([]byte(authorization[0]))
			if subtle.ConstantTimeCompare(digest[:], portal.nativeKey[:]) != 1 {
				return false
			}
		}
	}
	for _, value := range keys {
		if !validPortalKey(value) {
			return false
		}
		digest := sha256.Sum256([]byte(value))
		if subtle.ConstantTimeCompare(digest[:], portal.key[:]) != 1 {
			return false
		}
	}
	return len(keys) != 0 || len(authorization) == 1
}

func connectError(writer http.ResponseWriter, status int, code string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = io.WriteString(writer, `{"code":"`+code+`"}`+"\n")
}
