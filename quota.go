package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	codexUsageURL  = "https://chatgpt.com/backend-api/wham/usage"
)
const maxUsageBytes = 128 * 1024

type credential struct {
	Type         string `json:"type"`
	AccessToken  string `json:"access_token"`
	AccountUUID  string `json:"account_uuid"`
	AccountID    string `json:"account_id"`
	Organization string `json:"organization_uuid"`
	Disabled     bool   `json:"disabled"`
	ProxyURL     string `json:"proxy_url"`
	BaseURL      string `json:"base_url"`
}

type accountIdentity struct {
	uuid, id, organization string
	tokenHash              [sha256.Size]byte
}

func (c credential) identity() accountIdentity {
	key := accountIdentity{uuid: c.AccountUUID, id: c.AccountID, organization: c.Organization}
	if c.AccountUUID == "" && c.AccountID == "" {
		key.tokenHash = sha256.Sum256([]byte(c.AccessToken))
	}
	return key
}

type quotaWindow struct {
	Utilization *float64   `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
}

type quotaSnapshot struct {
	Provider  string          `json:"provider"`
	Weekly    quotaWindow     `json:"seven_day"`
	OtherLong *quotaWindow    `json:"other_long,omitempty"`
	Blocked   bool            `json:"blocked,omitempty"`
	FiveHour  *quotaWindow    `json:"five_hour,omitempty"`
	Sonnet    *quotaWindow    `json:"seven_day_sonnet,omitempty"`
	Opus      *quotaWindow    `json:"seven_day_opus,omitempty"`
	PlanType  string          `json:"plan_type,omitempty"`
	ReadAt    time.Time       `json:"read_at"`
	Identity  accountIdentity `json:"-"`
}

func validateWindow(w *quotaWindow, required bool) bool {
	if w == nil {
		return !required
	}
	if w.Utilization == nil || math.IsNaN(*w.Utilization) || *w.Utilization < 0 || *w.Utilization > 100 {
		return false
	}
	// A zero-use short window can legitimately have no countdown yet.
	return w.ResetsAt != nil && !w.ResetsAt.IsZero() || !required && *w.Utilization == 0
}

func parseQuota(raw []byte) (quotaSnapshot, error) {
	var snap quotaSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return quotaSnapshot{}, &quotaError{code: "invalid_quota_json"}
	}
	if !validateWindow(&snap.Weekly, true) || !validateWindow(snap.FiveHour, false) || !validateWindow(snap.Sonnet, false) || !validateWindow(snap.Opus, false) {
		return quotaSnapshot{}, &quotaError{code: "invalid_quota_windows"}
	}
	return snap, nil
}

func (s quotaSnapshot) availability(model string, now time.Time, maxAge time.Duration) string {
	if s.ReadAt.IsZero() || now.Before(s.ReadAt) || now.Sub(s.ReadAt) >= maxAge {
		return "stale"
	}
	if s.Blocked {
		return "exhausted"
	}
	for _, w := range []*quotaWindow{&s.Weekly, s.FiveHour, s.OtherLong} {
		if state := w.availability(now); state != "ready" {
			return state
		}
	}
	if s.Sonnet != nil || s.Opus != nil {
		model = strings.ToLower(model)
		if strings.Contains(model, "sonnet") {
			if state := s.Sonnet.availability(now); state != "ready" {
				return state
			}
		}
		if strings.Contains(model, "opus") {
			return s.Opus.availability(now)
		}
	}
	return "ready"
}

func (w *quotaWindow) availability(now time.Time) string {
	if w == nil {
		return "ready"
	}
	if w.Utilization == nil {
		return "unknown"
	}
	if w.ResetsAt != nil && !w.ResetsAt.After(now) {
		return "reset_pending_refresh"
	}
	if *w.Utilization >= 100 {
		return "exhausted"
	}
	return "ready"
}

type quotaFetcher interface {
	Fetch(context.Context, credential) (quotaSnapshot, error)
}

type httpQuotaFetcher struct {
	client *http.Client
}

func newHTTPFetcher() *httpQuotaFetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConns = maxParallelRefresh
	transport.MaxIdleConnsPerHost = maxParallelRefresh
	return &httpQuotaFetcher{client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type quotaError struct {
	code       string
	retryAfter time.Duration
}

func (e *quotaError) Error() string { return e.code }

func (cred credential) validate() error {
	provider := strings.ToLower(strings.TrimSpace(cred.Type))
	if (provider != "claude" && provider != "codex") || cred.Disabled || strings.TrimSpace(cred.AccessToken) == "" {
		return &quotaError{code: "ineligible_credential"}
	}
	// Quota polling connects directly; refuse rather than bypass a per-auth proxy or custom endpoint.
	if cred.ProxyURL != "" || cred.BaseURL != "" {
		return &quotaError{code: "custom_transport_unsupported"}
	}
	return nil
}

func (f *httpQuotaFetcher) Fetch(ctx context.Context, cred credential) (quotaSnapshot, error) {
	if err := cred.validate(); err != nil {
		return quotaSnapshot{}, err
	}
	provider := strings.ToLower(strings.TrimSpace(cred.Type))
	usageURL := claudeUsageURL
	if provider == "codex" {
		usageURL = codexUsageURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, usageURL, nil)
	if err != nil {
		return quotaSnapshot{}, &quotaError{code: "quota_request_failed"}
	}
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	req.Header.Set("Accept", "application/json")
	if provider == "claude" {
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	} else {
		req.Header.Set("User-Agent", "codex_cli_rs/0.76.0")
		if strings.TrimSpace(cred.AccountID) != "" {
			req.Header.Set("Chatgpt-Account-Id", cred.AccountID)
		}
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return quotaSnapshot{}, &quotaError{code: "quota_transport_failed"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		retry := time.Duration(0)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			retry = retryAfter(resp.Header.Get("Retry-After"), time.Now())
		}
		return quotaSnapshot{}, &quotaError{code: fmt.Sprintf("quota_http_%d", resp.StatusCode), retryAfter: retry}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageBytes+1))
	if err != nil || len(body) > maxUsageBytes {
		return quotaSnapshot{}, &quotaError{code: "invalid_quota_body"}
	}
	var snap quotaSnapshot
	if provider == "claude" {
		snap, err = parseQuota(body)
	} else {
		snap, err = parseCodexQuota(body, time.Now().UTC())
	}
	if err != nil {
		return quotaSnapshot{}, err
	}
	snap.ReadAt = time.Now().UTC()
	snap.Provider = provider
	snap.Identity = cred.identity()
	return snap, nil
}

func retryAfter(raw string, now time.Time) time.Duration {
	delay := time.Duration(0)
	if seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
		if seconds > 3600 {
			return time.Hour
		}
		if seconds > 0 {
			delay = time.Duration(seconds) * time.Second
		}
	} else if deadline, err := http.ParseTime(raw); err == nil {
		delay = deadline.Sub(now)
	}
	return min(time.Hour, max(0, delay))
}
