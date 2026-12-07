package sharing

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	fiveHourWindow = 5 * time.Hour
	weeklyWindow   = 7 * 24 * time.Hour
)

// Observation is one read of a connection's account-wide quota. Remaining values are
// percentages; reset times are Unix milliseconds, 0 when the window has not started.
type Observation struct {
	ObservedAt        int64   `json:"observed_at"`
	FiveHourRemaining float64 `json:"five_hour_remaining"`
	FiveHourResetAt   int64   `json:"five_hour_reset_at"`
	WeeklyRemaining   float64 `json:"weekly_remaining"`
	WeeklyResetAt     int64   `json:"weekly_reset_at"`
}

// Reading is an observation with the share of each window used by non-owners.
type Reading struct {
	Observation
	OthersFiveHourUsed float64 `json:"others_five_hour_used"`
	OthersWeeklyUsed   float64 `json:"others_weekly_used"`
}

func validPercentValue(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 100
}

func currentWindow(resetAt int64, remaining float64, nowMS int64) bool {
	return resetAt > nowMS || (resetAt == 0 && remaining == 100)
}

// Allows reports whether non-owners may borrow the connection now. Every doubt fails
// closed: a missing, stale, future, reset, malformed, or over-limit reading refuses.
func (r Reading) Allows(fiveHourLimit, weeklyLimit int, maxAge time.Duration, now time.Time) bool {
	nowMS := now.UnixMilli()
	return r.ObservedAt > 0 && r.ObservedAt <= nowMS && nowMS-r.ObservedAt < maxAge.Milliseconds() &&
		currentWindow(r.FiveHourResetAt, r.FiveHourRemaining, nowMS) &&
		currentWindow(r.WeeklyResetAt, r.WeeklyRemaining, nowMS) &&
		validPercentValue(r.FiveHourRemaining) && validPercentValue(r.WeeklyRemaining) &&
		validPercentValue(r.OthersFiveHourUsed) && validPercentValue(r.OthersWeeklyUsed) &&
		r.OthersFiveHourUsed < float64(fiveHourLimit) && r.OthersWeeklyUsed < float64(weeklyLimit)
}

type claudeUsageWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    string   `json:"resets_at"`
}

// parseClaudeUsage reads the five_hour and seven_day windows of Claude's
// /api/oauth/usage response. Utilization there is a used percentage.
func parseClaudeUsage(raw []byte, nowMS int64) (Observation, error) {
	var payload struct {
		FiveHour *claudeUsageWindow `json:"five_hour"`
		SevenDay *claudeUsageWindow `json:"seven_day"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Observation{}, err
	}
	obs := Observation{ObservedAt: nowMS}
	var err error
	if obs.FiveHourRemaining, obs.FiveHourResetAt, err = claudeWindow(payload.FiveHour); err != nil {
		return Observation{}, err
	}
	if obs.WeeklyRemaining, obs.WeeklyResetAt, err = claudeWindow(payload.SevenDay); err != nil {
		return Observation{}, err
	}
	return obs, nil
}

func claudeWindow(window *claudeUsageWindow) (remaining float64, resetAt int64, err error) {
	if window == nil || window.Utilization == nil {
		return 0, 0, errors.New("claude usage is missing a window")
	}
	remaining = 100 - math.Min(math.Max(*window.Utilization, 0), 100)
	if window.ResetsAt == "" {
		// Claude can report a full window before it has started.
		if remaining != 100 {
			return 0, 0, errors.New("claude usage window has no reset time")
		}
		return remaining, 0, nil
	}
	reset, err := time.Parse(time.RFC3339Nano, window.ResetsAt)
	if err != nil {
		return 0, 0, err
	}
	return remaining, reset.UnixMilli(), nil
}

// parseUnifiedHeaders reads Anthropic's unified rate-limit headers, which carry
// utilization as a fraction and resets as Unix seconds. Both windows must be present.
func parseUnifiedHeaders(headers http.Header, nowMS int64) (Observation, bool) {
	fiveRemaining, fiveReset, okFive := unifiedWindow(headers, "5h")
	weekRemaining, weekReset, okWeek := unifiedWindow(headers, "7d")
	if !okFive || !okWeek {
		return Observation{}, false
	}
	return Observation{
		ObservedAt:        nowMS,
		FiveHourRemaining: fiveRemaining,
		FiveHourResetAt:   fiveReset,
		WeeklyRemaining:   weekRemaining,
		WeeklyResetAt:     weekReset,
	}, true
}

func unifiedWindow(headers http.Header, window string) (float64, int64, bool) {
	prefix := "Anthropic-Ratelimit-Unified-" + window + "-"
	utilization, err := strconv.ParseFloat(strings.TrimSpace(headers.Get(prefix+"Utilization")), 64)
	if err != nil || math.IsNaN(utilization) || utilization < 0 {
		return 0, 0, false
	}
	reset, err := strconv.ParseInt(strings.TrimSpace(headers.Get(prefix+"Reset")), 10, 64)
	if err != nil || reset <= 0 {
		return 0, 0, false
	}
	return 100 - math.Min(utilization*100, 100), reset * 1000, true
}

// attribute computes the share of each window used by non-owners: the window's used
// percentage scaled by the non-owners' share of its request cost.
func attribute(obs Observation, share func(fromMS int64) float64) Reading {
	reading := Reading{Observation: obs}
	if obs.FiveHourResetAt != 0 {
		reading.OthersFiveHourUsed = (100 - obs.FiveHourRemaining) * share(obs.FiveHourResetAt-fiveHourWindow.Milliseconds())
	}
	if obs.WeeklyResetAt != 0 {
		reading.OthersWeeklyUsed = (100 - obs.WeeklyRemaining) * share(obs.WeeklyResetAt-weeklyWindow.Milliseconds())
	}
	return reading
}

// refreshDue follows OMC's shared-connection cadence: at most one attempt a minute,
// then a read when the last one is older than interval or a window has reset since.
func refreshDue(obs Observation, lastAttemptMS, nowMS int64, interval time.Duration) bool {
	if nowMS-lastAttemptMS < time.Minute.Milliseconds() {
		return false
	}
	if nowMS-obs.ObservedAt >= interval.Milliseconds() {
		return true
	}
	for _, reset := range []int64{obs.FiveHourResetAt, obs.WeeklyResetAt} {
		if reset > obs.ObservedAt && reset <= nowMS {
			return true
		}
	}
	return false
}
