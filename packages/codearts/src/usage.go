package codearts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

const totalCreditMetric = "usageTotalPackageCredit"
const paidDownshiftStateKey = "quota.paid-downshift"

type paidDownshiftRecord struct {
	Day           string   `json:"day"`
	RegularModels []string `json:"regular_models"`
	PaidResetsAt  *int64   `json:"paid_resets_at,omitempty"`
}

type paidDownshiftSnapshot struct {
	version    string
	versionNum uint64
	hasVersion bool
	hasRecord  bool
	models     map[string]bool
	hasExpiry  bool
	resetsAt   int64
}

func hasDurableScope(stream *sdk.Stream, scope sdk.Scope) bool {
	return stream != nil && scope.Account != "" && scope.Generation != 0
}

func readPaidDownshift(ctx context.Context, stream *sdk.Stream, today string) (paidDownshiftSnapshot, error) {
	var res sdk.StateValue
	if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: paidDownshiftStateKey}, &res); err != nil {
		return paidDownshiftSnapshot{}, err
	}
	snap := paidDownshiftSnapshot{version: res.Version}
	if !res.Found && res.Version == "" {
		snap.version = "0"
	}
	version, err := sdk.ParseUsageRevision(snap.version)
	if err != nil {
		return paidDownshiftSnapshot{}, err
	}
	snap.versionNum = version
	snap.hasVersion = true
	if !res.Found {
		return snap, nil
	}
	var saved paidDownshiftRecord
	dec := json.NewDecoder(bytes.NewReader(res.Value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&saved); err != nil {
		return paidDownshiftSnapshot{}, fmt.Errorf("malformed paid downshift state: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return paidDownshiftSnapshot{}, fmt.Errorf("malformed paid downshift state: trailing data")
	}
	if saved.Day == "" {
		return paidDownshiftSnapshot{}, fmt.Errorf("malformed paid downshift state: missing day")
	}
	if _, err := time.Parse("2006-01-02", saved.Day); err != nil {
		return paidDownshiftSnapshot{}, fmt.Errorf("malformed paid downshift state: invalid day %q", saved.Day)
	}
	if saved.Day > today {
		return paidDownshiftSnapshot{}, fmt.Errorf("paid downshift state day %q is ahead of %q", saved.Day, today)
	}
	if saved.PaidResetsAt != nil {
		if *saved.PaidResetsAt < 0 {
			return paidDownshiftSnapshot{}, fmt.Errorf("malformed paid downshift state: negative paid_resets_at %d", *saved.PaidResetsAt)
		}
		snap.hasExpiry = true
		snap.resetsAt = *saved.PaidResetsAt
	}
	if saved.Day < today {
		snap.hasExpiry = false
		snap.resetsAt = 0
		return snap, nil
	}
	models := make(map[string]bool, len(saved.RegularModels))
	for _, id := range saved.RegularModels {
		if id == "" {
			return paidDownshiftSnapshot{}, fmt.Errorf("malformed paid downshift state: empty model id")
		}
		models[id] = true
	}
	snap.hasRecord = true
	snap.models = models
	return snap, nil
}

func persistedPaidAdmitted(hasExpiry bool, resetsAt, nowMs int64) bool {
	if !hasExpiry {
		return false
	}
	if resetsAt > 0 && nowMs >= resetsAt {
		return false
	}
	return true
}

func (st *accountState) recordLatestPaidDenial(reading *dailyReadState, day string, windows []sdk.UsageWindow, nowMs int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	today := beijingDay(nowMs)
	if st.dailyRead != reading || day != today {
		return
	}
	if admitted, _ := paidWindowAvailability(windows, nowMs); !admitted {
		st.paidWindowDay = today
		st.paidWindowAdmitted = false
		st.paidWindowResetsAt = 0
	}
}

func usageResultAuthoritative(result sdk.UsageResult) bool {
	if result.Error != "" || result.AsOf != 0 || result.ReadDeferred {
		return false
	}
	ordinary := false
	for _, w := range result.Windows {
		if w.Aside {
			continue
		}
		ordinary = true
		if w.Unknown || w.Error != "" || w.AsOf != 0 {
			return false
		}
	}
	return ordinary
}

func marshalPaidDownshiftRecord(day string, models map[string]bool, hasPaidExpiry bool, paidResetsAt int64) (json.RawMessage, error) {
	sorted := make([]string, 0, len(models))
	for id := range models {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)
	rec := paidDownshiftRecord{
		Day:           day,
		RegularModels: sorted,
	}
	if hasPaidExpiry {
		resetsCopy := paidResetsAt
		rec.PaidResetsAt = &resetsCopy
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

func marshalPaidDownshift(day string, models map[string]bool, paidResetsAt int64) (json.RawMessage, error) {
	return marshalPaidDownshiftRecord(day, models, true, paidResetsAt)
}

var (
	creditMetricLabels = map[string]string{
		"usageTotalPackageCredit":    "总积分",
		"usageBasicPackageCredit":    "基础积分包",
		"usageOnDemandPackageCredit": "按需积分包",
		"usageBonusPackageCredit":    "赠送积分包",
	}
	monthlyCreditMetrics = map[string]bool{
		"usageTotalPackageCredit": true,
		"usageBasicPackageCredit": true,
	}
	packageTypeMetrics = map[string]string{
		"basic":    "usageBasicPackageCredit",
		"ondemand": "usageOnDemandPackageCredit",
		"bonus":    "usageBonusPackageCredit",
	}
)

func clampPct(val float64) float64 {
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0
	}
	if val > 100 {
		return 100
	}
	return val
}

func formatCredit(n float64) string {
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		n = 0
	}
	if n >= 1e8 {
		return fmt.Sprintf("%.1f亿", n/1e8)
	}
	if n >= 1e4 {
		return fmt.Sprintf("%.1f万", n/1e4)
	}
	return strconv.FormatInt(int64(math.Round(n)), 10)
}

func formatCount(n float64) string {
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		n = 0
	}
	if n >= 1e9 {
		return fmt.Sprintf("%.1fB", n/1e9)
	}
	if n >= 1e6 {
		return fmt.Sprintf("%.1fM", n/1e6)
	}
	if n >= 1e4 {
		return fmt.Sprintf("%.1fK", n/1e3)
	}
	return strconv.FormatInt(int64(math.Round(n)), 10)
}

