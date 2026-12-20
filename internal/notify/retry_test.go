package notify

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

// failingService always returns the same error and records how often it ran.
type failingService struct {
	name string
	err  error

	mu    sync.Mutex
	calls int
}

func (s *failingService) Send(ctx context.Context, title, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.err
}

func (s *failingService) Name() string { return s.name }

func (s *failingService) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// countingService succeeds and records how often it ran.
type countingService struct {
	name string

	mu    sync.Mutex
	calls int
}

func (s *countingService) Send(ctx context.Context, title, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return nil
}

func (s *countingService) Name() string { return s.name }

func (s *countingService) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// testTimeoutError is a net.Error, as returned by network timeouts.
type testTimeoutError struct{}

func (testTimeoutError) Error() string   { return "i/o timeout" }
func (testTimeoutError) Timeout() bool   { return true }
func (testTimeoutError) Temporary() bool { return true }

// stubSleep disables real backoff sleeps and pins the retry count for a test.
func stubSleep(t *testing.T) {
	t.Helper()
	oldSleep := sleepHook
	sleepHook = func(time.Duration) {}
	t.Cleanup(func() { sleepHook = oldSleep })
	oldMax := notifierMaxRetries
	notifierMaxRetries = 3
	t.Cleanup(func() { notifierMaxRetries = oldMax })
}

func waitFor(t *testing.T, m *MultiNotifier) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Wait(ctx); err != nil {
		t.Fatalf("wait failed: %v", err)
	}
}

func TestMultiNotifierRetriesThenSucceeds(t *testing.T) {
	stubSleep(t)
	m := NewMultiNotifier()
	m.SetCooldown(0)
	ctl := &controlled{}
	m.Add(ctl)
	m.Send(context.Background(), "T", "M")
	waitFor(t, m)
	// 2 failures followed by a success.
	if ctl.calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", ctl.calls)
	}
}

func TestRetryClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"http 500", &httpStatusError{code: http.StatusInternalServerError}, 3},
		{"http 503", &httpStatusError{code: http.StatusServiceUnavailable}, 3},
		{"http 429", &httpStatusError{code: http.StatusTooManyRequests}, 3},
		{"http 400", &httpStatusError{code: http.StatusBadRequest}, 1},
		{"http 404", &httpStatusError{code: http.StatusNotFound}, 1},
		{"network", testTimeoutError{}, 3},
		{"context canceled", context.Canceled, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubSleep(t)
			m := NewMultiNotifier()
			m.SetCooldown(0)
			svc := &failingService{name: "svc", err: tc.err}
			m.Add(svc)
			m.Send(context.Background(), "T", "M")
			waitFor(t, m)
			if got := svc.callCount(); got != tc.want {
				t.Fatalf("expected %d attempts, got %d", tc.want, got)
			}
		})
	}
}

func TestRetryStopsWhenContextCancelledDuringBackoff(t *testing.T) {
	m := NewMultiNotifier()
	m.SetCooldown(0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldSleep := sleepHook
	sleepHook = func(time.Duration) { cancel() }
	t.Cleanup(func() { sleepHook = oldSleep })

	svc := &failingService{name: "svc", err: testTimeoutError{}}
	m.Add(svc)
	m.Send(ctx, "T", "M")
	waitFor(t, m)
	if got := svc.callCount(); got != 1 {
		t.Fatalf("expected retries to stop after cancellation, got %d attempts", got)
	}
}

func TestCooldownReservedAtDispatch(t *testing.T) {
	m := NewMultiNotifier()
	m.SetCooldown(time.Minute)
	svc := &countingService{name: "count"}
	m.Add(svc)

	m.Send(context.Background(), "T1", "M1")
	m.Send(context.Background(), "T2", "M2")
	waitFor(t, m)

	if got := svc.callCount(); got != 1 {
		t.Fatalf("expected second send to be skipped by cooldown, got %d calls", got)
	}
}

func TestProviderCooldownReservedAtDispatch(t *testing.T) {
	m := NewMultiNotifier()
	m.SetCooldown(0)
	m.SetProviderCooldown("slow", time.Minute)
	if got := m.ProviderCooldown("slow"); got != time.Minute {
		t.Fatalf("expected provider cooldown 1m, got %v", got)
	}
	svc := &countingService{name: "slow"}
	m.Add(svc)

	m.Send(context.Background(), "T1", "M1")
	m.Send(context.Background(), "T2", "M2")
	waitFor(t, m)

	if got := svc.callCount(); got != 1 {
		t.Fatalf("expected second send to be skipped by provider cooldown, got %d calls", got)
	}
}

func TestWaitBackoffHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitBackoff(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
