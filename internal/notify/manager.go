package notify

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/dockhand/dockhand/internal/logging"
)

// DefaultNotifierCooldown is the default cooldown between notifications to the same service
// Reduced to a small delay to avoid suppressing distinct events (e.g., rapid updates across a stack).
var DefaultNotifierCooldown = 100 * time.Millisecond

// NotifierRetry settings (can be tuned in tests)
var notifierMaxRetries = 3
var notifierBaseBackoff = 100 * time.Millisecond

// notifierBackoffJitter adds up to this random duration to backoff (to avoid thundering herd)
var notifierBackoffJitter = 0 * time.Millisecond

// sleepHook, when non-nil, replaces the timer wait in tests. Production code
// leaves it nil so backoff waits use a context-aware timer.
var sleepHook func(time.Duration)

// Service is the interface all notifiers must implement
type Service interface {
	Send(ctx context.Context, title, message string) error
	Name() string
}

// MultiNotifier bundles all active services
type MultiNotifier struct {
	services []Service
	// lastSent tracks last dispatch per service name (reserved at dispatch time)
	lastSent map[string]time.Time
	// cooldown applies to all services by default; can be overridden in tests
	cooldown time.Duration
	// per-provider cooldowns
	providerCooldowns map[string]time.Duration
	mu                sync.Mutex
	wg                sync.WaitGroup
	// closing is set while Wait is draining so no new sends are registered.
	closing bool
}

// httpClient is shared by notifiers so connections can be reused.
var httpClient = &http.Client{Timeout: 10 * time.Second}

// SetProviderCooldown sets a cooldown for a named provider (by Service.Name())
func (m *MultiNotifier) SetProviderCooldown(name string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.providerCooldowns == nil {
		m.providerCooldowns = make(map[string]time.Duration)
	}
	m.providerCooldowns[name] = d
}

// ProviderCooldown returns the cooldown for a given provider or the global default
func (m *MultiNotifier) ProviderCooldown(name string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providerCooldownLocked(name)
}

// providerCooldownLocked returns the provider cooldown; caller must hold m.mu.
func (m *MultiNotifier) providerCooldownLocked(name string) time.Duration {
	if v, ok := m.providerCooldowns[name]; ok {
		return v
	}
	return m.cooldown
}

// NewMultiNotifier returns a MultiNotifier with default cooldown settings.
func NewMultiNotifier() *MultiNotifier {
	return &MultiNotifier{services: make([]Service, 0), lastSent: make(map[string]time.Time), cooldown: DefaultNotifierCooldown}
}

// Wait waits for pending notification sends to complete or until the provided
// context is cancelled. New sends are not registered while waiting.
func (m *MultiNotifier) Wait(ctx context.Context) error {
	m.mu.Lock()
	m.closing = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.closing = false
		m.mu.Unlock()
	}()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Add appends a non-nil Service to the notifier's list of active services.
func (m *MultiNotifier) Add(s Service) {
	if s == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.services = append(m.services, s)
}

// Len returns the number of registered notification services.
func (m *MultiNotifier) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.services)
}

// SetCooldown allows tests or callers to adjust global cooldown
func (m *MultiNotifier) SetCooldown(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cooldown = d
}

// ResetLastSent resets the last-sent timestamp for a service (tests)
func (m *MultiNotifier) ResetLastSent(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.lastSent, name)
}

// startSend reserves the cooldown slot and registers the send atomically.
// It returns false when the service is cooling down or the notifier is shutting down.
func (m *MultiNotifier) startSend(name string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return false
	}
	if m.lastSent == nil {
		m.lastSent = make(map[string]time.Time)
	}
	if last, ok := m.lastSent[name]; ok {
		elapsed := now.Sub(last)
		// A negative elapsed time means the clock moved backwards; treat it as expired.
		if elapsed >= 0 && elapsed < m.providerCooldownLocked(name) {
			return false
		}
	}
	m.lastSent[name] = now
	m.wg.Add(1)
	return true
}

// Send sends notifications to all services with per-service retries and a cooldown to avoid spamming.
func (m *MultiNotifier) Send(ctx context.Context, title, message string) {
	now := time.Now()
	m.mu.Lock()
	services := append([]Service(nil), m.services...)
	m.mu.Unlock()
	for _, s := range services {
		name := s.Name()
		if !m.startSend(name, now) {
			logging.Get().Warn().Str("service", name).Msg("skipping notification due to cooldown or shutdown")
			continue
		}
		go func(svc Service, svcName string) {
			defer m.wg.Done()
			if err := m.sendWithRetries(ctx, svc, title, message, svcName); err != nil {
				logging.Get().Error().Err(err).Str("service", svcName).Msg("all notification retries failed")
			}
		}(s, name)
	}
}

// httpStatusError is returned when an HTTP request completes with a non-2xx
// status so the retry loop can classify it as transient or permanent.
type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("api returned status %d", e.code) }

// isRetryable reports whether err is worth retrying. HTTP 429 and HTTP 5xx
// are transient, while other HTTP 4xx responses and context errors are
// permanent. Network errors and opaque provider errors keep the historical
// retry behavior.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.code == http.StatusTooManyRequests || statusErr.code >= 500
	}
	return true
}

// waitBackoff waits for d or until ctx is cancelled, whichever comes first.
func waitBackoff(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sleepHook != nil {
		sleepHook(d)
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// sendWithRetries attempts to send a notification with retries and backoff. Returns last error if any.
func (m *MultiNotifier) sendWithRetries(ctx context.Context, s Service, title, message, name string) error {
	var lastErr error
	for attempt := 1; attempt <= notifierMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.Send(ctx, title, message)
		if err == nil {
			logging.Get().Debug().Str("service", name).Msg("notification sent")
			return nil
		}
		lastErr = err
		logging.Get().Warn().Err(err).Str("service", name).Int("attempt", attempt).Msg("notification attempt failed")
		if !isRetryable(err) {
			return err
		}
		if attempt < notifierMaxRetries {
			if err := waitBackoff(ctx, m.backoffDuration(attempt)); err != nil {
				return err
			}
		}
	}
	return lastErr
}

// backoffDuration returns the computed backoff including optional jitter for the given attempt
func (m *MultiNotifier) backoffDuration(attempt int) time.Duration {
	d := notifierBaseBackoff * time.Duration(1<<uint(attempt-1))
	if notifierBackoffJitter > 0 {
		// Use crypto/rand to generate non-predictable jitter for backoff
		max := big.NewInt(int64(notifierBackoffJitter))
		if n, err := crand.Int(crand.Reader, max); err == nil {
			d += time.Duration(n.Int64())
		}
	}
	return d
}

// postJSON is a shared helper used by providers
func postJSON(ctx context.Context, url string, data interface{}) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	client := httpClient
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 {
		return &httpStatusError{code: resp.StatusCode}
	}
	return nil
}
