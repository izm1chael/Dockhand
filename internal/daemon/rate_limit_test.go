package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
)

func TestRegistryHost(t *testing.T) {
	tests := []struct {
		image string
		want  string
	}{
		{"nginx", "docker.io"},
		{"nginx:latest", "docker.io"},
		{"library/nginx:latest", "docker.io"},
		{"ghcr.io/owner/app:v1", "ghcr.io"},
		{"localhost:5000/app", "localhost:5000"},
		{"localhost/app", "localhost"},
		{"registry.example.com:443/a/b@sha256:abc", "registry.example.com:443"},
	}
	for _, tc := range tests {
		if got := registryHost(tc.image); got != tc.want {
			t.Fatalf("registryHost(%q) = %q, want %q", tc.image, got, tc.want)
		}
	}
}

func TestIsRateLimitError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("connection refused"), false},
		{fmt.Errorf("unexpected HTTP status: 429 Too Many Requests"), true},
		{fmt.Errorf("toomanyrequests: You have reached your pull rate limit"), true},
		{fmt.Errorf("rate limit exceeded"), true},
		{fmt.Errorf("Too Many Requests"), true},
	}
	for _, tc := range tests {
		if got := isRateLimitError(tc.err); got != tc.want {
			t.Fatalf("isRateLimitError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestRateLimitBackoffCaps(t *testing.T) {
	if got := rateLimitBackoff(1); got != rateLimitBaseBackoff {
		t.Fatalf("first backoff = %v, want %v", got, rateLimitBaseBackoff)
	}
	if got := rateLimitBackoff(2); got != 2*rateLimitBaseBackoff {
		t.Fatalf("second backoff = %v, want %v", got, 2*rateLimitBaseBackoff)
	}
	if got := rateLimitBackoff(1000); got != rateLimitMaxBackoff {
		t.Fatalf("backoff must cap at %v, got %v", rateLimitMaxBackoff, got)
	}
}

func waitNotifier(t *testing.T, d *Daemon) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
}

func TestRateLimitBacksOffAndSuppressesDuplicateNotifications(t *testing.T) {
	var notifications atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		notifications.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var pulls atomic.Int32
	fc := &fakeClient{}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		pulls.Add(1)
		return "", "", fmt.Errorf("toomanyrequests: too many requests")
	}

	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.GenericWebhookURL = srv.URL
	// Keep the circuit breaker out of the way: this test is about rate limits.
	cfg.CircuitBreakerThreshold = 100
	cfg.CircuitBreakerCooldown = time.Hour
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.notifier.SetCooldown(0)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }

	d.RunOnce()
	waitNotifier(t, d)
	if got := pulls.Load(); got != 1 {
		t.Fatalf("expected one pull attempt, got %d", got)
	}
	if got := notifications.Load(); got != 1 {
		t.Fatalf("expected one rate-limit notification, got %d", got)
	}

	// Inside the backoff window the pull is skipped and nothing is notified.
	d.RunOnce()
	waitNotifier(t, d)
	if got := pulls.Load(); got != 1 {
		t.Fatalf("expected no pull during backoff, got %d attempts", got)
	}
	if got := notifications.Load(); got != 1 {
		t.Fatalf("expected duplicate notification to be suppressed, got %d", got)
	}

	// After the window the registry is retried and the backoff doubles.
	now = now.Add(rateLimitBaseBackoff + time.Second)
	d.RunOnce()
	waitNotifier(t, d)
	if got := pulls.Load(); got != 2 {
		t.Fatalf("expected a retry after backoff, got %d attempts", got)
	}
	if wait, limited := d.registryBackoff("nginx:latest"); !limited || wait <= rateLimitBaseBackoff {
		t.Fatalf("expected doubled backoff after second failure, got %v (limited=%v)", wait, limited)
	}
}

func TestRateLimitResetsOnSuccess(t *testing.T) {
	var failing atomic.Bool
	failing.Store(true)
	fc := &fakeClient{}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		if failing.Load() {
			return "", "", fmt.Errorf("429 too many requests")
		}
		return testNewImage, "", nil
	}

	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }

	d.RunOnce() // fails and enters backoff
	if _, limited := d.registryBackoff("nginx:latest"); !limited {
		t.Fatal("expected registry to be backing off after a rate-limit failure")
	}

	now = now.Add(rateLimitBaseBackoff + time.Second)
	failing.Store(false)
	d.RunOnce() // succeeds and must clear the registry state

	if _, limited := d.registryBackoff("nginx:latest"); limited {
		t.Fatal("expected backoff to be cleared after a successful pull")
	}
	if wait, _ := d.registryBackoff("nginx:latest"); wait != 0 {
		t.Fatalf("expected zero wait after reset, got %v", wait)
	}
}
