package main

import (
	"encoding/json"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestCLIServiceConfigureRevision(t *testing.T) {
	service := &cliPortalService{address: "127.0.0.1:19201"}
	config := cliPortalConfiguration{
		Revision: "3", Gateway: "http://127.0.0.1:19202/agent/devin-native",
		GatewayKey: "synthetic-gateway-key", PortalKey: "sk-magpie-devin-cli-123456789012345678901234",
		Model: "group/fixture",
	}
	configure := func(config cliPortalConfiguration) bool {
		t.Helper()
		input, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		result, err := service.configure(t.Context(), sdk.Call{Params: input}, nil)
		if err != nil {
			return false
		}
		reply, ok := result.(map[string]string)
		if !ok || reply["revision"] != config.Revision {
			t.Fatal("configure did not acknowledge the binding revision")
		}
		return true
	}
	if !configure(config) {
		t.Fatal("initial configuration refused")
	}
	initial := service.portal
	t.Cleanup(func() {
		initial.CloseIdleConnections()
		service.portal.CloseIdleConnections()
	})
	if !configure(config) || service.portal != initial {
		t.Fatal("identical revision replaced the portal")
	}
	config.Model = "group/new"
	if configure(config) {
		t.Fatal("conflicting revision changed the portal")
	}
	config.Revision = "2"
	if configure(config) {
		t.Fatal("older revision changed the portal")
	}
	config.Revision = "4"
	mount := config.Gateway
	config.Gateway += "/native"
	if configure(config) {
		t.Fatal("frontend mount accepted as a backend route")
	}
	config.Gateway = mount
	if !configure(config) || service.portal == initial {
		t.Fatal("new revision did not install")
	}
}
