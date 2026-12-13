package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseCodexQuotaWindows(t *testing.T) {
	raw := []byte(`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":60,"limit_window_seconds":18000,"reset_at":1790172000,"reset_after_seconds":7200},"secondary_window":{"used_percent":30,"limit_window_seconds":604800,"reset_at":1790683200,"reset_after_seconds":518400}}}`)
	snapshot, err := parseCodexQuota(raw, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.PlanType != "plus" || snapshot.FiveHour == nil || snapshot.Weekly.ResetsAt == nil {
		t.Fatalf("missing codex windows: %+v", snapshot)
	}
	if *snapshot.FiveHour.Utilization != 60 || *snapshot.Weekly.Utilization != 30 {
		t.Fatalf("wrong codex utilization: %+v", snapshot)
	}
	if snapshot.FiveHour.ResetsAt.Before(testNow) || snapshot.Weekly.ResetsAt.Before(testNow) {
		t.Fatalf("wrong codex reset timestamps: %+v", snapshot)
	}
	weeklyOnly, err := parseCodexQuota([]byte(`{"rate_limit":{"primary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_after_seconds":360000}}}`), testNow)
	if err != nil || weeklyOnly.FiveHour != nil || weeklyOnly.Weekly.ResetsAt == nil {
		t.Fatalf("weekly-only Codex plan was not parsed: %+v, %v", weeklyOnly, err)
	}
}

func TestParseCodexRejectsAmbiguousOrInvalidWindows(t *testing.T) {
	for _, raw := range []string{
		`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800},"secondary_window":{"used_percent":0,"limit_window_seconds":2592000,"reset_after_seconds":3600}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":3600},"secondary_window":{"used_percent":0,"limit_window_seconds":2592000}}}`,
		`{"rate_limit":{"primary_window":"unexpected","secondary_window":{"used_percent":10,"reset_after_seconds":3600}}}`,
		`{"rate_limit":{"secondary_window":{"used_percent":10,"reset_at":1790683200000}}}`,
		`{"rate_limit":{"secondary_window":{"used_percent":10,"reset_after_seconds":1e18}}}`,
		`{"rate_limit":{"secondary_window":{"used_percent":10,"limit_window_seconds":"18000","reset_after_seconds":3600}}}`,
		`{"rate_limit":{}}`,
		`{"rate_limit":{"primary_window":{"used_percent":101,"limit_window_seconds":18000,"reset_at":1}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":123,"reset_at":1}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`,
		`{"rate_limit":{"secondary_window":{"used_percent":10,"limit_window_seconds":604800}}}`,
		`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":"bad"},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":1}}}`,
	} {
		if _, err := parseCodexQuota([]byte(raw), testNow); err == nil {
			t.Fatalf("accepted invalid Codex payload: %s", raw)
		}
	}
}

func TestCodexLimits(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"account denied", `{"rate_limit":{"allowed":false,"secondary_window":{"used_percent":20,"reset_after_seconds":3600}}}`, "exhausted"},
		{"account limited without countdown", `{"rate_limit":{"limit_reached":true}}`, "exhausted"},
		{"window full without countdown", `{"rate_limit":{"primary_window":{"used_percent":100},"secondary_window":{"used_percent":5,"reset_after_seconds":3600}}}`, "exhausted"},
		{"camel case", `{"rateLimit":{"limitReached":true,"secondaryWindow":{"usedPercent":20,"resetAfterSeconds":3600}}}`, "exhausted"},
		{"window denied", `{"rate_limit":{"primary_window":{"allowed":false,"used_percent":1,"reset_after_seconds":60},"secondary_window":{"used_percent":2,"reset_after_seconds":3600}}}`, "exhausted"},
		{"weekly full", `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_after_seconds":7200},"secondary_window":{"used_percent":1,"limit_window_seconds":2592000,"reset_after_seconds":3600}}}`, "exhausted"},
		{"monthly full", `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":3600},"secondary_window":{"used_percent":100,"limit_window_seconds":2592000,"reset_after_seconds":7200}}}`, "exhausted"},
		{"both usable", `{"rateLimit":{"primaryWindow":{"usedPercent":10,"limitWindowSeconds":604800,"resetAfterSeconds":7200},"secondaryWindow":{"usedPercent":20,"limitWindowSeconds":2592000,"resetAfterSeconds":3600}}}`, "ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := parseCodexQuota([]byte(tc.raw), testNow)
			if err != nil {
				t.Fatal(err)
			}
			s.ReadAt = testNow
			if got := s.availability(testNow, time.Minute); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			if tc.want == "ready" && !s.Weekly.ResetsAt.Equal(testNow.Add(time.Hour)) {
				t.Fatal("did not rank by earliest long reset")
			}
		})
	}
}

