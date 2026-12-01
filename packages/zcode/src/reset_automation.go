package zcode

import (
	"context"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/controller"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const resetExpiryLead = 30 * time.Minute

func resetAutomationFor(saved controller.Reset) controller.ResetAutomation {
	if saved.Automation == nil {
		return controller.ResetAutomation{}
	}
	return *saved.Automation
}

func (owner *module) resetAutomationStatus(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
	var input struct{}
	if err := decode(call.Params, &input); err != nil {
		return nil, err
	}
	account, err := owner.identity(call)
	if err != nil {
		return nil, err
	}
	state, err := currentInstance(ctx)
	if err != nil {
		return nil, err
	}
	if state.resetPath() == "" || owner.resetMaterial(account) != nil || !giftSession(account, owner.options.Now()) {
		return false, nil
	}
	store, err := state.resetController(ctx)
	if err != nil {
		return nil, err
	}
	var eligible bool
	err = store.Locked(ctx, controller.Principal(owner.zcodeOrigin(), account.UserID), func(tx *controller.Transaction) error {
		original := tx.Journal.Reset[call.Scope.Account]
		saved := original
		policy := resetAutomationFor(saved)
		if policy == (controller.ResetAutomation{}) || saved.Pending != nil && !saved.Pending.Accepted {
			return nil
		}
		if _, _, err := owner.principal(ctx, stream, account, ""); err != nil {
			return err
		}
		status, err := owner.readReset(ctx, stream, account)
		if err != nil {
			return err
		}
		if saved.Pending != nil {
			// Check eligibility without changing the pending write receipt.
			eligible = status.Five > saved.Pending.HighWater && status.Five > saved.Pending.Baseline
			if saved.Pending.Window == "WEEK" {
				eligible = status.Week > saved.Pending.HighWater && status.Week > saved.Pending.Baseline
			}
			return nil
		}
		observeReset(&saved, status)
		quota, err := owner.readPaidUsage(ctx, stream, account, "")
		if err != nil {
			quota = sdk.UsageResult{}
		}
		decision := saved
		eligible = chooseAutomaticReset(policy, &decision, status, quota, owner.options.Now()) != ""
		if !eligible {
			saved = decision
		}
		if saved != original {
			tx.Journal.Reset[call.Scope.Account] = saved
			return tx.Save()
		}
		return nil
	})
	return eligible, err
}

func (owner *module) resetContext(ctx context.Context, call sdk.Call, stream *sdk.Stream) (Credentials, *controller.Store, string, string, error) {
	account, err := owner.identity(call)
	if err != nil {
		return account, nil, "", "", err
	}
	state, err := currentInstance(ctx)
	if err != nil {
		return account, nil, "", "", err
	}
	principal, login, err := owner.principal(ctx, stream, account, "")
	if err != nil {
		return account, nil, "", "", err
	}
	store, err := state.resetController(ctx)
	return account, store, principal, login, err
}

func (owner *module) resetPolicy(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
	var policy controller.ResetAutomation
	if decode(call.Params, &policy) != nil || call.Scope.Operation == "" {
		return nil, invalid("Reset settings require a selected account and a host-owned write operation")
	}
	account, err := owner.identity(call)
	if err != nil {
		return nil, err
	}
	if account.Kind != "individual" && account.Kind != "team" {
		return nil, unsupported("Reset settings require a paid subscription account")
	}
	state, err := currentInstance(ctx)
	if err != nil {
		return nil, err
	}
	store, err := state.resetController(ctx)
	if err != nil {
		return nil, err
	}
	principal := controller.Principal(owner.zcodeOrigin(), account.UserID)
	err = store.Locked(ctx, principal, func(tx *controller.Transaction) error {
		if err := stream.Emit(ctx, "accepted", sdk.AcceptedEvent{OperationID: call.Scope.Operation}); err != nil {
			return err
		}
		saved := tx.Journal.Reset[call.Scope.Account]
		saved.Automation = nil
		if policy != (controller.ResetAutomation{}) {
			saved.Automation = &policy
		}
		tx.Journal.Reset[call.Scope.Account] = saved
		return tx.Save()
	})
	return policy, err
}

func (owner *module) resetAuto(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
	var request struct{}
	if decode(call.Params, &request) != nil || call.Scope.Operation == "" {
		return nil, invalid("Automatic reset requires a host-owned account operation")
	}
	return owner.applyReset(ctx, call, stream, "")
}

func countResetExpiry(first *int64, count *int, expires int64) {
	if *first == 0 || expires < *first {
		*first, *count = expires, 1
	} else if expires == *first {
		*count++
	}
}

func markResetExpiry(previous *controller.ResetExpiryFences, window string, status resetSnapshot, now int64) *controller.ResetExpiryFences {
	fences := controller.ResetExpiryFences{}
	if previous != nil {
		fences = *previous
	}
	groups := &fences.Five
	at, count := status.FiveExpires, status.FiveExpiryCount
	if window == "WEEK" {
		groups = &fences.Week
		at, count = status.WeekExpires, status.WeekExpiryCount
	}
	next := make(map[int64]int, len(*groups)+1)
	for expiry, consumedFrom := range *groups {
		if expiry > now {
			next[expiry] = consumedFrom
		}
	}
	next[at] = count
	*groups = next
	return &fences
}

func canSpendExpiry(groups map[int64]int, at int64, count int) bool {
	previous := groups[at]
	return previous == 0 || count < previous
}

func newExhaustion(cycle, spent int64) bool {
	return spent == 0 || spent > 0 && cycle > spent
}

func ordinaryResetWindows(report sdk.UsageResult) (five, week *sdk.UsageWindow) {
	for i := range report.Windows {
		window := &report.Windows[i]
		if window.Aside || len(window.Models) != 0 {
			continue
		}
		switch window.Name {
		case "5 hours":
			five = window
		case "Weekly":
			week = window
		}
	}
	return
}

func validResetWindow(window *sdk.UsageWindow) bool {
	return window != nil && !window.Unknown && window.Error == ""
}

// A stale quota response must not spend a second card for the same exhausted
// window. When no deadline was reported, wait for a reading with room again.
func resetCycle(window *sdk.UsageWindow, now int64, spent *int64) (cycle int64, exhausted bool) {
	if !validResetWindow(window) {
		return 0, false
	}
	if window.Used < 100 {
		*spent = 0
		return 0, false
	}
	if window.ResetsAt != 0 && window.ResetsAt <= now {
		return 0, false
	}
	if window.ResetsAt == 0 {
		return -1, true
	}
	return window.ResetsAt, true
}

func chooseAutomaticReset(policy controller.ResetAutomation, saved *controller.Reset, status resetSnapshot, report sdk.UsageResult, now time.Time) string {
	five, week := ordinaryResetWindows(report)
	at, lead := now.UnixMilli(), now.Add(resetExpiryLead).UnixMilli()
	fiveCycle, fiveExhausted := resetCycle(five, at, &saved.AutoFiveCycle)
	weekCycle, weekExhausted := resetCycle(week, at, &saved.AutoWeekCycle)
	// Recently acknowledged usage might still describe the window before a
	// reset made by hand or in another client.
	const refreshLag = 2 * time.Minute
	recent := func(used int64) bool { return used > now.Add(-refreshLag).UnixMilli() }
	fiveNeeded := fiveExhausted && newExhaustion(fiveCycle, saved.AutoFiveCycle) && !recent(max(saved.FiveHigh, saved.WeekHigh))
	weekNeeded := weekExhausted && newExhaustion(weekCycle, saved.AutoWeekCycle) && !recent(saved.WeekHigh)
	var fences controller.ResetExpiryFences
	if saved.ExpiryFences != nil {
		fences = *saved.ExpiryFences
	}
	fiveAvailable := status.FiveExpires > at && canSpendExpiry(fences.Five, status.FiveExpires, status.FiveExpiryCount)
	weekAvailable := status.WeekExpires > at && canSpendExpiry(fences.Week, status.WeekExpires, status.WeekExpiryCount)
	fiveExpiring := policy.FiveHour.BeforeExpiry && fiveAvailable && status.FiveExpires <= lead
	weekExpiring := policy.Weekly.BeforeExpiry && weekAvailable && status.WeekExpires <= lead

	// Spend the earliest expiring card first. For exhaustion, prefer a
	// five-hour card for a five-hour limit and a weekly card when both
	// windows need resetting (or the five-hour rule cannot supply a card).
	window := ""
	switch {
	case weekExpiring && (!fiveExpiring || status.WeekExpires <= status.FiveExpires):
		window = "WEEK"
	case fiveExpiring:
		window = "FIVE_HOUR"
	case policy.Weekly.WhenNeeded && weekNeeded && weekAvailable:
		window = "WEEK"
	case policy.FiveHour.WhenNeeded && fiveNeeded && fiveAvailable:
		window = "FIVE_HOUR"
	case policy.Weekly.WhenNeeded && fiveNeeded && weekAvailable:
		window = "WEEK"
	}
	if window != "" && fiveExhausted {
		saved.AutoFiveCycle = fiveCycle
	}
	if window == "WEEK" && weekExhausted {
		saved.AutoWeekCycle = weekCycle
	}
	return window
}
