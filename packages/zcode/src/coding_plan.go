package zcode

import (
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

const codingPlanHoldDuration = 10 * time.Minute
const codingPlanSignIn = "Gift plans require a ZCode app or browser sign-in."
const codingPlanKeyHelp = "ZCode refused this key's coding plan (1113). " + codingPlanSignIn
const codingPlanSignInSuffix = " — " + codingPlanSignIn

type codingPlanKey struct {
	account    string
	generation uint64
}

func legacyCodingPlanKey(account Credentials, scope sdk.Scope) codingPlanKey {
	if account.Kind != "legacy-key" || account.Organization != "" {
		return codingPlanKey{}
	}
	return codingPlanKey{account: account.AccountID(), generation: scope.Generation}
}

func (state *instance) codingPlanHold(key codingPlanKey) time.Time {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.codingPlanHolds[key]
}

func (state *instance) noteCodingPlanHold(key codingPlanKey, now time.Time) {
	state.mu.Lock()
	defer state.mu.Unlock()
	for id, until := range state.codingPlanHolds {
		if !now.Before(until) {
			delete(state.codingPlanHolds, id)
		}
	}
	if len(state.codingPlanHolds) < 4096 {
		state.codingPlanHolds[key] = now.Add(codingPlanHoldDuration)
	}
}

func (state *instance) clearCodingPlanHold(key codingPlanKey, observed time.Time, report sdk.UsageResult) {
	if observed.IsZero() || report.Error != "" {
		return
	}
	for _, window := range report.Windows {
		if !window.Aside && !window.Unknown && window.Error == "" {
			state.mu.Lock()
			if state.codingPlanHolds[key] == observed {
				delete(state.codingPlanHolds, key)
			}
			state.mu.Unlock()
			return
		}
	}
}