func TestCodexRelativeResetTie(t *testing.T) {
	raw := []byte(`{"rate_limit":{"secondary_window":{"used_percent":1,"reset_after_seconds":3600}}}`)
	a, err := parseCodexQuota(raw, testNow.Add(10*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	b, err := parseCodexQuota(raw, testNow.Add(350*time.Millisecond))
	if err != nil || !a.Weekly.ResetsAt.Equal(*b.Weekly.ResetsAt) {
		t.Fatal("response timing changed the relative reset order")
	}
}

func FuzzParseCodexQuota(f *testing.F) {
	f.Add([]byte(`{"rate_limit":{"secondary_window":{"used_percent":10,"reset_after_seconds":3600}}}`))
	f.Add([]byte(`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800},"secondary_window":{"used_percent":0}}}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		s, err := parseCodexQuota(raw, testNow)
		if err == nil {
			if _, err := json.Marshal(s); err != nil {
				t.Fatalf("unusable management status: %v", err)
			}
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testCredential() credential {
	return credential{Type: "codex", AccessToken: "SECRET_TOKEN", AccountID: "a"}
}

func TestHTTPCodexQuotaRequestAndIdentity(t *testing.T) {
	f := newHTTPFetcher()
	f.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != codexUsageURL || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer CODEX_TOKEN" || r.Header.Get("Chatgpt-Account-Id") != "account-id" || r.Header.Get("User-Agent") == "" {
			t.Fatalf("unexpected Codex request: %s %+v", r.URL, r.Header)
		}
		body := `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":45,"limit_window_seconds":18000,"reset_after_seconds":3600},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":3600}}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	cred := credential{Type: "codex", AccessToken: "CODEX_TOKEN", AccountID: "account-id"}
	snapshot, err := f.Fetch(context.Background(), cred)
	encoded, _ := json.Marshal(snapshot)
	if strings.Contains(string(encoded), cred.AccessToken) || strings.Contains(string(encoded), cred.AccountID) {
		t.Fatal("credential leaked into quota status")
	}
	if err != nil || snapshot.ReadAt.IsZero() || snapshot.Provider != "codex" || snapshot.Identity != cred.identity() {
		t.Fatalf("bad Codex fetch: %+v, %v", snapshot, err)
	}
}

func TestHTTPFailureHandling(t *testing.T) {
	for _, status := range []int{301, 401, 403, 429, 500, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := newHTTPFetcher()
			f.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"720"}}, Body: io.NopCloser(strings.NewReader("SECRET_TOKEN"))}, nil
			})
			_, err := f.Fetch(context.Background(), testCredential())
			var qerr *quotaError
			if !errors.As(err, &qerr) || strings.Contains(err.Error(), "SECRET_TOKEN") {
				t.Fatalf("bad error: %v", err)
			}
			if status == 429 && qerr.retryAfter != 12*time.Minute {
				t.Fatalf("lost Retry-After: %+v", qerr)
			}
		})
	}
	for _, body := range []string{"SECRET_TOKEN", strings.Repeat("a", maxUsageBytes+1)} {
		f := newHTTPFetcher()
		f.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if _, err := f.Fetch(context.Background(), testCredential()); err == nil || strings.Contains(err.Error(), "SECRET_TOKEN") {
			t.Fatalf("unsanitized body failure: %v", err)
		}
	}
}

func TestCredentialsDoNotEscapeThroughRedirects(t *testing.T) {
	targetCalled := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalled = true }))
	defer target.Close()
	f := newHTTPFetcher()
	f.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != codexUsageURL {
			return http.DefaultTransport.RoundTrip(r)
		}
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {target.URL}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	if _, err := f.Fetch(context.Background(), testCredential()); err == nil {
		t.Fatal("redirect accepted")
	}
	if targetCalled {
		t.Fatal("redirect destination was contacted")
	}
}

func TestCredentialEligibilityAndCancellation(t *testing.T) {
	for _, change := range []func(*credential){
		func(c *credential) { c.Disabled = true },
		func(c *credential) { c.Type = "unsupported" },
		func(c *credential) { c.AccessToken = "" },
		func(c *credential) { c.ProxyURL = "http://proxy.test" },
		func(c *credential) { c.BaseURL = "https://custom.test" },
	} {
		c := testCredential()
		change(&c)
		f := newHTTPFetcher()
		f.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("ineligible credential reached network")
			return nil, nil
		})
		if _, err := f.Fetch(context.Background(), c); err == nil {
			t.Fatal("ineligible credential accepted")
		}
	}
	f := newHTTPFetcher()
	f.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, errors.New("SECRET_TOKEN")
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.Fetch(ctx, testCredential()); err == nil || strings.Contains(err.Error(), "SECRET_TOKEN") {
		t.Fatalf("bad cancellation error: %v", err)
	}
}

func TestRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"120", 2 * time.Minute}, {"-5", 0}, {"9999999999", time.Hour}, {"not a date", 0},
		{testNow.Add(3 * time.Minute).Format(http.TimeFormat), 3 * time.Minute},
		{testNow.Add(-time.Minute).Format(http.TimeFormat), 0},
	} {
		if got := retryAfter(tc.raw, testNow); got != tc.want {
			t.Fatalf("%s: got %s, want %s", tc.raw, got, tc.want)
		}
	}
}
