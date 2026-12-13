package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var testNow = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

func testSnapshot(id string, reset time.Duration) quotaSnapshot {
	return quotaSnapshot{
		Weekly:   quotaWindow{Utilization: ptr(25.0), ResetsAt: ptr(testNow.Add(reset))},
		FiveHour: &quotaWindow{Utilization: ptr(0.0)},
		ReadAt:   testNow, Identity: (credential{Type: "codex", AccountID: id}).identity(),
	}
}

func testCandidate(id string) pickCandidate {
	c := pickCandidate{ID: id, Provider: "codex", Status: "active"}
	c.Metadata.AccountID = id
	return c
}

func testRequest(ids ...string) pickRequest {
	req := pickRequest{Provider: "codex", Providers: []string{"codex"}}
	for _, id := range ids {
		req.Candidates = append(req.Candidates, testCandidate(id))
	}
	return req
}

func TestChooseWeeklyOrderAndHostEligibility(t *testing.T) {
	states := map[string]accountState{
		"a-seven-days": {Snapshot: ptr(testSnapshot("a-seven-days", 7*24*time.Hour))},
		"b-two-days":   {Snapshot: ptr(testSnapshot("b-two-days", 2*24*time.Hour))},
		"c-one-day":    {Snapshot: ptr(testSnapshot("c-one-day", 24*time.Hour))},
		"z-five-hours": {Snapshot: ptr(testSnapshot("z-five-hours", 5*time.Hour))},
	}
	req := testRequest("a-seven-days", "b-two-days", "c-one-day", "z-five-hours")
	for _, want := range []string{"z-five-hours", "c-one-day", "b-two-days", "a-seven-days"} {
		got := choose(req, states, testNow, 10*time.Minute)
		if got.AuthID != want {
			t.Fatalf("got %+v, want %s", got, want)
		}
		for i := range req.Candidates {
			if req.Candidates[i].ID == want {
				req.Candidates = append(req.Candidates[:i], req.Candidates[i+1:]...)
				break
			}
		}
	}
	if d := choose(req, states, testNow, time.Hour); d.AuthID != "" {
		t.Fatalf("selected an account absent from host candidates: %+v", d)
	}
}

func TestChooseEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		change func(*pickRequest, map[string]accountState)
		want   string
	}{
		{"weekly exhausted", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.Weekly.Utilization = ptr(100.0)
		}, "later"},
		{"five hour exhausted", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.FiveHour.Utilization = ptr(100.0)
		}, "later"},
		{"weekly reset boundary", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.Weekly.ResetsAt = ptr(testNow)
		}, "later"},
		{"short reset boundary", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.FiveHour.ResetsAt = ptr(testNow)
		}, "later"},
		{"stale boundary", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.ReadAt = testNow.Add(-10 * time.Minute)
		}, "later"},
		{"clock rollback", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.ReadAt = testNow.Add(time.Second)
		}, "later"},
		{"no known quota", func(_ *pickRequest, s map[string]accountState) {
			delete(s, "soon")
			delete(s, "later")
		}, ""},
		{"disabled candidate", func(r *pickRequest, _ map[string]accountState) {
			r.Candidates[0].Status = "disabled"
		}, "later"},
		{"disabled metadata", func(r *pickRequest, _ map[string]accountState) {
			r.Candidates[0].Metadata.Disabled = true
		}, "later"},
		{"replaced account", func(r *pickRequest, _ map[string]accountState) {
			r.Candidates[0].Metadata.AccountID = "new-account"
		}, "later"},
		{"host omits metadata", func(r *pickRequest, _ map[string]accountState) { r.Candidates[0].Metadata.AccountID = "" }, "soon"},
		{"higher explicit priority", func(r *pickRequest, _ map[string]accountState) { r.Candidates[1].Priority = 10 }, "later"},
		{"other provider", func(r *pickRequest, _ map[string]accountState) { r.Provider = "gemini" }, ""},
		{"mixed providers", func(r *pickRequest, _ map[string]accountState) { r.Providers = []string{"codex", "gemini"} }, ""},
		{"mixed candidates", func(r *pickRequest, _ map[string]accountState) { r.Candidates[1].Provider = "gemini" }, ""},
		{"singleton providers", func(r *pickRequest, _ map[string]accountState) { r.Provider = "" }, "soon"},
		{"short window absent", func(_ *pickRequest, s map[string]accountState) { s["soon"].Snapshot.FiveHour = nil }, "soon"},
		{"short window unstarted", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.FiveHour = &quotaWindow{Utilization: ptr(0.0)}
		}, "soon"},
		{"reset rolled forward", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.Weekly.ResetsAt = ptr(testNow.Add(7 * 24 * time.Hour))
		}, "later"},
		{"earlier short window does not override weekly order", func(_ *pickRequest, s map[string]accountState) {
			s["later"].Snapshot.FiveHour.ResetsAt = ptr(testNow.Add(time.Minute))
		}, "soon"},
		{"weekly reset missing", func(_ *pickRequest, s map[string]accountState) {
			s["soon"].Snapshot.Weekly.ResetsAt = nil
		}, "later"},
		{"known usable preferred over unknown", func(_ *pickRequest, s map[string]accountState) { delete(s, "soon") }, "later"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := testRequest("soon", "later")
			states := map[string]accountState{"soon": {Snapshot: ptr(testSnapshot("soon", 5*time.Hour))}, "later": {Snapshot: ptr(testSnapshot("later", 24*time.Hour))}}
			tc.change(&req, states)
			if got := choose(req, states, testNow, 10*time.Minute); got.AuthID != tc.want {
				t.Fatalf("got %+v, want %q", got, tc.want)
			}
		})
	}
}

func TestStableTieBreak(t *testing.T) {
	states := map[string]accountState{"a": {Snapshot: ptr(testSnapshot("a", time.Hour))}, "z": {Snapshot: ptr(testSnapshot("z", time.Hour))}}
	for _, req := range []pickRequest{testRequest("z", "a"), testRequest("a", "z")} {
		if got := choose(req, states, testNow, time.Hour); got.AuthID != "a" {
			t.Fatalf("unstable equal reset selection: %+v", got)
		}
	}
}

type fakeHost struct {
	readyAt time.Time
	entries []pluginapi.HostAuthFileEntry
	creds   map[string]credential
	listErr error
	getErr  error
}

func (h *fakeHost) List() ([]pluginapi.HostAuthFileEntry, error) {
	if time.Now().Before(h.readyAt) {
		return nil, nil
	}
	return append([]pluginapi.HostAuthFileEntry(nil), h.entries...), h.listErr
}

func (h *fakeHost) Get(index string) (json.RawMessage, error) {
	if h.getErr != nil {
		return nil, h.getErr
	}
	raw, err := json.Marshal(h.creds[index])
	return raw, err
}

type fetchFunc func(context.Context, credential) (quotaSnapshot, error)

func (f fetchFunc) Fetch(ctx context.Context, c credential) (quotaSnapshot, error) { return f(ctx, c) }

func testEngine(t *testing.T) (*engine, *fakeHost, *time.Time, *atomic.Int32) {
	t.Helper()
	now := testNow
	cfg, err := decodeConfig([]byte("mode: active"))
	if err != nil {
		t.Fatal(err)
	}
	host := &fakeHost{entries: []pluginapi.HostAuthFileEntry{{ID: "a", AuthIndex: "index-a", Provider: "codex"}}, creds: map[string]credential{"index-a": {Type: "codex", AccountID: "a", AccessToken: "SECRET_TOKEN"}}}
	var calls atomic.Int32
	e := newEngine(host, fetchFunc(func(_ context.Context, c credential) (quotaSnapshot, error) {
		calls.Add(1)
		s := testSnapshot(c.AccountID, 24*time.Hour)
		s.ReadAt = now
		return s, nil
	}), cfg)
	e.now = func() time.Time { return now }
	return e, host, &now, &calls
}

