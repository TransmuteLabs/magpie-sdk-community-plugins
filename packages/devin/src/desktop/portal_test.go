package desktop

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
)

const (
	testOrigin = "vscode-file://vscode-app"
	clientKey  = "local-desktop-credential-for-tests"
	gatewayKey = "scoped-magpie-credential-for-tests"
)

func TestDesktopPortalPing(t *testing.T) {
	const route = "/exa.api_server_pb.ApiServerService/Ping"
	var calls atomic.Int32
	_, frontend := testPortal(t, func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(writer, "unexpected native call", http.StatusInternalServerError)
	})
	for _, test := range []struct {
		name   string
		path   string
		body   []byte
		change func(*http.Request)
		want   int
	}{
		{"connect", route, nil, func(request *http.Request) {
			request.Header.Set("Accept-Encoding", "gzip")
		}, http.StatusOK},
		{"legacy", route, nil, func(request *http.Request) {
			request.Header.Del("Content-Type")
			request.Header.Del("Connect-Protocol-Version")
		}, http.StatusOK},
		{"prefixed", nativePrefix + route, nil, nil, http.StatusOK},
		{"nonempty", route, []byte{0x08, 0x01}, nil, http.StatusRequestEntityTooLarge},
		{"missing_version", route, nil, func(request *http.Request) {
			request.Header.Del("Connect-Protocol-Version")
		}, http.StatusUnsupportedMediaType},
		{"wrong_media", route, nil, func(request *http.Request) {
			request.Header.Set("Content-Type", "application/connect+proto")
		}, http.StatusUnsupportedMediaType},
		{"encoded_request", route, nil, func(request *http.Request) {
			request.Header.Set("Content-Encoding", "gzip")
		}, http.StatusUnsupportedMediaType},
		{"wrong_method", route, nil, func(request *http.Request) {
			request.Method = http.MethodGet
		}, http.StatusMethodNotAllowed},
		{"wrong_origin", route, nil, func(request *http.Request) {
			request.Header.Set("Origin", "https://untrusted.invalid")
		}, http.StatusForbidden},
		{"forwarded", route, nil, func(request *http.Request) {
			request.Header.Set("X-Forwarded-For", "127.0.0.1")
		}, http.StatusForbidden},
		{"query", route + "?probe=1", nil, nil, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := portalRequest(t, t.Context(), frontend.URL+test.path, test.body, false)
			if test.change != nil {
				test.change(request)
			}
			response, err := frontend.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			payload, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != test.want {
				t.Fatalf("Ping: status=%d want=%d read=%v", response.StatusCode, test.want, err)
			}
			if test.want == http.StatusOK && (len(payload) != 0 ||
				response.Header.Get("Content-Type") != "application/proto" ||
				response.Header.Get("Cache-Control") != "no-store") {
				t.Fatalf("Ping: want empty uncached unary protobuf, got %d bytes and headers %v",
					len(payload), response.Header)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("liveness probe reached Magpie %d times", calls.Load())
	}
}

func TestDesktopPortalStatusNeverEnablesCloud(t *testing.T) {
	var calls atomic.Int32
	_, frontend := testPortal(t, func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(writer, "unexpected native call", http.StatusInternalServerError)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, port, err := net.SplitHostPort(frontend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	request := portalRequest(t, ctx, frontend.URL+nativePrefix+codec.UserStatus.Path(),
		metadataMessage(clientKey), false)
	request.Host = net.JoinHostPort("localhost", port)
	request.Header.Set("Origin", testOrigin)
	response, err := frontend.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	const expected = "0a3310011a0c4d6167706965204c6f63616c6a120a10120c4d6167706965204c6f63616c5801a2020c6d61677069652d6c6f63616c1210120c4d6167706965204c6f63616c5801"
	if err != nil || response.StatusCode != http.StatusOK || hex.EncodeToString(payload) != expected ||
		response.Header.Get("Access-Control-Allow-Origin") != testOrigin ||
		response.Header.Get("Cache-Control") != "no-store" || calls.Load() != 0 {
		t.Fatalf("local user status was not served locally: status=%d protobuf=%x native calls=%d read=%v",
			response.StatusCode, payload, calls.Load(), err)
	}
}

func TestDesktopPortalNativeAuthorizationAndUnaryGzip(t *testing.T) {
	var calls atomic.Int32
	_, frontend := testPortal(t, func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(request.Body)
		if err != nil || len(body) != 0 || request.URL.Path != codec.CommandModelsPath ||
			request.Header.Get("Content-Encoding") != "" ||
			request.Header.Get("Authorization") != "Bearer "+gatewayKey {
			http.Error(writer, "unexpected native catalog request", http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusOK)
	})
	compressed := func(input []byte) []byte {
		t.Helper()
		var output bytes.Buffer
		writer := gzip.NewWriter(&output)
		if _, err := writer.Write(input); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return output.Bytes()
	}
	nativeAuth := "Basic " + clientKey + "-" + clientKey
	nativeBody := compressed(metadataMessage(clientKey))
	profileBody := func(key string) []byte {
		return append(binary.AppendUvarint([]byte{0x0a}, uint64(len(key))), key...)
	}
	const localStatus = "/exa.api_server_pb.ApiServerService/GetStatus"
	const localProfile = "/exa.seat_management_pb.SeatManagementService/GetProfileData"
	for _, test := range []struct {
		name, path, authorization, encoding string
		body                                []byte
		want                                int
	}{
		{"native user status", codec.UserStatus.Path(), nativeAuth, "", metadataMessage(clientKey), http.StatusOK},
		{"native gzip catalog", codec.CommandModelsPath, nativeAuth, "gzip", nativeBody, http.StatusOK},
		{"local status", nativePrefix + localStatus, nativeAuth, "gzip", nativeBody, http.StatusOK},
		{"local status wrong key", localStatus, "", "gzip", compressed(metadataMessage(gatewayKey)), http.StatusUnauthorized},
		{"local profile", localProfile, nativeAuth, "", profileBody(clientKey), http.StatusOK},
		{"local profile body key", nativePrefix + localProfile, "", "", profileBody(clientKey), http.StatusOK},
		{"local profile wrong key", localProfile, nativeAuth, "", profileBody(gatewayKey), http.StatusUnauthorized},
		{"local profile missing key", localProfile, nativeAuth, "", nil, http.StatusBadRequest},
		{"local profile repeated key", localProfile, nativeAuth, "", append(profileBody(clientKey), profileBody(clientKey)...), http.StatusBadRequest},
		{"mismatched native key", codec.UserStatus.Path(), "Basic " + clientKey + "-" + gatewayKey, "", metadataMessage(clientKey), http.StatusUnauthorized},
		{"mismatched metadata", codec.UserStatus.Path(), nativeAuth, "", metadataMessage(gatewayKey), http.StatusUnauthorized},
		{"malformed gzip", codec.CommandModelsPath, nativeAuth, "gzip", nativeBody[:len(nativeBody)-1], http.StatusBadRequest},
		{"concatenated gzip", codec.CommandModelsPath, nativeAuth, "gzip", append(bytes.Clone(nativeBody), nativeBody...), http.StatusBadRequest},
		{"gzip expansion", codec.CommandModelsPath, nativeAuth, "gzip", compressed(make([]byte, maxUnaryBody+1)), http.StatusRequestEntityTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := portalRequest(t, t.Context(), frontend.URL+test.path, test.body, false)
			if test.authorization != "" {
				request.Header.Set("Authorization", test.authorization)
			}
			if test.encoding != "" {
				request.Header.Set("Content-Encoding", test.encoding)
			}
			response, err := frontend.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.want {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.want)
			}
			if test.want == http.StatusOK &&
				(request.URL.Path == localProfile || request.URL.Path == nativePrefix+localProfile ||
					request.URL.Path == nativePrefix+localStatus) {
				payload, err := io.ReadAll(response.Body)
				if err != nil || len(payload) != 0 ||
					response.Header.Get("Content-Type") != "application/proto" ||
					response.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("want empty uncached unary protobuf, got %d bytes, read error %v", len(payload), err)
				}
			}
		})
	}
	if calls.Load() != 1 {
		t.Fatalf("catalog dispatches = %d, want 1", calls.Load())
	}
}

