package metrics

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/logging"
)

const (
	// defaultInfluxInterval is used when the configured push interval is not
	// positive, since time.NewTicker panics for such intervals.
	defaultInfluxInterval = time.Minute
	// maxInfluxErrorBody bounds how much of an error response body is read and
	// included in the returned error/log entry.
	maxInfluxErrorBody = 4 << 10
)

// StartInfluxPusher starts a background loop to push metrics to InfluxDB.
func StartInfluxPusher(ctx context.Context, url, token, org, bucket string, interval time.Duration) {
	if url == "" || bucket == "" {
		return
	}
	if interval <= 0 {
		logging.Get().Warn().
			Dur("interval", interval).
			Dur("default", defaultInfluxInterval).
			Msg("invalid influxdb push interval; using default")
		interval = defaultInfluxInterval
	}
	logging.Get().Info().Str("url", url).Dur("interval", interval).Msg("starting influxdb pusher")

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	client := &http.Client{Timeout: 5 * time.Second}
	writeURL := influxWriteURL(url, org, bucket)
	host := instanceHostname()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := pushToInflux(ctx, client, writeURL, token, host); err != nil {
				logging.Get().Error().Err(err).Msg("influxdb push failed")
			}
		}
	}
}

// influxWriteURL builds the InfluxDB v2 write endpoint, encoding query values
// so that org/bucket names containing spaces, '&', '#', or unicode are safe.
func influxWriteURL(baseURL, org, bucket string) string {
	q := url.Values{}
	q.Set("org", org)
	q.Set("bucket", bucket)
	q.Set("precision", "s")
	return strings.TrimRight(baseURL, "/") + "/api/v2/write?" + q.Encode()
}

// instanceHostname returns the hostname used to tag pushed points so that
// multiple Dockhand instances can write to the same bucket without collisions.
func instanceHostname() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "unknown"
	}
	return host
}

// buildInfluxLine renders a StatsSnapshot as an InfluxDB line-protocol point.
func buildInfluxLine(s StatsSnapshot, host string, now time.Time) string {
	if host == "" {
		host = "unknown"
	}
	fields := []string{
		fmt.Sprintf("updates=%di", s.Updates),
		fmt.Sprintf("updates_failed=%di", s.UpdatesFailed),
		fmt.Sprintf("rollbacks=%di", s.Rollbacks),
		fmt.Sprintf("cleanup_failed=%di", s.CleanupFailed),
		fmt.Sprintf("patch_window_skips=%di", s.PatchWindowSkips),
		fmt.Sprintf("image_pulls_success=%di", s.ImagePullsSuccess),
		fmt.Sprintf("image_pulls_failure=%di", s.ImagePullsFailure),
		fmt.Sprintf("last_run=%di", s.LastRun),
		`last_run_human="` + escapeInfluxStringField(s.LastRunHuman) + `"`,
	}
	return fmt.Sprintf("dockhand,host=%s %s %d",
		escapeInfluxTag(host), strings.Join(fields, ","), now.Unix())
}

// escapeInfluxTag escapes characters that are special in line-protocol tag
// values.
func escapeInfluxTag(v string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`,`, `\,`,
		` `, `\ `,
		`=`, `\=`,
	).Replace(v)
}

// escapeInfluxStringField escapes characters that are special in quoted
// line-protocol string field values.
func escapeInfluxStringField(v string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
	).Replace(v)
}

// pushToInflux sends one point to InfluxDB. The request is bound to ctx so a
// shutdown can cancel an in-flight push.
func pushToInflux(ctx context.Context, client *http.Client, writeURL, token, host string) error {
	s := GetSnapshot()
	line := buildInfluxLine(s, host, time.Now())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, writeURL, strings.NewReader(line))
	if err != nil {
		return fmt.Errorf("influxdb request creation failed: %w", err)
	}

	req.Header.Set("Authorization", "Token "+token)
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("influxdb push failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxInfluxErrorBody+1))
		if readErr != nil {
			return fmt.Errorf("influxdb rejected metrics: status %d (reading body: %v)", resp.StatusCode, readErr)
		}
		if len(body) > maxInfluxErrorBody {
			body = append(body[:maxInfluxErrorBody], []byte("...")...)
		}
		return fmt.Errorf("influxdb rejected metrics: status %d: %s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// Drain a bounded amount so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxInfluxErrorBody))
	return nil
}