func TestRefreshCadenceRemovalAndBackoff(t *testing.T) {
	e, host, now, calls := testEngine(t)
	e.refreshQuota(context.Background())
	if calls.Load() != 1 {
		t.Fatal("startup did not refresh")
	}
	e.refreshQuota(context.Background())
	if calls.Load() != 1 {
		t.Fatal("quota was polled before it was due")
	}
	*now = now.Add(5 * time.Minute)
	e.refreshQuota(context.Background())
	if calls.Load() != 2 {
		t.Fatal("due quota was not refreshed")
	}
	e.fetcher = fetchFunc(func(context.Context, credential) (quotaSnapshot, error) {
		return quotaSnapshot{}, &quotaError{code: "quota_http_429", retryAfter: 12 * time.Minute}
	})
	*now = now.Add(5 * time.Minute)
	e.refreshQuota(context.Background())
	s := e.states["a"]
	if s.Failures != 1 || !s.NextRefresh.Equal(now.Add(12*time.Minute)) || s.Snapshot == nil {
		t.Fatalf("bad backoff: %+v", s)
	}
	if got := e.pick(testRequest("a")); !got.Handled {
		t.Fatal("fresh last-known quota was discarded")
	}
	*now = now.Add(5 * time.Minute)
	if got := e.pick(testRequest("a")); got.Handled {
		t.Fatal("stale last-known quota used")
	}
	host.entries = nil
	e.refreshQuota(context.Background())
	if len(e.states) != 0 {
		t.Fatal("removed auth remained in cache")
	}
}

func TestRefreshFailureSanitizationAndRevocation(t *testing.T) {
	e, host, now, _ := testEngine(t)
	e.refreshQuota(context.Background())
	host.listErr = errors.New("SECRET_TOKEN")
	e.refreshQuota(context.Background())
	status, _ := json.Marshal(e.status())
	if strings.Contains(string(status), "SECRET_TOKEN") {
		t.Fatal("host error leaked secret")
	}
	host.listErr = nil
	e.fetcher = fetchFunc(func(context.Context, credential) (quotaSnapshot, error) {
		return quotaSnapshot{}, &quotaError{code: "quota_http_401"}
	})
	*now = now.Add(5 * time.Minute)
	e.refreshQuota(context.Background())
	if e.states["a"].Snapshot != nil {
		t.Fatal("revoked credential kept trusted quota")
	}
	if got := e.pick(testRequest("a")); got.Handled {
		t.Fatal("selected revoked credential")
	}
}

func TestRefreshFiltersRoster(t *testing.T) {
	e, host, _, calls := testEngine(t)
	host.creds["c"] = credential{Type: "codex", AccessToken: "codex-token"}
	host.entries = append(host.entries,
		pluginapi.HostAuthFileEntry{ID: "codex", AuthIndex: "c", Type: "codex"},
		pluginapi.HostAuthFileEntry{ID: "other", AuthIndex: "other", Provider: "claude"},
		pluginapi.HostAuthFileEntry{ID: "disabled", AuthIndex: "d", Provider: "codex", Disabled: true},
		pluginapi.HostAuthFileEntry{ID: "runtime", AuthIndex: "r", Provider: "codex", RuntimeOnly: true},
		pluginapi.HostAuthFileEntry{ID: "custom", AuthIndex: "b", Provider: "codex", BaseURL: "https://elsewhere.test"},
	)
	e.refreshQuota(context.Background())
	if calls.Load() != 2 || len(e.states) != 2 {
		t.Fatalf("unexpected roster: %+v", e.states)
	}
	host.entries[0].Disabled = true
	e.refreshQuota(context.Background())
	if len(e.states) != 1 || e.states["codex"].Provider != "codex" {
		t.Fatal("disabled credential retained or Codex was removed")
	}
}