func TestDesktopPortalUsesNoRemoteTeamSettings(t *testing.T) {
	var calls atomic.Int32
	_, frontend := testPortal(t, func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(writer, "unexpected vendor-bound request", http.StatusInternalServerError)
	})
	const jwtPath = "/exa.auth_pb.AuthService/GetUserJwt"
	for _, test := range []struct {
		name, path, key string
		want            int
	}{
		{"empty local team settings", codec.TeamSettings.Path(), clientKey, http.StatusOK},
		{"wrong local key", codec.TeamSettings.Path(), gatewayKey, http.StatusUnauthorized},
		{"vendor JWT refused", jwtPath, clientKey, http.StatusNotFound},
		{"remote managed plugins refused", codec.ManagedPlugins.Path(), clientKey, http.StatusNotFound},
		{"managed download refused", codec.ManagedPluginBundle.Path(), clientKey, http.StatusNotFound},
		{"model assignment refused", codec.ModelAssignment.Path(), clientKey, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := portalRequest(t, t.Context(), frontend.URL+test.path, metadataMessage(test.key), false)
			request.Header.Set("Authorization", "Basic "+test.key+"-"+test.key)
			response, err := frontend.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.want {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.want)
			}
			if test.want == http.StatusOK {
				payload, err := io.ReadAll(response.Body)
				if err != nil || len(payload) != 0 || response.Header.Get("Content-Type") != "application/proto" {
					t.Fatalf("local account settings are not an empty protobuf: bytes=%d, read=%v", len(payload), err)
				}
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("account requests crossed the local portal: %d", calls.Load())
	}
}

