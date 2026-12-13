package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	reconcileInterval  = 30 * time.Second
	maxParallelRefresh = 4
)

type authHost interface {
	List() ([]pluginapi.HostAuthFileEntry, error)
	Get(string) (json.RawMessage, error)
}

type credentialStamp struct {
	path, account, email string
	size                 int64
	modTime              time.Time
}

type accountState struct {
	Index       string          `json:"auth_index"`
	Provider    string          `json:"provider"`
	Stamp       credentialStamp `json:"-"`
	Snapshot    *quotaSnapshot  `json:"quota,omitempty"`
	LastError   string          `json:"last_error,omitempty"`
	NextRefresh time.Time       `json:"next_refresh"`
	Failures    int             `json:"consecutive_failures"`
}

type decision struct {
	AuthID string `json:"auth_id,omitempty"`
	Reason string `json:"reason"`
}

type engine struct {
	host    authHost
	fetcher quotaFetcher
	cfg     config
	now     func() time.Time
	mu      sync.RWMutex
	states  map[string]accountState
	listErr string
	statsMu sync.Mutex
	last    decision
	picks   uint64
	routed  uint64
	failed  atomic.Bool
	refresh sync.Mutex
}

func newEngine(host authHost, fetcher quotaFetcher, cfg config) *engine {
	return &engine{host: host, fetcher: fetcher, cfg: cfg, now: time.Now, states: make(map[string]accountState)}
}

