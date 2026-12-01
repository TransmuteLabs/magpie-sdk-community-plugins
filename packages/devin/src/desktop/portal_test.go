package desktop

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestCLIPortalAcknowledgesLocalTrajectoryEvents(t *testing.T) {
	const route = "/exa.api_server_pb.ApiServerService/RecordTrajectorySegmentEvents"
	var calls atomic.Int32
	unexpected := func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(writer, "unexpected native call", http.StatusInternalServerError)
	}
	_, cli := testPortalWithConfig(t, true, "", unexpected)
	_, desktop := testPortal(t, unexpected)
	events := []byte{0x22, 0x06, 0x0a, 0x04, 'r', 'e', 'a', 'd'}
	for _, test := range []struct {
		name   string
		server *httptest.Server
		path   string
		body   []byte
		auth   string
		want   int
	}{
		{"metadata", cli, route, append(metadataMessage(clientKey), events...), "", http.StatusOK},
		{"basic", cli, route, events, "Basic " + clientKey + "-" + clientKey, http.StatusOK},
		{"wrong key", cli, route, append(metadataMessage("wrong"), events...), "", http.StatusUnauthorized},
		{"missing key", cli, route, events, "", http.StatusUnauthorized},
		{"invalid protobuf", cli, route, []byte{0x22, 0x09}, "Bearer " + clientKey, http.StatusBadRequest},
		{"different RPC", cli, route + "Other", events, "Bearer " + clientKey, http.StatusNotFound},
		{"desktop", desktop, route, events, "Bearer " + clientKey, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := portalRequest(t, t.Context(), test.server.URL+test.path, test.body, false)
			if test.auth != "" {
				request.Header.Set("Authorization", test.auth)
			}
			response, err := test.server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != test.want {
				t.Fatalf("trajectory events: status=%d want=%d read=%v", response.StatusCode, test.want, err)
			}
			if test.want == http.StatusOK && (len(body) != 0 ||
				response.Header.Get("Content-Type") != "application/proto" ||
				response.Header.Get("Cache-Control") != "no-store") {
				t.Fatalf("trajectory events: want empty uncached protobuf, got %d bytes and headers %v",
					len(body), response.Header)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("local trajectory events reached Magpie %d times", calls.Load())
	}
}

func TestCLIPortalAcknowledgesLocalAnalyticsBatch(t *testing.T) {
	const route = "/exa.product_analytics_pb.ProductAnalyticsService/BatchRecordAnalyticsEvents"
	var calls atomic.Int32
	unexpected := func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(writer, "unexpected native call", http.StatusInternalServerError)
	}
	_, cli := testPortalWithConfig(t, true, "", unexpected)
	_, desktop := testPortal(t, unexpected)
	events := []byte{0x0a, 0x00, 0x0a, 0x00}
	batch := func(key string) []byte {
		return append(append(bytes.Clone(events), 0x12, byte(len(key))), key...)
	}
	for _, test := range []struct {
		name    string
		server  *httptest.Server
		path    string
		body    []byte
		headers map[string]string
		want    int
	}{
		{"batch key", cli, route, batch(clientKey), nil, http.StatusOK},
		{"native auth", cli, route, events, map[string]string{"Authorization": "Basic " + clientKey + "-" + clientKey}, http.StatusOK},
		{"missing auth", cli, route, events, nil, http.StatusUnauthorized},
		{"empty unauthenticated batch", cli, route, nil, nil, http.StatusUnauthorized},
		{"wrong batch key", cli, route, batch("wrong"), nil, http.StatusUnauthorized},
		{"conflicting auth", cli, route, batch("wrong"), map[string]string{"Authorization": "Bearer " + clientKey}, http.StatusUnauthorized},
		{"duplicate batch key", cli, route, append(batch(clientKey), 0x12, 0x00), nil, http.StatusBadRequest},
		{"truncated event", cli, route, append(batch(clientKey), 0x0a, 0x01), nil, http.StatusBadRequest},
		{"wrong origin", cli, route, batch(clientKey), map[string]string{"Origin": "https://untrusted.invalid"}, http.StatusForbidden},
		{"wrong media", cli, route, batch(clientKey), map[string]string{"Content-Type": "application/json"}, http.StatusUnsupportedMediaType},
		{"oversize", cli, route, make([]byte, maxUnaryBody+1), nil, http.StatusRequestEntityTooLarge},
		{"adjacent RPC", cli, "/exa.product_analytics_pb.ProductAnalyticsService/RecordAnalyticsEvent", batch(clientKey), nil, http.StatusNotFound},
		{"desktop", desktop, route, batch(clientKey), nil, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := portalRequest(t, t.Context(), test.server.URL+test.path, test.body, false)
			for name, value := range test.headers {
				request.Header.Set(name, value)
			}
			response, err := test.server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != test.want {
				t.Fatalf("analytics status=%d want=%d read=%v", response.StatusCode, test.want, err)
			}
			if test.want == http.StatusOK && (len(body) != 0 ||
				response.Header.Get("Content-Type") != "application/proto" ||
				response.Header.Get("Cache-Control") != "no-store") {
				t.Fatal("analytics acknowledgement must be empty uncached protobuf")
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("local analytics reached Magpie %d times", calls.Load())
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

func TestDesktopPortalAccountCatalogUsesScopedGateway(t *testing.T) {
	var calls atomic.Int32
	var unavailable atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(request.Body)
		if err != nil || len(body) != 0 || request.URL.Path != codec.CascadeModelsPath ||
			request.Header.Get("Authorization") != "Bearer "+gatewayKey || request.Header.Get("X-Api-Key") != "" {
			t.Error("account catalog did not use the scoped gateway request")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if unavailable.Load() {
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		writer.Header().Set("Content-Type", "application/proto")
		_, _ = writer.Write([]byte("\x0a\x17\x0a\x05Group\xb2\x01\x0dgroup/example"))
	}))
	t.Cleanup(backend.Close)
	frontend := httptest.NewUnstartedServer(nil)
	t.Cleanup(frontend.Close)
	portal, err := NewPortal(PortalConfig{
		Address: frontend.Listener.Addr().String(), Origin: testOrigin, GatewayURL: backend.URL,
		ClientKey: clientKey, GatewayKey: gatewayKey, AccountCatalog: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	frontend.Config.Handler = portal
	frontend.Start()
	send := func(key string, want int, model bool) {
		t.Helper()
		request := portalRequest(t, t.Context(), frontend.URL+nativePrefix+codec.UserStatus.Path(),
			metadataMessage(key), false)
		request.Header.Set("X-Api-Key", key)
		response, err := frontend.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != want || bytes.Contains(body, []byte("group/example")) != model {
			t.Fatalf("account status: HTTP %d, wanted %d; catalog present=%t; read error %v",
				response.StatusCode, want, bytes.Contains(body, []byte("group/example")), err)
		}
	}
	send("wrong-local-credential", http.StatusUnauthorized, false)
	if calls.Load() != 0 {
		t.Fatal("unauthenticated status fetched the gateway catalog")
	}
	send(clientKey, http.StatusOK, true)
	unavailable.Store(true)
	send(clientKey, http.StatusForbidden, false)
	if calls.Load() != 2 {
		t.Fatalf("gateway catalog calls: %d", calls.Load())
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

func TestDesktopPortalCLIHistoryProjection(t *testing.T) {
	const selected = "fixture/cli-model"
	toolCall := bytes.Join([][]byte{
		protoText(1, "call-1"),
		protoText(2, "read"),
		protoText(3, `{}`),
	}, nil)
	providerPayload := bytes.Join([][]byte{
		metadataMessage(clientKey),
		protoText(21, selected),
		protoBytes(3, protoPrompt(1, "open file")),
		protoBytes(3, protoPrompt(2, "reading",
			protoBytes(6, toolCall),
			protoText(15, "resp_cli_sentinel"),
			protoText(19, "commentary"),
			protoText(22, "prior/openai"))),
		protoBytes(3, protoPrompt(4, "file contents", protoText(7, "call-1"))),
		protoBytes(3, protoPrompt(2, "",
			protoVarint(13, 1),
			protoText(12, "redacted-sig-sentinel"),
			protoText(18, "anthropic"))),
		protoBytes(3, protoPrompt(2, "gemini summary",
			protoBytes(17, []byte("gemini-sig-sentinel")),
			protoText(18, "gemini"),
			protoText(22, "prior/gemini"))),
		protoBytes(3, protoPrompt(2, "same owner reply",
			protoText(11, "same-owner-thought"),
			protoText(12, "same-owner-sig"),
			protoText(18, "sealed"),
			protoText(22, selected))),
		protoBytes(3, protoPrompt(1, "next step")),
	}, nil)
	providerFrame := connectFrame(providerPayload)

	t.Run("CLI routes authenticated compaction before deciding signature ownership", func(t *testing.T) {
		var forwarded []byte
		var calls atomic.Int32
		_, frontend := testPortalWithConfig(t, true, selected, func(writer http.ResponseWriter, request *http.Request) {
			calls.Add(1)
			if request.RequestURI != codec.DesktopChatPath || request.Header.Get("Authorization") != "Bearer "+gatewayKey {
				http.Error(writer, "unexpected native chat request", http.StatusInternalServerError)
				return
			}
			var err error
			forwarded, err = io.ReadAll(request.Body)
			if err != nil {
				http.Error(writer, err.Error(), http.StatusInternalServerError)
				return
			}
			writer.Header().Set("Content-Type", "application/connect+proto")
			writer.WriteHeader(http.StatusOK)
		})
		compaction := bytes.Replace(providerPayload, protoText(21, selected), protoText(21, "compactor"), 1)
		request := portalRequest(t, t.Context(), frontend.URL+nativePrefix+codec.Path, connectFrame(compaction), true)
		request.Header.Set("X-Api-Key", clientKey)
		response, err := frontend.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK || calls.Load() != 1 {
			t.Fatalf("CLI projection request failed: status=%d calls=%d", response.StatusCode, calls.Load())
		}
		for _, forbidden := range []string{"resp_cli_sentinel", "commentary", "redacted-sig-sentinel", "gemini-sig-sentinel"} {
			if strings.Contains(string(forwarded), forbidden) {
				t.Fatalf("projected CLI request forwarded provider metadata %q", forbidden)
			}
		}
		headers := http.Header{"Content-Type": {"application/connect+proto"}, "Connect-Protocol-Version": {"1"}}
		decoded, envelope, err := codec.DecodeDesktopChat(t.Context(), headers, forwarded)
		if err != nil {
			t.Fatalf("DecodeDesktopChat rejected CLI projected body: %v", err)
		}
		if len(envelope.Claims) != 1 || envelope.Claims[0].Digest != codec.SignatureDigest([]byte("same-owner-sig")) ||
			envelope.Claims[0].Format != "sealed" || envelope.Claims[0].Model != selected {
			t.Fatalf("same-owner continuation claim lost: %+v", envelope.Claims)
		}
		var canonical struct {
			Model    string `json:"model"`
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
				ToolCalls  []struct {
					ID string `json:"id"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(decoded.Body, &canonical); err != nil {
			t.Fatal(err)
		}
		if canonical.Model != selected || len(canonical.Messages) != 6 ||
			canonical.Messages[0].Content != "open file" ||
			canonical.Messages[1].Content != "reading" || len(canonical.Messages[1].ToolCalls) != 1 ||
			canonical.Messages[1].ToolCalls[0].ID != "call-1" ||
			canonical.Messages[2].Role != "tool" || canonical.Messages[2].ToolCallID != "call-1" ||
			canonical.Messages[2].Content != "file contents" ||
			canonical.Messages[3].Content != "gemini summary" ||
			canonical.Messages[4].Content != "same owner reply" ||
			canonical.Messages[5].Content != "next step" {
			t.Fatalf("CLI projected history lost visible turns or tool IDs: %s", decoded.Body)
		}
	})

	t.Run("CLI enforces auth before projection and rejects malformed or unsupported history", func(t *testing.T) {
		var calls atomic.Int32
		_, frontend := testPortalWithConfig(t, true, "", func(writer http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			writer.WriteHeader(http.StatusOK)
		})
		malformed := func(prompt []byte, key string) []byte {
			return connectFrame(bytes.Join([][]byte{
				metadataMessage(key),
				protoText(21, selected),
				protoBytes(3, prompt),
			}, nil))
		}
		unauth := portalRequest(t, t.Context(), frontend.URL+codec.Path,
			malformed(protoPrompt(2, "bad", protoText(14, "unsupported-annotation")), gatewayKey), true)
		response, err := frontend.Client().Do(unauth)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized || calls.Load() != 0 {
			t.Fatalf("unauthorized malformed CLI history did not fail auth first: status=%d calls=%d", response.StatusCode, calls.Load())
		}
		for name, prompt := range map[string][]byte{
			"ambiguous role":       bytes.Join([][]byte{protoVarint(2, 1), protoVarint(2, 2), protoText(3, "both")}, nil),
			"unsupported field 14": protoPrompt(2, "answer", protoText(14, "annotation")),
			"tool error":           protoPrompt(4, "failed", protoText(7, "call-1"), protoVarint(9, 1)),
			"user metadata":        protoPrompt(1, "hi", protoText(15, "resp_1")),
		} {
			t.Run(name, func(t *testing.T) {
				req := portalRequest(t, t.Context(), frontend.URL+codec.Path, malformed(prompt, clientKey), true)
				req.Header.Set("X-Api-Key", clientKey)
				resp, err := frontend.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest || calls.Load() != 0 {
					t.Fatalf("invalid CLI history %s reached backend: status=%d calls=%d", name, resp.StatusCode, calls.Load())
				}
			})
		}
	})

	t.Run("Desktop default keeps strict unprojected streaming body", func(t *testing.T) {
		var forwarded []byte
		_, frontend := testPortal(t, func(writer http.ResponseWriter, request *http.Request) {
			var err error
			forwarded, err = io.ReadAll(request.Body)
			if err != nil {
				http.Error(writer, err.Error(), http.StatusInternalServerError)
				return
			}
			writer.WriteHeader(http.StatusOK)
		})
		req := portalRequest(t, t.Context(), frontend.URL+codec.Path, providerFrame, true)
		req.Header.Set("X-Api-Key", clientKey)
		resp, err := frontend.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(forwarded), "resp_cli_sentinel") {
			t.Fatalf("Desktop portal unexpectedly altered streaming body: status=%d", resp.StatusCode)
		}
		headers := http.Header{"Content-Type": {"application/connect+proto"}, "Connect-Protocol-Version": {"1"}}
		if _, _, err := codec.DecodeDesktopChat(t.Context(), headers, forwarded); err == nil {
			t.Fatal("Desktop default unexpectedly accepted raw CLI provider metadata")
		}
	})
}

func testPortal(t *testing.T, next http.HandlerFunc) (*httptest.Server, *httptest.Server) {
	t.Helper()
	return testPortalWithConfig(t, false, "", next)
}

func testPortalWithConfig(t *testing.T, cli bool, model string, next http.HandlerFunc) (*httptest.Server, *httptest.Server) {
	t.Helper()
	backend := httptest.NewServer(next)
	t.Cleanup(backend.Close)
	frontend := httptest.NewUnstartedServer(nil)
	t.Cleanup(frontend.Close)
	portal, err := NewPortal(PortalConfig{
		Address: frontend.Listener.Addr().String(), Origin: testOrigin, GatewayURL: backend.URL,
		ClientKey: clientKey, GatewayKey: gatewayKey, CLI: cli, CLIModel: model,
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

func connectFrame(payload []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(payload))), payload...)
}

func protoVarint(field int, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field<<3)), value)
}

func protoBytes(field int, value []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(field<<3|2))
	out = binary.AppendUvarint(out, uint64(len(value)))
	return append(out, value...)
}

func protoText(field int, value string) []byte {
	return protoBytes(field, []byte(value))
}

func protoPrompt(role uint64, text string, extra ...[]byte) []byte {
	return bytes.Join(append([][]byte{protoVarint(2, role), protoText(3, text)}, extra...), nil)
}

func setPortalKey(key string) func(*http.Request) {
	return func(request *http.Request) {
		request.Header.Set("Authorization", "Bearer "+key)
	}
}