func TestDesktopPortalStreamsOnlyToConfiguredMagpie(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	consumed := make(chan struct{})
	body := framedMetadata(clientKey)
	_, frontend := testPortal(t, func(writer http.ResponseWriter, request *http.Request) {
		for _, name := range []string{"X-Api-Key", "Cookie", "Origin", "Forwarded", "X-Forwarded-For"} {
			if request.Header.Get(name) != "" {
				t.Errorf("client header reached Magpie: %s", name)
			}
		}
		actual, err := io.ReadAll(request.Body)
		if request.Method != http.MethodPost || request.RequestURI != codec.DesktopChatPath ||
			request.Header.Get("Authorization") != "Bearer "+gatewayKey ||
			request.Header.Get("Content-Type") != "application/connect+proto" ||
			err != nil || !bytes.Equal(actual, []byte{0, 0, 0, 0, 0}) {
			t.Error("portal forwarded client metadata or changed framing, route or gateway authority")
		}
		writer.Header().Set("Content-Type", "application/connect+proto")
		writer.Header().Set("Content-Encoding", "identity")
		writer.Header().Set("Set-Cookie", "credential=private")
		_, _ = io.WriteString(writer, "first\n")
		writer.(http.Flusher).Flush()
		select {
		case <-consumed:
			_, _ = io.WriteString(writer, "second\n")
		case <-ctx.Done():
		}
	})
	request := portalRequest(t, ctx, frontend.URL+nativePrefix+codec.Path, body, true)
	request.Header.Set("X-Api-Key", clientKey)
	request.Header.Set("Origin", testOrigin)
	request.Header.Set("Cookie", "credential=client")
	response, err := frontend.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	first, err := reader.ReadString('\n')
	close(consumed)
	second, last := reader.ReadString('\n')
	if first != "first\n" || second != "second\n" || err != nil || last != nil ||
		response.StatusCode != http.StatusOK || response.Header.Get("Set-Cookie") != "" ||
		response.Header.Get("Access-Control-Allow-Origin") != testOrigin {
		t.Fatalf("portal buffered the native stream or forwarded private headers: %d %q %q %v %v",
			response.StatusCode, first, second, err, last)
	}
	_, redirectFrontend := testPortal(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Location", "https://should-not-be-contacted.invalid")
		writer.WriteHeader(http.StatusTemporaryRedirect)
	})
	request = portalRequest(t, ctx, redirectFrontend.URL+codec.CascadeModelsPath, metadataMessage(clientKey), false)
	response, err = redirectFrontend.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadGateway || response.Header.Get("Location") != "" {
		t.Fatalf("portal did not refuse the redirect: %d", response.StatusCode)
	}
}

