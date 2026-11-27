package desktop

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
)

const enrollmentAddress = "127.0.0.1:50001"

func TestDesktopEnrollmentNeedsLocalOneTimeCode(t *testing.T) {
	loginCode := "ott$" + strings.Repeat("12", 32)
	portal := enrollmentPortal(t, loginCode)
	body := registrationBody(loginCode)
	path := codec.DesktopRegisterPath
	for _, test := range []struct {
		name   string
		suffix string
		body   []byte
		edit   func(*http.Request)
		want   int
	}{
		{name: "refuse vendor-shaped unknown token", body: registrationBody("ott$" + strings.Repeat("ff", 32)), want: 401},
		{name: "refuse duplicate protobuf field", body: append(bytes.Clone(body), body...), want: 400},
		{name: "refuse oversized packet", body: bytes.Repeat([]byte{'a'}, 257), want: 413},
		{name: "refuse browser", body: body, edit: func(req *http.Request) { req.Header.Set("Origin", testOrigin) }, want: 403},
		{name: "refuse browser cookie", body: body, edit: func(req *http.Request) { req.Header.Set("Cookie", "test=1") }, want: 403},
		{name: "refuse query", suffix: "?code=example", body: body, want: 404},
		{name: "refuse foreign authority", body: body, edit: func(req *http.Request) { req.Host = "foreign.invalid" }, want: 403},
	} {
		t.Run(test.name, func(t *testing.T) {
			reply := enrollmentRequest(portal, path+test.suffix, test.body, test.edit)
			if reply.Code != test.want || bytes.Contains(reply.Body.Bytes(), []byte(clientKey)) {
				t.Fatalf("wrong enrollment refusal: %d", reply.Code)
			}
		})
	}

	replies := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { replies <- enrollmentRequest(portal, nativePrefix+path, body, nil) }()
	}
	accepted := 0
	expected := []byte(fmt.Sprintf("\x0a%c%s\x12\x0cMagpie Local\x1a\x16http://127.0.0.1:50001", len(clientKey), clientKey))
	for range 2 {
		reply := <-replies
		switch reply.Code {
		case http.StatusOK:
			accepted++
			if !bytes.Equal(reply.Body.Bytes(), expected) || reply.Header().Get("Cache-Control") != "no-store" ||
				reply.Header().Get("Content-Type") != "application/proto" {
				t.Fatal("wrong local registration response")
			}
		case http.StatusUnauthorized:
			if bytes.Contains(reply.Body.Bytes(), []byte(clientKey)) {
				t.Fatal("replayed enrollment returned a local key")
			}
		default:
			t.Fatalf("unexpected enrollment status %d", reply.Code)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d registrations", accepted)
	}
}

func TestDesktopEnrollmentCanBeDisabledAndExpires(t *testing.T) {
	loginCode := "ott$" + strings.Repeat("21", 32)
	body := registrationBody(loginCode)
	disabled := enrollmentPortal(t, "")
	if reply := enrollmentRequest(disabled, codec.DesktopRegisterPath, body, nil); reply.Code != http.StatusNotFound {
		t.Fatalf("disabled enrollment returned %d", reply.Code)
	}
	expired := enrollmentPortal(t, loginCode)
	expired.login.expires = time.Now().Add(-time.Second)
	if reply := enrollmentRequest(expired, codec.DesktopRegisterPath, body, nil); reply.Code != http.StatusUnauthorized {
		t.Fatalf("expired enrollment returned %d", reply.Code)
	}
}

func enrollmentPortal(t *testing.T, loginCode string) *Portal {
	t.Helper()
	portal, err := NewPortal(PortalConfig{
		Address: enrollmentAddress, Origin: testOrigin, GatewayURL: "http://127.0.0.1:50002",
		ClientKey: clientKey, GatewayKey: gatewayKey, LoginCode: loginCode,
	})
	if err != nil {
		t.Fatal(err)
	}
	return portal
}

func enrollmentRequest(portal *Portal, path string, body []byte, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Host, req.RemoteAddr = enrollmentAddress, "127.0.0.1:51000"
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	if edit != nil {
		edit(req)
	}
	reply := httptest.NewRecorder()
	portal.ServeHTTP(reply, req)
	return reply
}

func registrationBody(code string) []byte {
	return append([]byte{0x0a, byte(len(code))}, code...)
}
