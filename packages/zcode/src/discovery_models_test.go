package zcode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestPublicCatalogReusesOnlyCurrentReleaseAndRechecksEntitlement(t *testing.T) {
	var clock, configReads, downloads, entitlementReads, location atomic.Int64
	var spent, badRelease atomic.Bool
	clock.Store(fixtureNow.UnixMilli())
	location.Store(1)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/client/configs":
			configReads.Add(1)
			configs := map[string]any{}
			if current := location.Load(); current != 0 {
				configs["builtin_provider_config_json"] = fmt.Sprintf("%s/release/%d", server.URL, current)
			}
			json.NewEncoder(writer).Encode(map[string]any{"code": 0, "data": map[string]any{"configs": configs}})
		case "/release/1", "/release/2":
			downloads.Add(1)
			if request.Header.Get("Authorization") != "" || request.Header.Get("X-Api-Key") != "" {
				t.Error("public catalog received selected credentials")
			}
			if badRelease.Load() {
				io.WriteString(writer, `{"config":{}}`)
			} else {
				json.NewEncoder(writer).Encode(startConfigFixture())
			}
		case "/api/v1/zcode-plan/billing/balance":
			entitlementReads.Add(1)
			writer.Header().Set("Date", time.UnixMilli(clock.Load()).Format(http.TimeFormat))
			reply := `{"code":0,"data":{"plans":[{"plan_id":"active","status":"active"}],"balances":[{"plan_id":"active","remaining_units":1,"capabilities":["model:GLM-5.3"]}]}}`
			if spent.Load() {
				reply = strings.Replace(reply, `"model:GLM-5.3"`, `"model:GLM-5.2"`, 1)
			}
			io.WriteString(writer, reply)
		default:
			t.Errorf("unexpected catalog route: %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	options := endpointOptions(server)
	options.Now = func() time.Time { return time.UnixMilli(clock.Load()) }
	harness := newHarness(t, options)
	account := fixtureCredentials("start")
	account.Discovery = true
	account.ExpiresAt = fixtureNow.Add(2 * time.Hour).UnixMilli()
	selected := scope(account)
	models := func(want string) {
		t.Helper()
		frame, _ := harness.call(sdk.MethodProviderModels, selected, sdk.ModelsRequest{}, raw(account))
		if want == "" {
			if frame.Error == nil {
				t.Fatal("invalid or missing release silently served the old catalog")
			}
			return
		}
		var result sdk.ModelsResult
		if frame.Error != nil || json.Unmarshal(frame.Result, &result) != nil ||
			len(result.Models) != 1 || result.Models[0].ID != want {
			t.Fatalf("catalog result = %s / %+v; want %s", frame.Result, frame.Error, want)
		}
	}
	models("GLM-5.3")
	spent.Store(true)
	models("GLM-5.2")
	if configReads.Load() != 2 || downloads.Load() != 1 || entitlementReads.Load() != 2 {
		t.Fatal("warm lookup did not skip only the unchanged public download")
	}
	selected.Generation++
	models("GLM-5.2")
	if downloads.Load() != 2 {
		t.Fatal("catalog download crossed the selected account generation")
	}
	clock.Add(time.Hour.Milliseconds())
	models("GLM-5.2")
	location.Store(2)
	badRelease.Store(true)
	models("")
	badRelease.Store(false)
	models("GLM-5.2")
	location.Store(0)
	models("")
	location.Store(2)
	models("GLM-5.2")
	if configReads.Load() != 8 || downloads.Load() != 6 || entitlementReads.Load() != 6 {
		t.Fatalf("release/entitlement boundary read counts: %d/%d/%d", configReads.Load(), downloads.Load(), entitlementReads.Load())
	}
}