func TestDesktopPortalRejectsCloudAndForeignAuthority(t *testing.T) {
	var calls atomic.Int32
	_, frontend := testPortal(t, func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusOK)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, test := range []struct {
		name string
		path string
		edit func(*http.Request)
		want int
	}{
		{name: "health", path: healthPath, edit: func(req *http.Request) { req.Method = http.MethodGet }, want: 200},
		{name: "missing key", path: codec.CascadeModelsPath, want: 401},
		{name: "wrong key", path: codec.CascadeModelsPath, edit: setPortalKey(gatewayKey), want: 401},
		{name: "cloud socket", path: "/api/acp/live", edit: setPortalKey(clientKey), want: 404},
		{name: "cloud session", path: "/v1/sessions", edit: setPortalKey(clientKey), want: 404},
		{name: "cloud token", path: nativePrefix + "/exa.seat_management_pb.SeatManagementService/GetSelfDevinSessionToken",
			edit: setPortalKey(clientKey), want: 404},
		{name: "arbitrary service", path: nativePrefix + "/v1/chat/completions", edit: setPortalKey(clientKey), want: 404},
		{name: "query", path: codec.CascadeModelsPath + "?url=fixture", edit: setPortalKey(clientKey), want: 404},
		{name: "foreign Host", path: healthPath, edit: func(req *http.Request) { req.Host = "foreign.invalid" }, want: 403},
		{name: "foreign Origin", path: healthPath, edit: func(req *http.Request) {
			req.Header.Set("Origin", "null")
		}, want: 403},
		{name: "proxy authority", path: codec.CascadeModelsPath, edit: func(req *http.Request) {
			req.Header.Set("X-Forwarded-For", "127.0.0.1")
		}, want: 403},
		{name: "duplicate key", path: codec.CascadeModelsPath, edit: func(req *http.Request) {
			req.Header.Add("X-Api-Key", clientKey)
			req.Header.Add("X-Api-Key", clientKey)
		}, want: 401},
		{name: "conflicting headers", path: codec.CascadeModelsPath, edit: func(req *http.Request) {
			req.Header.Set("X-Api-Key", clientKey)
			req.Header.Set("Authorization", "Bearer "+gatewayKey)
		}, want: 401},
		{name: "connect version", path: codec.CascadeModelsPath, edit: func(req *http.Request) {
			req.Header.Set("Connect-Protocol-Version", "2")
		}, want: 415},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := portalRequest(t, ctx, frontend.URL+test.path, nil, false)
			if test.edit != nil {
				test.edit(request)
			}
			response, err := frontend.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.want || calls.Load() != 0 {
				t.Fatalf("status=%d want=%d native calls=%d", response.StatusCode, test.want, calls.Load())
			}
		})
	}
	for _, body := range [][]byte{metadataMessage(gatewayKey), {0x0a, 0x02, 0x80}} {
		request := portalRequest(t, ctx, frontend.URL+codec.CascadeModelsPath, body, false)
		request.Header.Set("X-Api-Key", clientKey)
		response, err := frontend.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode < 400 || response.StatusCode >= 500 || calls.Load() != 0 {
			t.Fatalf("mismatched or malformed metadata reached Magpie: %d", response.StatusCode)
		}
	}
}

func TestDesktopPortalRejectsNonlocalConfiguration(t *testing.T) {
	for _, target := range []string{
		"https://127.0.0.1:3080", "http://192.0.2.8:3080", "http://localhost:3080",
		"http://127.0.0.1:3080/wrapper", "http://user@127.0.0.1:3080", "http://127.0.0.1:3001",
	} {
		t.Run(target, func(t *testing.T) {
			_, err := NewPortal(PortalConfig{Address: "127.0.0.1:3001", GatewayURL: target,
				ClientKey: clientKey, GatewayKey: gatewayKey})
			if err == nil {
				t.Fatal("unexpected portal authority was accepted")
			}
		})
	}
}

func testPortal(t *testing.T, next http.HandlerFunc) (*httptest.Server, *httptest.Server) {
	t.Helper()
	backend := httptest.NewServer(next)
	t.Cleanup(backend.Close)
	frontend := httptest.NewUnstartedServer(nil)
	t.Cleanup(frontend.Close)
	portal, err := NewPortal(PortalConfig{
		Address: frontend.Listener.Addr().String(), Origin: testOrigin, GatewayURL: backend.URL,
		ClientKey: clientKey, GatewayKey: gatewayKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	frontend.Config.Handler = portal
	frontend.Start()
	return backend, frontend
}

func portalRequest(t *testing.T, ctx context.Context, target string, body []byte, stream bool) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	contentType := "application/proto"
	if stream {
		contentType = "application/connect+proto"
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Connect-Protocol-Version", "1")
	return request
}

func metadataMessage(key string) []byte {
	fields := binary.AppendUvarint([]byte{0x1a}, uint64(len(key)))
	fields = append(fields, key...)
	return append(binary.AppendUvarint([]byte{0x0a}, uint64(len(fields))), fields...)
}

func framedMetadata(key string) []byte {
	body := metadataMessage(key)
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(body))), body...)
}

func setPortalKey(key string) func(*http.Request) {
	return func(request *http.Request) {
		request.Header.Set("Authorization", "Bearer "+key)
	}
}