func TestMetadataRewritePreservesQuotaAndBackoff(t *testing.T) {
	e, host, now, calls := testEngine(t)
	e.refreshQuota(t.Context())
	host.entries[0].ModTime = testNow.Add(time.Second)
	host.entries[0].Size++
	e.refreshQuota(t.Context())
	if calls.Load() != 1 || !e.pick(testRequest("a")).Handled {
		t.Fatal("metadata rewrite interrupted routing or triggered another quota request")
	}
	*now = now.Add(e.cfg.PollInterval)
	e.fetcher = fetchFunc(func(context.Context, credential) (quotaSnapshot, error) {
		return quotaSnapshot{}, &quotaError{code: "quota_http_429", retryAfter: 10 * time.Minute}
	})
	e.refreshQuota(t.Context())
	host.entries[0].ModTime = *now
	e.refreshQuota(t.Context())
	if e.states["a"].Failures != 1 || !e.pick(testRequest("a")).Handled {
		t.Fatal("metadata rewrite discarded Retry-After or the last usable quota")
	}
}

func TestRosterReplacementInvalidatesCacheBeforeNextPoll(t *testing.T) {
	e, host, _, calls := testEngine(t)
	e.refreshQuota(context.Background())
	host.entries[0].ModTime = testNow.Add(time.Second)
	host.creds["index-a"] = credential{Type: "codex", AccountID: "replacement", AccessToken: "OTHER_TOKEN"}
	e.fetcher = fetchFunc(func(context.Context, credential) (quotaSnapshot, error) {
		return quotaSnapshot{}, errors.New("unavailable")
	})
	e.refreshQuota(context.Background())
	if calls.Load() != 1 || e.states["a"].Snapshot != nil {
		t.Fatal("replacement inherited previous account quota")
	}
	req := testRequest("a")
	req.Candidates[0].Metadata.AccountID = ""
	if got := e.pick(req); got.Handled {
		t.Fatal("replaced account was routed with old quota")
	}
}

func TestShadowAndWorkerFailureDelegate(t *testing.T) {
	e, _, _, _ := testEngine(t)
	e.refreshQuota(context.Background())
	e.cfg.Mode = "shadow"
	if got := e.pick(testRequest("a")); got.Handled {
		t.Fatal("shadow mode changed routing")
	}
	if e.last.AuthID != "a" || e.routed != 0 {
		t.Fatal("shadow decision not recorded")
	}
	e.cfg.Mode = "active"
	e.failed.Store(true)
	if got := e.pick(testRequest("a")); got.Handled {
		t.Fatal("failed worker did not delegate")
	}
}

func TestRefreshCancellation(t *testing.T) {
	e, _, _, _ := testEngine(t)
	started := make(chan struct{})
	e.fetcher = fetchFunc(func(ctx context.Context, _ credential) (quotaSnapshot, error) {
		close(started)
		<-ctx.Done()
		return quotaSnapshot{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.refreshQuota(ctx); close(done) }()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not cancel")
	}
}

func TestConcurrentRefreshPicksAndStatus(t *testing.T) {
	e, _, _, _ := testEngine(t)
	e.refreshQuota(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				e.pick(testRequest("a"))
				_, _ = json.Marshal(e.status())
				e.refreshQuota(context.Background())
			}
		}()
	}
	wg.Wait()
	if e.routed != 1200 {
		t.Fatalf("lost decisions: %d", e.routed)
	}
}

func TestRefreshNearResetAndPastReset(t *testing.T) {
	s := testSnapshot("a", 45*time.Second)
	if next := nextRefresh(s, testNow, 5*time.Minute); !next.Equal(testNow.Add(50 * time.Second)) {
		t.Fatalf("missed reset: %v", next)
	}
	s.Weekly.ResetsAt = ptr(testNow.Add(-time.Hour))
	if next := nextRefresh(s, testNow, 5*time.Minute); !next.Equal(testNow.Add(reconcileInterval)) {
		t.Fatalf("past reset hot loop: %v", next)
	}
}

