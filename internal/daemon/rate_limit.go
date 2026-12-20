package daemon

import (
	"strings"
	"time"
)

const (
	// rateLimitBaseBackoff is the first wait after a registry reports rate
	// limiting. It doubles per consecutive failure.
	rateLimitBaseBackoff = 30 * time.Second
	// rateLimitMaxBackoff caps the exponential growth.
	rateLimitMaxBackoff = 30 * time.Minute
)

// rateLimitInfo tracks rate-limit state for one registry host.
type rateLimitInfo struct {
	failures     int
	backoffUntil time.Time
	// notified is true once the current backoff episode has produced a
	// notification, so repeats are suppressed.
	notified bool
}

// registryHost returns the registry host an image reference belongs to.
// References without an explicit registry are served by Docker Hub.
func registryHost(image string) string {
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		return strings.ToLower(parts[0])
	}
	return "docker.io"
}

// isRateLimitError reports whether a pull error is attributable to registry
// rate limiting (HTTP 429 or its common textual forms).
func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{"429", "too many requests", "toomanyrequests", "rate limit", "ratelimit"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// rateLimitBackoff returns the exponential backoff for the given number of
// consecutive rate-limit failures, capped at rateLimitMaxBackoff.
func rateLimitBackoff(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	backoff := rateLimitBaseBackoff
	for i := 1; i < failures && backoff < rateLimitMaxBackoff; i++ {
		backoff *= 2
	}
	if backoff > rateLimitMaxBackoff {
		backoff = rateLimitMaxBackoff
	}
	return backoff
}

// registryBackoff reports the remaining backoff for the image's registry.
func (d *Daemon) registryBackoff(image string) (time.Duration, bool) {
	host := registryHost(image)
	now := d.now()
	d.rateMu.Lock()
	defer d.rateMu.Unlock()
	info := d.rateLimits[host]
	if info == nil || !info.backoffUntil.After(now) {
		return 0, false
	}
	return info.backoffUntil.Sub(now), true
}

// noteRateLimit records a rate-limited pull failure for the image's registry
// and returns the newly applied backoff plus whether a notification should be
// sent (true only for the first failure of a backoff episode).
func (d *Daemon) noteRateLimit(image string) (time.Duration, bool) {
	host := registryHost(image)
	now := d.now()
	d.rateMu.Lock()
	defer d.rateMu.Unlock()
	if d.rateLimits == nil {
		d.rateLimits = make(map[string]*rateLimitInfo)
	}
	info := d.rateLimits[host]
	if info == nil {
		info = &rateLimitInfo{}
		d.rateLimits[host] = info
	}
	if !info.backoffUntil.After(now) {
		// The previous episode is over; a new one may notify again.
		info.notified = false
	}
	info.failures++
	backoff := rateLimitBackoff(info.failures)
	info.backoffUntil = now.Add(backoff)
	notify := !info.notified
	info.notified = true
	return backoff, notify
}

// clearRateLimit resets the registry state after a successful pull.
func (d *Daemon) clearRateLimit(image string) {
	host := registryHost(image)
	d.rateMu.Lock()
	defer d.rateMu.Unlock()
	delete(d.rateLimits, host)
}
