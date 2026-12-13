package main

import (
	"cmp"
	"encoding/json"
	"time"
)

// The usage endpoint has returned both snake_case and camelCase fields.
type codexFlags struct {
	Allowed      *bool `json:"allowed"`
	LimitReached bool  `json:"limit_reached"`
	ReachedCamel bool  `json:"limitReached"`
}

func (f codexFlags) blocked() bool {
	return f.Allowed != nil && !*f.Allowed || f.LimitReached || f.ReachedCamel
}

type codexWindow struct {
	codexFlags
	Used         *float64 `json:"used_percent"`
	UsedCamel    *float64 `json:"usedPercent"`
	Seconds      *int64   `json:"limit_window_seconds"`
	SecondsCamel *int64   `json:"limitWindowSeconds"`
	At           *int64   `json:"reset_at"`
	AtCamel      *int64   `json:"resetAt"`
	After        *int64   `json:"reset_after_seconds"`
	AfterCamel   *int64   `json:"resetAfterSeconds"`
}

type codexLimit struct {
	codexFlags
	Primary        *codexWindow `json:"primary_window"`
	PrimaryCamel   *codexWindow `json:"primaryWindow"`
	Secondary      *codexWindow `json:"secondary_window"`
	SecondaryCamel *codexWindow `json:"secondaryWindow"`
}

func parseCodexQuota(raw []byte, now time.Time) (quotaSnapshot, error) {
	var doc struct {
		Plan       string      `json:"plan_type"`
		PlanCamel  string      `json:"planType"`
		Limit      *codexLimit `json:"rate_limit"`
		LimitCamel *codexLimit `json:"rateLimit"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return quotaSnapshot{}, &quotaError{code: "invalid_quota_json"}
	}
	limit := cmp.Or(doc.Limit, doc.LimitCamel)
	if limit == nil {
		return quotaSnapshot{}, &quotaError{code: "invalid_codex_rate_limit"}
	}
	s := quotaSnapshot{Provider: "codex", PlanType: cmp.Or(doc.Plan, doc.PlanCamel), Blocked: limit.blocked()}
	windows := [2]*codexWindow{cmp.Or(limit.Primary, limit.PrimaryCamel), cmp.Or(limit.Secondary, limit.SecondaryCamel)}
	// An explicit denial must replace a cached success even without a countdown.
	for _, w := range windows {
		if w != nil {
			used := cmp.Or(w.Used, w.UsedCamel)
			s.Blocked = s.Blocked || w.blocked() || used != nil && *used == 100
		}
	}
	for i, raw := range windows {
		if raw == nil {
			continue
		}
		w, short, ok := raw.parse(now, i == 0)
		if !ok {
			if s.Blocked {
				continue
			}
			return quotaSnapshot{}, &quotaError{code: "invalid_codex_window"}
		}
		if short {
			s.FiveHour = &w
		} else if s.Weekly.ResetsAt == nil {
			s.Weekly = w
		} else {
			// Rank by the earlier reset, but enforce both limits.
			if w.ResetsAt.Before(*s.Weekly.ResetsAt) {
				w, s.Weekly = s.Weekly, w
			}
			s.OtherLong = &w
		}
	}
	if !s.Blocked && s.Weekly.ResetsAt == nil {
		return quotaSnapshot{}, &quotaError{code: "invalid_codex_weekly_window"}
	}
	return s, nil
}

func (w codexWindow) parse(now time.Time, primary bool) (quotaWindow, bool, bool) {
	const day = 24 * 60 * 60
	short := primary
	if seconds := cmp.Or(w.Seconds, w.SecondsCamel); seconds != nil {
		short = *seconds == 5*60*60
		if !short && *seconds != 7*day && (*seconds < 28*day || *seconds > 31*day) {
			return quotaWindow{}, false, false
		}
	}
	window := quotaWindow{Utilization: cmp.Or(w.Used, w.UsedCamel)}
	at, after := cmp.Or(w.At, w.AtCamel), cmp.Or(w.After, w.AfterCamel)
	// Reject milliseconds and overflowing durations before conversion.
	if at != nil && *at > 0 {
		if *at > now.Unix()+32*day {
			return quotaWindow{}, false, false
		}
		reset := time.Unix(*at, 0).UTC()
		window.ResetsAt = &reset
	} else if after != nil {
		if *after < 0 || *after > 32*day {
			return quotaWindow{}, false, false
		}
		// Keep the endpoint's second precision so response latency cannot break ties.
		reset := now.Truncate(time.Second).Add(time.Duration(*after) * time.Second)
		window.ResetsAt = &reset
	}
	return window, short, validateWindow(&window, !short)
}