func parseVendorDate(raw any) int64 {
	switch typed := raw.(type) {
	case float64:
		if typed <= 0 || math.IsNaN(typed) {
			return 0
		}
		if typed < 1e12 {
			return int64(typed * 1000)
		}
		return int64(typed)
	case string:
		s := strings.TrimSpace(typed)
		if s == "" {
			return 0
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UnixMilli()
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			if f < 1e12 {
				return int64(f * 1000)
			}
			return int64(f)
		}
	}
	return 0
}

func dailyTokenCount(raw any) (float64, bool) {
	val, ok := asFloat(raw)
	if !ok || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || math.Trunc(val) != val {
		return 0, false
	}
	return val, true
}

func usageMetricNumber(raw any) (float64, bool) {
	if s, ok := raw.(string); ok {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	f, ok := asFloat(raw)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func parseBenefitWindow(raw map[string]any, nowMs int64) *sdk.UsageWindow {
	if raw == nil {
		return nil
	}
	if ec, ok := raw["error_code"]; ok && ec != nil {
		s := fmt.Sprint(ec)
		if s != "0000" && s != "0" {
			return nil
		}
	}
	if c, ok := raw["code"]; ok && c != nil {
		s := fmt.Sprint(c)
		if s != "0000" && s != "0" {
			return nil
		}
	}
	rec := raw
	if sub, ok := raw["result"].(map[string]any); ok {
		rec = sub
	} else if sub, ok := raw["data"].(map[string]any); ok {
		rec = sub
	}
	limit, okLim := dailyTokenCount(rec["daily_token_limit"])
	amount, okAmt := dailyTokenCount(rec["daily_tokens_used"])
	if !okLim || limit <= 0 || !okAmt {
		return nil
	}
	used := math.Min(amount, limit)
	usedCopy := used
	return &sdk.UsageWindow{
		Name:     BenefitWindowLabel,
		Used:     clampPct((used / limit) * 100),
		Display:  fmt.Sprintf("%s / %s", formatCredit(used), formatCredit(limit)),
		Amount:   &usedCopy,
		Limit:    limit,
		Unit:     "tokens",
		ResetsAt: nextBeijingMidnight(nowMs),
		Span:     86400,
	}
}

func buildCreditWindow(name string, limit, remain, expiring float64, resetsAt int64) sdk.UsageWindow {
	used := math.Max(0, limit-remain)
	usedCopy := used
	pct := 0.0
	if limit > 0 {
		pct = clampPct((used / limit) * 100)
	}
	display := fmt.Sprintf("%s / %s", formatCredit(used), formatCredit(limit))
	if expiring > 0 {
		display += fmt.Sprintf(" · %s 即将过期", formatCredit(expiring))
	}
	return sdk.UsageWindow{
		Name:     name,
		Used:     pct,
		Display:  display,
		Amount:   &usedCopy,
		Limit:    limit,
		Unit:     "credits",
		ResetsAt: resetsAt,
		Aside:    name != creditMetricLabels[totalCreditMetric],
	}
}

func usageFromStatistics(raw map[string]any, station Station) (sdk.UsageResult, string) {
	if raw == nil {
		return sdk.UsageResult{Error: "CodeArts could not be parsed"}, ""
	}
	data := raw
	if codeVal, hasCode := asFloat(raw["code"]); hasCode {
		if int(codeVal) != 0 {
			return sdk.UsageResult{Error: firstOf(strField(raw, "message", "msg"), fmt.Sprintf("CodeArts code %d", int(codeVal)))}, ""
		}
		if sub, ok := raw["data"].(map[string]any); ok {
			data = sub
		}
	}
	pkg, _ := data["package"].(map[string]any)
	metrics, _ := data["metrics"].([]any)
	resetsAt := parseVendorDate(data["end_date"])
	startAt := parseVendorDate(data["start_date"])

	var windows []sdk.UsageWindow
	for _, rawItem := range metrics {
		rec, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		metricName := strField(rec, "name")
		label, ok := creditMetricLabels[metricName]
		if !ok {
			continue
		}
		limit, okLimit := usageMetricNumber(rec["package_credit_amount"])
		remain, okRemain := usageMetricNumber(rec["package_credit_remain"])
		if (!okLimit || limit <= 0) && (!okRemain || remain <= 0) {
			continue
		}
		var rAt int64
		if monthlyCreditMetrics[metricName] {
			rAt = resetsAt
		}
		if !okLimit || limit <= 0 || !okRemain || remain < 0 {
			var windowLimit float64
			if okLimit && limit > 0 {
				windowLimit = limit
			}
			windows = append(windows, sdk.UsageWindow{
				Name:     label,
				Display:  "用量未知",
				Limit:    windowLimit,
				Unit:     "credits",
				ResetsAt: rAt,
				Unknown:  true,
				Aside:    label != creditMetricLabels[totalCreditMetric],
			})
			continue
		}
		expiring, okExpiring := usageMetricNumber(rec["package_credit_expiring_amount"])
		if !okExpiring || expiring < 0 {
			expiring = 0
		}
		windows = append(windows, buildCreditWindow(label, limit, remain, expiring, rAt))
	}

	totalLabel := creditMetricLabels[totalCreditMetric]
	slices.SortStableFunc(windows, func(a, b sdk.UsageWindow) int {
		if a.Name == totalLabel && b.Name != totalLabel {
			return -1
		}
		if b.Name == totalLabel && a.Name != totalLabel {
			return 1
		}
		return 0
	})

	isTokenPackage, _ := pkg["is_token_package"].(bool)
	if isTokenPackage {
		gated := false
		for _, w := range windows {
			if !w.Aside {
				gated = true
				break
			}
		}
		formatFn := formatCount
		if station.ID == "mainland" {
			formatFn = formatCredit
		}
		tokCount := 0
		for _, rawItem := range metrics {
			rec, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			limit, okLimit := usageMetricNumber(rec["package_token_amount"])
			if !okLimit || limit <= 0 {
				continue
			}
			var span int64
			if resetsAt > 0 && startAt > 0 && resetsAt > startAt {
				span = (resetsAt - startAt) / 1000
			}
			used, okUsed := usageMetricNumber(rec["usage_token_num"])
			if !okUsed || used < 0 {
				windows = append(windows, sdk.UsageWindow{
					Name:     "Tokens",
					Display:  "用量未知",
					Limit:    limit,
					Unit:     "tokens",
					ResetsAt: resetsAt,
					Span:     span,
					Unknown:  true,
					Aside:    gated || tokCount > 0,
				})
				tokCount++
				continue
			}
			usedCopy := used
			windows = append(windows, sdk.UsageWindow{
				Name:     "Tokens",
				Used:     clampPct((used / limit) * 100),
				Display:  fmt.Sprintf("%s / %s", formatFn(used), formatFn(limit)),
				Amount:   &usedCopy,
				Limit:    limit,
				Unit:     "tokens",
				ResetsAt: resetsAt,
				Span:     span,
				Aside:    gated || tokCount > 0,
			})
			tokCount++
		}
	}

	result := sdk.UsageResult{Windows: windows}
	if isTokenPackage {
		return result, "该账号无 token 额度"
	}
	return result, "该账号无积分额度"
}

func paidWindowAvailability(windows []sdk.UsageWindow, nowMs int64) (admitted bool, resetsAt int64) {
	hasUnbounded := false
	for _, w := range windows {
		if w.Aside || w.Unknown || w.Error != "" || w.AsOf != 0 || w.Limit <= 0 || w.Used >= 100 {
			continue
		}
		if w.ResetsAt > 0 && w.ResetsAt <= nowMs {
			continue
		}
		admitted = true
		if w.ResetsAt == 0 {
			hasUnbounded = true
			resetsAt = 0
		} else if !hasUnbounded && w.ResetsAt > resetsAt {
			resetsAt = w.ResetsAt
		}
	}
	return admitted, resetsAt
}

func paidWindowConfirmedExhausted(windows []sdk.UsageWindow, nowMs int64) bool {
	for _, w := range windows {
		if w.Aside || w.Unknown || w.Error != "" || w.AsOf != 0 || w.Limit <= 0 {
			continue
		}
		if w.ResetsAt > 0 && w.ResetsAt <= nowMs {
			continue
		}
		if w.Used >= 100 {
			return true
		}
	}
	return false
}

func benefitUsageWindows(windows []sdk.UsageWindow, benefit *sdk.UsageWindow, benefitIDs []string, benefitSetKnown bool, downshifted map[string]bool) []sdk.UsageWindow {
	aliasSet := map[string]bool{}
	if benefitSetKnown {
		for _, id := range benefitIDs {
			aliasSet[benefitModelID(id)] = true
		}
	} else {
		for _, id := range benefitModelFallback {
			aliasSet[benefitModelID(id)] = true
		}
		for id := range downshifted {
			aliasSet[benefitModelID(id)] = true
		}
	}
	var aliases []string
	if len(aliasSet) > 0 {
		aliases = make([]string, 0, len(aliasSet))
		for alias := range aliasSet {
			aliases = append(aliases, alias)
		}
		slices.Sort(aliases)
		for idx := range windows {
			windows[idx].NotModels = append([]string(nil), aliases...)
		}
	}

	var dailyModels []string
	if benefitSetKnown {
		for _, id := range benefitIDs {
			if !downshifted[id] {
				dailyModels = append(dailyModels, id)
			}
		}
		dailyModels = append(dailyModels, aliases...)
	} else {
		for _, id := range benefitModelFallback {
			if !downshifted[id] {
				dailyModels = append(dailyModels, id)
			}
		}
		dailyModels = append(dailyModels, aliases...)
	}
	slices.Sort(dailyModels)

	if benefit != nil && len(dailyModels) > 0 {
		bw := *benefit
		bw.Models = dailyModels
		if !benefitSetKnown {
			bw.Aside = true
		}
		windows = append(windows, bw)
	} else if len(aliases) > 0 && (benefitSetKnown || len(windows) > 0 || len(downshifted) > 0) {
		windows = append(windows, sdk.UsageWindow{
			Name:    BenefitWindowLabel,
			Models:  dailyModels,
			Display: "用量未知",
			Aside:   true,
		})
	}

	return windows
}

func (owner *module) codeArtsUsage(ctx context.Context, stream *sdk.Stream, scope sdk.Scope, cred CodeArtsCredential, st *accountState) sdk.UsageResult {
	station := owner.stationOf(&cred)
	at := owner.options.Now().UnixMilli()
	day := beijingDay(at)
	reading := &dailyReadState{Day: day, Fresh: false}
	st.mu.Lock()
	st.dailyRead = reading
	advertisedKnown := st.hasBenefitSet
	advertisedGen := st.benefitModelsGen
	advertised := make([]string, 0, len(st.benefitModels))
	for id := range st.benefitModels {
		advertised = append(advertised, id)
	}
	st.mu.Unlock()

	defer func() {
		st.mu.Lock()
		if st.dailyRead == reading {
			st.dailyRead = nil
			if !reading.Fresh && st.daily != nil && st.daily.Day == reading.Day && st.daily.Fresh {
				stale := *st.daily
				stale.Fresh = false
				st.daily = &stale
			}
		}
		st.mu.Unlock()
	}()

	durable := hasDurableScope(stream, scope)
	var readDay string
	var persisted paidDownshiftSnapshot
	var persistedErr error
	if durable {
		readDay = day
		persisted, persistedErr = readPaidDownshift(ctx, stream, readDay)
		if persistedErr != nil && ctx.Err() != nil {
			return sdk.UsageResult{
				Error:        persistedErr.Error(),
				ReadDeferred: true,
			}
		}
	}

	statsURL := strings.TrimRight(station.Snap, "/") + "/snap-manager/v1/statistics/plugin"
	status, statsText, ok := owner.signedRead(ctx, stream, statsURL, cred, map[string]string{
		"Agent-Type": "PromptCenter",
		"X-Language": "zh-cn",
	})
	if !ok || status < 200 || status >= 300 {
		return sdk.UsageResult{Error: "CodeArts answered an error"}
	}
	var statsObj map[string]any
	_ = json.Unmarshal([]byte(statsText), &statsObj)
	if durable && persistedErr != nil {
		result, _ := usageFromStatistics(statsObj, station)
		if result.Error != "" {
			return result
		}
		st.recordLatestPaidDenial(reading, day, result.Windows, owner.options.Now().UnixMilli())
		return sdk.UsageResult{
			Error:        persistedErr.Error(),
			ReadDeferred: true,
		}
	}

	var measured *sdk.UsageWindow
	if station.OpenGW != "" {
		claimed := false
		if len(advertised) > 0 {
			claimed = owner.ensureBenefitClaimed(ctx, stream, cred, st)
			if claimed {
				st.mu.Lock()
				if st.hasBenefitSet && st.benefitModelsGen == advertisedGen {
					active := make(map[string]bool, len(advertised))
					for _, id := range advertised {
						active[id] = true
					}
					st.benefit = active
					st.hasActiveBen = true
				}
				st.mu.Unlock()
			}
		}
		if !advertisedKnown || claimed {
			balURL := strings.TrimRight(station.OpenGW, "/") + "/api/v1/user/tokens/balance"
			bStatus, bText, bOK := owner.signedRead(ctx, stream, balURL, cred, nil)
			if bOK && bStatus >= 200 && bStatus < 300 {
				var bObj map[string]any
				if json.Unmarshal([]byte(bText), &bObj) == nil {
					measured = parseBenefitWindow(bObj, at)
				}
			}
		}
	}

	result, emptyReason := usageFromStatistics(statsObj, station)
	if result.Error != "" {
		return result
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	nowMs := owner.options.Now().UnixMilli()
	today := beijingDay(nowMs)
	sameDay := day == today
	if st.dailyRead != reading {
		return sdk.UsageResult{
			Error:        "CodeArts usage read superseded by a newer read",
			ReadDeferred: true,
		}
	}
	persistedFresh := durable && persistedErr == nil && readDay == today
	if persistedFresh && !st.applyPersistedPaidDownshiftLocked(scope.Generation, today, persisted) {
		return sdk.UsageResult{
			Error:        "CodeArts paid admission changed during usage read",
			ReadDeferred: true,
		}
	}
	latest := st.dailyRead == reading && sameDay
	paidAdmitted, paidResetsAt := false, int64(0)
	paidConfirmedExhausted := false
	if latest {
		paidAdmitted, paidResetsAt = paidWindowAvailability(result.Windows, nowMs)
		paidConfirmedExhausted = paidWindowConfirmedExhausted(result.Windows, nowMs)
		st.paidWindowDay = today
		st.paidWindowAdmitted = paidAdmitted
		st.paidWindowResetsAt = paidResetsAt
	}
	var current *dailyReadState
	if st.daily != nil && st.daily.Day == today {
		current = st.daily
	}
	sameCatalog := st.hasBenefitSet == advertisedKnown && st.benefitModelsGen == advertisedGen
	currentKnown := st.hasBenefitSet
	currentBenefitIDs := make([]string, 0, len(st.benefitModels))
	for id := range st.benefitModels {
		currentBenefitIDs = append(currentBenefitIDs, id)
	}
	var confirmed *sdk.UsageWindow
	if latest && sameCatalog {
		confirmed = measured
	}
	var chosen *sdk.UsageWindow
	if confirmed != nil {
		chosen = confirmed
	} else if current != nil {
		chosen = current.Window
	}
	fresh := confirmed != nil || (!latest && current != nil && current.Fresh)
	var displayBenefit *sdk.UsageWindow
	if chosen != nil {
		copied := *chosen
		if !fresh && !strings.HasPrefix(copied.Display, "上次已知：") {
			copied.Display = "上次已知：" + copied.Display
		}
		displayBenefit = &copied
	}

	wantDownshift := map[string]bool{}
	if paidAdmitted && (!durable || persistedErr == nil) {
		if fresh && currentKnown && st.hasRegular && displayBenefit != nil && !displayBenefit.Unknown && displayBenefit.AsOf == 0 && displayBenefit.Used >= 100 {
			for _, id := range currentBenefitIDs {
				if st.regular[id] {
					wantDownshift[id] = true
				}
			}
		}
		if st.paidDownshiftGen == scope.Generation && st.paidDownshiftDay == today {
			if currentKnown {
				for _, id := range currentBenefitIDs {
					if st.paidDownshiftModels[id] && ((st.hasRegular && st.regular[id]) || (!st.hasRegular && st.paidDownshiftStoredRegular[id])) {
						wantDownshift[id] = true
					}
				}
			} else {
				for id := range st.paidDownshiftStoredRegular {
					if !st.hasRegular || st.regular[id] {
						wantDownshift[id] = true
					}
				}
			}
		}
	}
	// A fresh exhaustion observation advances the version even when the
	// stored record already denies paid admission. An older read that saw
	// headroom under that version must not be allowed to restore admission.
	revokePaid := latest && !paidAdmitted && durable &&
		(persistedPaidAdmitted(persisted.hasExpiry, persisted.resetsAt, nowMs) ||
			(station.OpenGW != "" && paidConfirmedExhausted))
	readmitPaid := latest && paidAdmitted && durable && persistedFresh &&
		persisted.hasRecord && (!persisted.hasExpiry || persisted.resetsAt != paidResetsAt)
	var downshifted map[string]bool
	if len(wantDownshift) > 0 {
		if durable {
			if persistedFresh {
				needPersist := false
				for id := range wantDownshift {
					if !persisted.models[id] {
						needPersist = true
						break
					}
				}
				if !needPersist && (!persisted.hasExpiry || persisted.resetsAt != paidResetsAt) {
					needPersist = true
				}
				if needPersist {
					merged := make(map[string]bool, len(persisted.models)+len(wantDownshift))
					if !readmitPaid {
						for id := range persisted.models {
							merged[id] = true
						}
					}
					for id := range wantDownshift {
						merged[id] = true
					}
					if payload, mErr := marshalPaidDownshift(today, merged, paidResetsAt); mErr == nil {
						result.StateCAS = &sdk.StateCASRequest{
							Key:     paidDownshiftStateKey,
							Version: persisted.version,
							Value:   payload,
						}
						downshifted = wantDownshift
					}
				} else {
					downshifted = wantDownshift
				}
			}
		} else {
			st.mergePaidDownshiftLocked(scope.Generation, today, wantDownshift, false, false, true, paidResetsAt)
			downshifted = wantDownshift
		}
	} else if readmitPaid {
		if payload, mErr := marshalPaidDownshift(today, nil, paidResetsAt); mErr == nil {
			result.StateCAS = &sdk.StateCASRequest{
				Key:     paidDownshiftStateKey,
				Version: persisted.version,
				Value:   payload,
			}
		}
	} else if revokePaid {
		if !persistedFresh {
			return sdk.UsageResult{
				Error:        "CodeArts paid admission revocation deferred",
				ReadDeferred: true,
			}
		}
		payload, mErr := marshalPaidDownshiftRecord(today, persisted.models, false, 0)
		if mErr != nil {
			return sdk.UsageResult{
				Error:        "CodeArts paid admission revocation failed: " + mErr.Error(),
				ReadDeferred: true,
			}
		}
		result.StateCAS = &sdk.StateCASRequest{
			Key:     paidDownshiftStateKey,
			Version: persisted.version,
			Value:   payload,
		}
	}

	if station.OpenGW != "" {
		result.Windows = benefitUsageWindows(result.Windows, displayBenefit, currentBenefitIDs, currentKnown, downshifted)
	}
	if len(result.Windows) == 0 {
		if revokePaid {
			return sdk.UsageResult{
				Error:        emptyReason,
				ReadDeferred: true,
			}
		}
		result.Error = emptyReason
		result.StateCAS = nil
		return result
	}
	if revokePaid && !usageResultAuthoritative(result) {
		return sdk.UsageResult{
			Error:        "CodeArts paid admission revocation requires a fresh usage result",
			ReadDeferred: true,
		}
	}
	if result.StateCAS != nil && !usageResultAuthoritative(result) {
		result.StateCAS = nil
	}
	if persistedFresh && station.OpenGW != "" && result.StateCAS == nil {
		result.StateCheck = &sdk.StateVersionCheck{Key: paidDownshiftStateKey, Version: persisted.version}
	}
	if confirmed != nil {
		reading.Window = confirmed
		reading.Fresh = true
		st.daily = reading
	}
	return result
}

func round2(n float64) float64 {
	return math.Round(n*100) / 100
}

func formatFloatCompact(n float64) string {
	return strconv.FormatFloat(n, 'f', -1, 64)
}

func (owner *module) officeAceUsage(ctx context.Context, stream *sdk.Stream, cred CodeArtsCredential) sdk.UsageResult {
	if !cred.ValidSTS() {
		return sdk.UsageResult{Error: "OfficeAce 订阅查询需要有效的华为云 STS 凭据"}
	}
	target := strings.TrimRight(owner.options.Endpoints.OASubscriptionBase, "/") + OASubscriptionPath
	status, text, ok := owner.officeAceSigned(ctx, stream, cred, target, http.MethodGet, nil)
	if !ok {
		detail := strings.TrimSpace(text)
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return sdk.UsageResult{Error: fmt.Sprintf("订阅查询失败：HTTP %d %s", status, detail)}
	}
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil || doc == nil {
		return sdk.UsageResult{Error: "订阅查询失败：响应不是 JSON"}
	}
	nowMs := owner.options.Now().UnixMilli()
	var (
		windows         []sdk.UsageWindow
		aggregateAmount float64
		aggregateLimit  float64
		expiredLimit    float64
	)
	if skus, ok := doc["skus"].([]any); ok {
		for _, rawSKU := range skus {
			sku, ok := rawSKU.(map[string]any)
			if !ok {
				continue
			}
			isTrial := strings.HasSuffix(strField(sku, "sku_code"), ".trial")
			skuName := firstOf(strField(sku, "sku_name"), "套餐")
			quotas, _ := sku["quotas"].([]any)
			for _, rawQ := range quotas {
				q, ok := rawQ.(map[string]any)
				if !ok || strField(q, "sku_attr_code") != "officeace_points" {
					continue
				}
				total, okTotal := asFloat(q["sku_value"])
				if !okTotal || total <= 0 {
					continue
				}
				usedVal, _ := asFloat(q["current_value"])
				amount := math.Min(total, math.Max(0, usedVal))
				remaining := total - amount
				var expiresAt int64
				if !isTrial {
					expiresAt = parseVendorDate(sku["expired_time"])
					if expiresAt == 0 {
						expiresAt = parseVendorDate(q["expired_time"])
					}
				}
				expired := expiresAt > 0 && expiresAt <= nowMs
				if expired {
					expiredLimit += total
				} else {
					aggregateAmount += amount
					aggregateLimit += total
				}
				w := sdk.UsageWindow{
					Name:     fmt.Sprintf("%s · 剩 %s", skuName, formatFloatCompact(round2(remaining))),
					Used:     clampPct(math.Round((amount / total) * 100)),
					Display:  fmt.Sprintf("%s / %s", formatFloatCompact(round2(remaining)), formatFloatCompact(round2(total))),
					Unit:     "积分",
					ResetsAt: expiresAt,
					Aside:    true,
				}
				if !expired {
					amtCopy := amount
					w.Amount = &amtCopy
					w.Limit = total
				}
				windows = append(windows, w)
			}
		}
	}
	if bonuses, ok := doc["bonus_skus"].([]any); ok {
		for _, rawBonus := range bonuses {
			b, ok := rawBonus.(map[string]any)
			if !ok {
				continue
			}
			points, okPts := asFloat(b["points"])
			if !okPts || points <= 0 {
				continue
			}
			usedVal, _ := asFloat(b["current_value"])
			amount := math.Min(points, math.Max(0, usedVal))
			remaining := points - amount
			expiresAt := parseVendorDate(b["expired_time"])
			expired := expiresAt > 0 && expiresAt <= nowMs
			if expired {
				expiredLimit += points
			} else {
				aggregateAmount += amount
				aggregateLimit += points
			}
			w := sdk.UsageWindow{
				Name:     fmt.Sprintf("%s · 剩 %s", firstOf(strField(b, "activity_name"), "活动奖励"), formatFloatCompact(round2(remaining))),
				Used:     clampPct(math.Round((amount / points) * 100)),
				Display:  fmt.Sprintf("%s / %s", formatFloatCompact(round2(remaining)), formatFloatCompact(round2(points))),
				Unit:     "积分",
				ResetsAt: expiresAt,
				Aside:    true,
			}
			if !expired {
				amtCopy := amount
				w.Amount = &amtCopy
				w.Limit = points
			}
			windows = append(windows, w)
		}
	}

	active := aggregateLimit > 0
	rawLimit := expiredLimit
	if active {
		rawLimit = aggregateLimit
	}
	if rawLimit > 0 {
		rawAmount := rawLimit
		if active {
			rawAmount = math.Min(rawLimit, aggregateAmount)
		}
		rawRemaining := math.Max(0, rawLimit-rawAmount)
		roundedLimit := round2(rawLimit)
		limit := roundedLimit
		amount := math.Min(limit, round2(rawAmount))
		remaining := round2(math.Max(0, limit-amount))
		if roundedLimit == 0 {
			limit = rawLimit
			amount = rawAmount
			remaining = rawRemaining
		}
		amtCopy := amount
		totalWin := sdk.UsageWindow{
			Name:    fmt.Sprintf("总积分 · 剩 %s", formatFloatCompact(remaining)),
			Used:    clampPct(math.Round((rawAmount / rawLimit) * 100)),
			Display: fmt.Sprintf("%s / %s", formatFloatCompact(remaining), formatFloatCompact(limit)),
			Unit:    "积分",
			Amount:  &amtCopy,
			Limit:   limit,
		}
		windows = append([]sdk.UsageWindow{totalWin}, windows...)
	}
	return sdk.UsageResult{Windows: windows}
}

func (owner *module) usage(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
	var request sdk.UsageRequest
	if len(call.Params) > 0 && decodeObject(call.Params, &request) != nil {
		return nil, invalid("Invalid usage request")
	}
	if request.Revision != "" {
		if _, err := sdk.ParseUsageRevision(request.Revision); err != nil {
			return nil, invalid("Usage requires a canonical host revision")
		}
	}
	provider := firstOf(call.Scope.Provider, CodeArtsProvider)
	rawCreds := call.Auth
	if !nonempty(rawCreds) {
		rawCreds = request.Credentials
	}
	var cred CodeArtsCredential
	if decodeObject(rawCreds, &cred) != nil {
		return nil, unauthenticated("Missing credentials")
	}
	if provider == OfficeAceProvider {
		result := owner.officeAceUsage(ctx, stream, cred)
		result.Revision = request.Revision
		return result, nil
	}
	if !cred.ValidSTS() {
		return nil, unauthenticated("Invalid CodeArts credentials")
	}
	id, _ := AccountIdentityOf(cred)
	st := owner.stateFor(firstOf(call.Scope.Account, id, cred.AccessKeyID), call.Scope.Generation)
	result := owner.codeArtsUsage(ctx, stream, call.Scope, cred, st)
	result.Revision = request.Revision
	return result, nil
}

func (owner *module) snapRequest(ctx context.Context, stream *sdk.Stream, method, targetURL string, cred CodeArtsCredential, payload any) (ok bool, code int, data any, msg string) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return false, 0, nil, err.Error()
		}
	}
	signed, err := SignRequestHuawei(cred.AccessKeyID, cred.SecretAccessKey, cred.SecurityToken, method, targetURL, body, nil, sdkDateStamp(owner.options.Now()))
	if err != nil {
		return false, 0, nil, err.Error()
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(reqCtx, method, targetURL, reader)
	for k, v := range signed {
		if !strings.EqualFold(k, "host") {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Agent-Type", "PromptCenter")
	req.Header.Set("X-Language", "zh-cn")
	resp, err := owner.doHTTP(reqCtx, stream, req)
	if err != nil {
		return false, 0, nil, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, resp.StatusCode, nil, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return false, 0, nil, "the answer could not be read"
	}
	if codeVal, hasCode := asFloat(doc["code"]); hasCode && int(codeVal) != 0 {
		return false, int(codeVal), nil, firstOf(strField(doc, "message", "msg"), fmt.Sprintf("code %d", int(codeVal)))
	}
	if d, exists := doc["data"]; exists {
		return true, 0, d, ""
	}
	return true, 0, doc, ""
}