func (e *engine) run(ctx context.Context) {
	// CLIProxyAPI can register plugins before it has populated the auth manager.
	for startup := time.Second; ctx.Err() == nil; startup = min(2*startup, reconcileInterval) {
		e.refreshQuota(ctx)
		timer := time.NewTimer(e.nextWake(startup))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (e *engine) nextWake(emptyDelay time.Duration) time.Duration {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if len(e.states) == 0 {
		return emptyDelay
	}
	delay := reconcileInterval
	if e.listErr == "" {
		now := e.now()
		for _, s := range e.states {
			delay = min(delay, s.NextRefresh.Sub(now))
		}
	}
	// Coalesce deadlines that are only milliseconds apart.
	return max(time.Second, delay)
}

func (e *engine) refreshQuota(ctx context.Context) {
	e.refresh.Lock()
	defer e.refresh.Unlock()
	if ctx.Err() != nil {
		return
	}
	entries, err := e.host.List()
	if err != nil {
		e.mu.Lock()
		e.listErr = "credential_list_failed"
		e.mu.Unlock()
		return
	}
	due := e.reconcile(entries)
	if len(due) == 0 {
		return
	}
	// Keep native host callbacks serial. Only the bounded HTTP reads overlap.
	slots := make(chan struct{}, maxParallelRefresh)
	var wg sync.WaitGroup
	defer wg.Wait()
	for id, state := range due {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		if ctx.Err() != nil {
			return
		}
		cred, err := e.readCredential(state.Index)
		if state.Snapshot != nil && (err != nil || state.Snapshot.Identity != cred.identity()) {
			state.Snapshot = nil
			e.store(id, state)
		}
		wg.Go(func() {
			defer func() { <-slots }()
			var snap quotaSnapshot
			if err == nil {
				snap, err = e.fetch(ctx, cred)
			}
			if ctx.Err() == nil {
				state.record(snap, err, e.now(), e.cfg.PollInterval)
				e.store(id, state)
			}
		})
	}
}

func (e *engine) reconcile(entries []pluginapi.HostAuthFileEntry) map[string]accountState {
	now := e.now()
	states := make(map[string]accountState, len(entries))
	due := make(map[string]accountState)
	// refresh serializes writers. Keep serving the current roster while the host
	// confirms whether a rewritten file still belongs to the same account.
	for _, entry := range entries {
		provider := entry.Provider
		if provider == "" {
			provider = entry.Type
		}
		if !isCodex(provider) || entry.Disabled || strings.EqualFold(entry.Status, "disabled") || entry.RuntimeOnly || entry.ID == "" || entry.AuthIndex == "" || entry.BaseURL != "" {
			continue
		}
		state := e.states[entry.ID]
		stamp := credentialStamp{entry.Path, entry.Account, entry.Email, entry.Size, entry.ModTime}
		if state.Index != entry.AuthIndex {
			state = accountState{Index: entry.AuthIndex, Provider: "codex"}
		} else if state.Stamp != stamp {
			// CLIProxyAPI v8 also rewrites auth files after successful requests.
			// A metadata-only write must not cause a routing gap or a new poll.
			cred, err := e.readCredential(entry.AuthIndex)
			if err != nil || state.Snapshot == nil || state.Snapshot.Identity != cred.identity() {
				state = accountState{Index: entry.AuthIndex, Provider: "codex"}
			}
		}
		state.Stamp = stamp
		states[entry.ID] = state
		if !now.Before(state.NextRefresh) {
			due[entry.ID] = state
		}
	}
	e.mu.Lock()
	e.listErr = ""
	e.states = states
	e.mu.Unlock()
	return due
}

func (e *engine) store(id string, state accountState) {
	e.mu.Lock()
	e.states[id] = state
	e.mu.Unlock()
}

func (state *accountState) record(snap quotaSnapshot, err error, now time.Time, interval time.Duration) {
	if err == nil {
		state.Snapshot = &snap
		state.LastError = ""
		state.Failures = 0
		state.NextRefresh = nextRefresh(snap, now, interval)
		return
	}
	state.Failures++
	state.LastError = "quota_refresh_failed"
	var qerr *quotaError
	delay := time.Minute * time.Duration(1<<min(state.Failures-1, 4))
	if errors.As(err, &qerr) {
		state.LastError = qerr.code
		delay = max(delay, qerr.retryAfter)
		if qerr.code == "quota_http_401" || qerr.code == "quota_http_403" {
			state.Snapshot = nil
		}
	}
	state.NextRefresh = now.Add(delay)
}

func (e *engine) readCredential(index string) (credential, error) {
	raw, err := e.host.Get(index)
	if err != nil {
		return credential{}, &quotaError{code: "credential_read_failed"}
	}
	var cred credential
	if err := json.Unmarshal(raw, &cred); err != nil {
		return credential{}, &quotaError{code: "credential_decode_failed"}
	}
	if strings.TrimSpace(cred.Type) == "" {
		cred.Type = "codex"
	}
	if err := cred.validate(); err != nil {
		return credential{}, err
	}
	return cred, nil
}

func (e *engine) fetch(ctx context.Context, cred credential) (snap quotaSnapshot, err error) {
	defer func() {
		if recover() != nil {
			err = &quotaError{code: "quota_fetch_panic"}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, e.cfg.RequestTimeout)
	defer cancel()
	return e.fetcher.Fetch(ctx, cred)
}

func nextRefresh(s quotaSnapshot, now time.Time, interval time.Duration) time.Time {
	next := now.Add(interval)
	for _, w := range []*quotaWindow{&s.Weekly, s.OtherLong, s.FiveHour} {
		if w != nil && w.ResetsAt != nil {
			at := w.ResetsAt.Add(5 * time.Second)
			if !at.After(now) {
				at = now.Add(reconcileInterval)
			}
			if at.Before(next) {
				next = at
			}
		}
	}
	return next
}

// Decode only the v8 scheduler fields used for routing. Skip request headers,
// plugin metadata and per-candidate attribute maps on every pick.
type pickRequest struct {
	Provider   string
	Providers  []string
	Candidates []pickCandidate
}

type pickCandidate struct {
	ID, Provider, Status string
	Priority             int
	Metadata             struct {
		AccountID string `json:"account_id"`
		Disabled  bool   `json:"disabled"`
	}
}

func isCodex(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), "codex")
}

func choose(req pickRequest, states map[string]accountState, now time.Time, maxAge time.Duration) decision {
	delegate := decision{Reason: "provider_not_exclusively_supported"}
	if !isCodex(req.Provider) && !(req.Provider == "" && len(req.Providers) == 1) {
		return delegate
	}
	for _, provider := range req.Providers {
		if !isCodex(provider) {
			return delegate
		}
	}
	var best *pickCandidate
	var reset time.Time
	for i := range req.Candidates {
		c := &req.Candidates[i]
		if !isCodex(c.Provider) {
			return delegate
		}
		if c.ID == "" || c.Metadata.Disabled || strings.EqualFold(c.Status, "disabled") {
			continue
		}
		s := states[c.ID].Snapshot
		if s == nil || s.Weekly.ResetsAt == nil || s.availability(now, maxAge) != "ready" {
			continue
		}
		if id := c.Metadata.AccountID; id != "" && id != s.Identity.id {
			continue
		}
		r := *s.Weekly.ResetsAt
		if best == nil || c.Priority > best.Priority || c.Priority == best.Priority && (r.Before(reset) || r.Equal(reset) && c.ID < best.ID) {
			best, reset = c, r
		}
	}
	if best == nil {
		return decision{Reason: "no_known_usable_quota"}
	}
	return decision{AuthID: best.ID, Reason: "earliest_weekly_reset"}
}

func (e *engine) pick(req pickRequest) pluginapi.SchedulerPickResponse {
	if e.failed.Load() {
		return pluginapi.SchedulerPickResponse{}
	}
	e.mu.RLock()
	d := choose(req, e.states, e.now(), e.cfg.MaxAge)
	handled := e.cfg.Mode == "active" && d.AuthID != ""
	e.mu.RUnlock()
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	e.last = d
	e.picks++
	if !handled {
		return pluginapi.SchedulerPickResponse{}
	}
	e.routed++
	return pluginapi.SchedulerPickResponse{AuthID: d.AuthID, Handled: true}
}

func (e *engine) status() any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	accounts := make(map[string]accountState, len(e.states))
	for id, state := range e.states {
		accounts[id] = state
	}
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	return struct {
		Version      string                  `json:"version"`
		Policy       string                  `json:"selection_policy"`
		Mode         string                  `json:"mode"`
		PollInterval string                  `json:"poll_interval"`
		MaxAge       string                  `json:"max_age"`
		Accounts     map[string]accountState `json:"accounts"`
		ListError    string                  `json:"list_error,omitempty"`
		LastDecision decision                `json:"last_decision"`
		Picks        uint64                  `json:"picks"`
		Routed       uint64                  `json:"routed"`
		WorkerFailed bool                    `json:"worker_failed"`
	}{pluginVersion, "weekly_reset_first", e.cfg.Mode, e.cfg.PollInterval.String(), e.cfg.MaxAge.String(), accounts, e.listErr, e.last, e.picks, e.routed, e.failed.Load()}
}