func TestCodexIdentityAndRotation(t *testing.T) {
	c := credential{Type: "codex", AccountID: "one", AccessToken: "old"}
	key := c.identity()
	c.AccessToken = "new"
	if key != c.identity() {
		t.Fatal("token rotation invalidated the same account")
	}
	c.AccountID = "two"
	if key == c.identity() {
		t.Fatal("account replacement kept the same identity")
	}
}

func TestChangedCredentialCannotInheritQuota(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*credential)
	}{
		{"provider", func(c *credential) { c.Type = "gemini" }},
		{"disabled", func(c *credential) { c.Disabled = true }},
		{"proxy", func(c *credential) { c.ProxyURL = "http://proxy.test" }},
		{"missing token", func(c *credential) { c.AccessToken = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, host, now, calls := testEngine(t)
			e.refreshQuota(t.Context())
			c := host.creds["index-a"]
			tc.change(&c)
			host.creds["index-a"] = c
			*now = now.Add(e.cfg.PollInterval)
			e.refreshQuota(t.Context())
			if calls.Load() != 1 || e.pick(testRequest("a")).Handled {
				t.Fatal("ineligible account polled or selected")
			}
		})
	}
}

func TestBoundedPollingAndShutdown(t *testing.T) {
	e, host, _, _ := testEngine(t)
	for i := range 10 {
		id := fmt.Sprint(i)
		host.entries = append(host.entries, pluginapi.HostAuthFileEntry{ID: id, AuthIndex: id, Provider: "codex"})
		host.creds[id] = credential{Type: "codex", AccountID: id, AccessToken: "synthetic"}
	}
	var calls atomic.Int32
	started := make(chan struct{}, len(host.entries))
	e.fetcher = fetchFunc(func(ctx context.Context, _ credential) (quotaSnapshot, error) {
		calls.Add(1)
		started <- struct{}{}
		<-ctx.Done()
		return quotaSnapshot{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { e.refreshQuota(ctx); close(done) }()
	for range maxParallelRefresh {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("a slow account blocked the other polls")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown blocked on a pending poll")
	}
	if calls.Load() != maxParallelRefresh {
		t.Fatalf("unexpected concurrent requests: %d", calls.Load())
	}
}

func TestWakeForImminentResetAndListFailure(t *testing.T) {
	e, host, _, _ := testEngine(t)
	e.fetcher = fetchFunc(func(context.Context, credential) (quotaSnapshot, error) {
		return testSnapshot("a", 2*time.Second), nil
	})
	e.refreshQuota(t.Context())
	if got := e.nextWake(reconcileInterval); got != 7*time.Second {
		t.Fatalf("late reset refresh: %v", got)
	}
	host.listErr = errors.New("unavailable")
	e.refreshQuota(t.Context())
	if got := e.nextWake(reconcileInterval); got != reconcileInterval {
		t.Fatalf("list failure led to a retry loop: %v", got)
	}
}

func TestHostLoadsCredentialsAfterRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, host, _, calls := testEngine(t)
		host.readyAt = time.Now().Add(500 * time.Millisecond)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go e.run(ctx)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if calls.Load() != 1 || !e.pick(testRequest("a")).Handled {
			t.Fatal("initially empty roster delayed routing")
		}
	})
}

func BenchmarkPick(b *testing.B) {
	cfg, _ := decodeConfig([]byte("mode: active"))
	e := newEngine(nil, nil, cfg)
	e.now = func() time.Time { return testNow }
	req := testRequest("a", "b", "c", "d")
	for i, c := range req.Candidates {
		e.states[c.ID] = accountState{Snapshot: ptr(testSnapshot(c.ID, time.Duration(i+1)*24*time.Hour))}
	}
	b.ReportAllocs()
	for b.Loop() {
		e.pick(req)
	}
}
