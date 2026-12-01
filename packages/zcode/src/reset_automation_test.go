package zcode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/controller"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestAutomaticResetPolicy(t *testing.T) {
	soon, later := fixtureNow.Add(10*time.Minute).UnixMilli(), fixtureNow.Add(time.Hour).UnixMilli()
	usedFive := sdk.UsageWindow{Name: "5 hours", Used: 100, ResetsAt: later}
	usedWeek := sdk.UsageWindow{Name: "Weekly", Used: 100, ResetsAt: later}
	uncapped := sdk.UsageWindow{Name: "Weekly", Unknown: true, Error: uncappedQuotaWindow}
	needed, expiring := controller.ResetRule{WhenNeeded: true}, controller.ResetRule{BeforeExpiry: true}
	for _, tc := range []struct {
		name   string
		five   controller.ResetRule
		week   controller.ResetRule
		cards  resetSnapshot
		limits []sdk.UsageWindow
		want   string
	}{
		{"default off", controller.ResetRule{}, controller.ResetRule{}, resetSnapshot{FiveExpires: soon, WeekExpires: soon}, []sdk.UsageWindow{usedFive, usedWeek}, ""},
		{"weekly covers five with uncapped week", controller.ResetRule{}, needed, resetSnapshot{FiveExpires: later, WeekExpires: later}, []sdk.UsageWindow{usedFive, uncapped}, "WEEK"},
		{"weekly covers both exhausted limits", needed, needed, resetSnapshot{FiveExpires: later, WeekExpires: later}, []sdk.UsageWindow{usedFive, usedWeek}, "WEEK"},
		{"prefer five for five alone", needed, needed, resetSnapshot{FiveExpires: later, WeekExpires: later}, []sdk.UsageWindow{usedFive}, "FIVE_HOUR"},
		{"weekly expiring with no quota reading", controller.ResetRule{}, expiring, resetSnapshot{WeekExpires: soon}, nil, "WEEK"},
		{"five expiring while week set when needed", expiring, needed, resetSnapshot{FiveExpires: soon, WeekExpires: later}, nil, "FIVE_HOUR"},
		{"week off despite expiring", expiring, controller.ResetRule{}, resetSnapshot{FiveExpires: later, WeekExpires: soon}, nil, ""},
		{"expired never spent", needed, expiring, resetSnapshot{WeekExpires: fixtureNow.UnixMilli()}, []sdk.UsageWindow{usedFive}, ""},
		{"trial exhaustion is outside paid policy", needed, needed, resetSnapshot{FiveExpires: later, WeekExpires: later}, []sdk.UsageWindow{{Name: "5 hours", Used: 100, Models: []string{"GLM-5.3-Trial"}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := controller.ResetAutomation{FiveHour: tc.five, Weekly: tc.week}
			saved := controller.Reset{}
			if got := chooseAutomaticReset(policy, &saved, tc.cards, sdk.UsageResult{Windows: tc.limits}, fixtureNow); got != tc.want {
				t.Fatalf("reset card = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAutomaticWeeklyResetOnUncappedWeekThroughSDK(t *testing.T) {
	var spent atomic.Int32
	var unavailable atomic.Bool
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v1/oauth/profile":
			profile(writer, request, "fixture-user")
		case "/api/v1/coding-plan/reset/status":
			if unavailable.Load() {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			status := resetResponse(false)
			data := status["data"].(map[string]any)
			data["available_week_resets"] = []any{map[string]any{"expire_at": fixtureNow.Add(24 * time.Hour).UnixMilli()}}
			if spent.Load() > 0 {
				data["latest_week_reset_history"] = map[string]any{"used_at": fixtureNow.Add(time.Second).UnixMilli()}
			}
			json.NewEncoder(writer).Encode(status)
		case "/api/v1/coding-plan/reset/use":
			var input map[string]string
			if request.Method != http.MethodPost || json.NewDecoder(request.Body).Decode(&input) != nil ||
				input["reset_type"] != "WEEK" || input["idempotency_key"] == "" {
				t.Error("weekly card did not retain its vendor type")
			}
			spent.Add(1)
			io.WriteString(writer, `{"code":0,"data":{"used":true}}`)
		default:
			fmt.Fprintf(writer, `{"code":0,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"usage":100,"remaining":0,"nextResetTime":%d},{"type":"TOKENS_LIMIT","unit":6,"usage":0}]}}`,
				fixtureNow.Add(time.Hour).UnixMilli())
		}
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	dir := filepath.Join(t.TempDir(), "controller")
	worker := newHarnessModuleIn(t, endpointOptions(server), struct{}{}, NewControlModule, dir)
	account := nativeCredentials()
	selected := scope(account)
	call := func(action string, input any) string {
		t.Helper()
		frame, _ := worker.call(sdk.MethodModuleCall, selected, actionInput(action, input), raw(account))
		if frame.Error != nil {
			t.Fatalf("%s: %+v", action, frame.Error)
		}
		return string(frame.Result)
	}
	call("reset.auto", struct{}{})
	if spent.Load() != 0 {
		t.Fatal("default policy spent a card")
	}
	policy := controller.ResetAutomation{Weekly: controller.ResetRule{WhenNeeded: true}}
	call("reset.policy", policy)
	if summary := call("reset.summary", struct{}{}); !strings.Contains(summary, `"weeklyUncapped":true`) ||
		!strings.Contains(summary, `"weekly":{"whenNeeded":true,"beforeExpiry":false}`) {
		t.Fatalf("reset summary lost the effective pool or saved policy: %s", summary)
	}
	if got := call("reset.automation-status", struct{}{}); got != "true" {
		t.Fatalf("exhausted five-hour quota did not admit the weekly reset: %s", got)
	}
	if result := call("reset.auto", struct{}{}); !strings.Contains(result, `"outcome":"observed"`) || spent.Load() != 1 {
		t.Fatalf("weekly reset after five-hour exhaustion: %s, %d writes", result, spent.Load())
	}
	restarted := newHarnessModuleIn(t, endpointOptions(server), moduleConfig{DataDir: filepath.Join(t.TempDir(), "changed")}, NewControlModule, dir)
	worker = restarted
	selected.Generation++
	if summary := call("reset.summary", struct{}{}); !strings.Contains(summary, `"weekly":{"whenNeeded":true,"beforeExpiry":false}`) {
		t.Fatalf("new settings directory abandoned the existing reset policy: %s", summary)
	}
	if got := call("reset.automation-status", struct{}{}); got != "false" {
		t.Fatalf("stale exhaustion allocated another write receipt: %s", got)
	}
	call("reset.auto", struct{}{})
	if spent.Load() != 1 {
		t.Fatal("same exhausted window spent twice after restart")
	}
	unavailable.Store(true)
	call("reset.policy", controller.ResetAutomation{})
	if summary := call("reset.summary", struct{}{}); !strings.Contains(summary, `"status":null`) ||
		!strings.Contains(summary, `"weekly":{"whenNeeded":false,"beforeExpiry":false}`) {
		t.Fatalf("vendor outage prevented disabling automatic reset: %s", summary)
	}
	if got := call("reset.automation-status", struct{}{}); got != "false" {
		t.Fatalf("disabled automation remained active: %s", got)
	}
}

func TestAutoResetWaitsForInventoryAndQuotaProgress(t *testing.T) {
	expires := fixtureNow.Add(10 * time.Minute).UnixMilli()
	deadline := fixtureNow.Add(time.Hour).UnixMilli()
	saved := controller.Reset{AutoFiveCycle: deadline,
		ExpiryFences: &controller.ResetExpiryFences{Week: map[int64]int{expires: 2}}}
	policy := controller.ResetAutomation{Weekly: controller.ResetRule{BeforeExpiry: true, WhenNeeded: true}}
	status := resetSnapshot{WeekExpires: expires, WeekExpiryCount: 2}
	for _, at := range []int64{deadline, 0, deadline - 1} {
		report := sdk.UsageResult{Windows: []sdk.UsageWindow{{Name: "5 hours", Used: 100, ResetsAt: at}}}
		if got := chooseAutomaticReset(policy, &saved, status, report, fixtureNow); got != "" {
			t.Fatalf("unchanged expiry inventory and stale cycle %d selected %q", at, got)
		}
	}
	earlier := status
	earlier.WeekExpires = fixtureNow.Add(5 * time.Minute).UnixMilli()
	if got := chooseAutomaticReset(policy, &saved, earlier, sdk.UsageResult{}, fixtureNow); got != "WEEK" {
		t.Fatalf("newly granted earlier expiry was suppressed: %q", got)
	}
	status.WeekExpiryCount = 1
	if got := chooseAutomaticReset(policy, &saved, status, sdk.UsageResult{}, fixtureNow); got != "WEEK" {
		t.Fatalf("inventory progress hid a second expiring weekly card: %q", got)
	}
	// When-needed alone also requires a newer exhausted quota cycle.
	policy.Weekly.BeforeExpiry = false
	for _, at := range []int64{deadline, 0, deadline - 1, deadline + 1} {
		report := sdk.UsageResult{Windows: []sdk.UsageWindow{{Name: "5 hours", Used: 100, ResetsAt: at}}}
		want := ""
		if at > deadline {
			want = "WEEK"
		}
		if got := chooseAutomaticReset(policy, &saved, status, report, fixtureNow); got != want {
			t.Fatalf("cycle %d selected %q; want %q", at, got, want)
		}
	}
}

func TestManagedResetDirectoryCanCorrectInvalidInitialPathButRejectsLostLedger(t *testing.T) {
	root := t.TempDir()
	anchor := filepath.Join(root, "anchor")
	for _, path := range []string{anchor, root} {
		overlap := &instance{lifetime: t.Context(), dataDir: path, resetDataDir: anchor}
		if store, err := overlap.resetController(t.Context()); err == nil {
			store.Close()
			t.Fatal("a single directory move could erase both the ledger and its binding")
		}
	}
	bad := filepath.Join(root, "invalid")
	if err := os.WriteFile(bad, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	initial := &instance{lifetime: t.Context(), dataDir: bad, resetDataDir: anchor}
	if _, err := initial.resetController(t.Context()); err == nil {
		t.Fatal("file accepted as the initial ledger directory")
	}
	bound := filepath.Join(root, "journal")
	corrected := &instance{lifetime: t.Context(), dataDir: bound, resetDataDir: anchor}
	store, err := corrected.resetController(t.Context())
	if err != nil {
		t.Fatalf("invalid path was permanently bound: %v", err)
	}
	store.Close()
	if err := os.Rename(bound, bound+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bound, 0700); err != nil {
		t.Fatal(err)
	}
	restarted := &instance{lifetime: t.Context(), dataDir: bound, resetDataDir: anchor}
	if store, err := restarted.resetController(t.Context()); err == nil {
		store.Close()
		t.Fatal("empty recreation of the reset directory dropped the previous fence")
	}
}

func TestManualWeeklySpendFencesLaterExpiryAutomation(t *testing.T) {
	var spent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/oauth/profile":
			profile(w, r, "fixture-user")
		case "/api/v1/coding-plan/reset/status":
			state := resetResponse(true)
			data := state["data"].(map[string]any)
			data["available_week_resets"] = []any{map[string]any{"expire_at": fixtureNow.Add(time.Minute).UnixMilli()}}
			if spent.Load() != 0 {
				data["latest_week_reset_history"] = map[string]any{"used_at": fixtureNow.Add(time.Second).UnixMilli()}
			}
			json.NewEncoder(w).Encode(state)
		case "/api/v1/coding-plan/reset/use":
			spent.Add(1)
			io.WriteString(w, `{"code":0,"data":{"used":true}}`)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	account := nativeCredentials()
	worker := newHarnessModuleIn(t, endpointOptions(server), struct{}{}, NewControlModule, filepath.Join(t.TempDir(), "state"))
	call := func(id string, input any) string {
		t.Helper()
		frame, _ := worker.call(sdk.MethodModuleCall, scope(account), actionInput(id, input), raw(account))
		if frame.Error != nil {
			t.Fatalf("%s: %+v", id, frame.Error)
		}
		return string(frame.Result)
	}
	if got := call("reset.use", map[string]string{"window": "WEEK"}); !strings.Contains(got, `"outcome":"observed"`) {
		t.Fatalf("manual reset was not confirmed: %s", got)
	}
	call("reset.policy", controller.ResetAutomation{Weekly: controller.ResetRule{BeforeExpiry: true}})
	if got := call("reset.automation-status", struct{}{}); got != "false" {
		t.Fatalf("stale inventory rearmed expiry after enabling the policy: %s", got)
	}
	call("reset.auto", struct{}{})
	if spent.Load() != 1 {
		t.Fatalf("the manual spend was followed by another POST: %d", spent.Load())
	}
}
