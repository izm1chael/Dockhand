package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestInfluxWriteURL(t *testing.T) {
	const (
		base   = "http://influx.example:8086/"
		org    = "my org & team #1"
		bucket = "metrics/équipe"
	)
	got := influxWriteURL(base, org, bucket)

	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("influxWriteURL returned an unparseable URL %q: %v", got, err)
	}
	if u.Scheme != "http" || u.Host != "influx.example:8086" {
		t.Fatalf("unexpected scheme/host in %q", got)
	}
	if u.Path != "/api/v2/write" {
		t.Fatalf("unexpected path %q in %q", u.Path, got)
	}
	q := u.Query()
	if q.Get("org") != org {
		t.Fatalf("org = %q, want %q (URL %q)", q.Get("org"), org, got)
	}
	if q.Get("bucket") != bucket {
		t.Fatalf("bucket = %q, want %q (URL %q)", q.Get("bucket"), bucket, got)
	}
	if q.Get("precision") != "s" {
		t.Fatalf("precision = %q, want %q", q.Get("precision"), "s")
	}
}

func TestBuildInfluxLine(t *testing.T) {
	s := StatsSnapshot{
		Updates:           1,
		UpdatesFailed:     2,
		Rollbacks:         3,
		CleanupFailed:     4,
		PatchWindowSkips:  5,
		ImagePullsSuccess: 6,
		ImagePullsFailure: 7,
		LastRun:           123456789,
		LastRunHuman:      "2023-11-14T22:13:20Z",
	}
	got := buildInfluxLine(s, "my host,rack=1", time.Unix(1700000000, 0))
	want := `dockhand,host=my\ host\,rack\=1 updates=1i,updates_failed=2i,rollbacks=3i,cleanup_failed=4i,patch_window_skips=5i,image_pulls_success=6i,image_pulls_failure=7i,last_run=123456789i,last_run_human="2023-11-14T22:13:20Z" 1700000000`
	if got != want {
		t.Fatalf("buildInfluxLine mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestBuildInfluxLineEscapingAndDefaults(t *testing.T) {
	s := StatsSnapshot{LastRunHuman: `a"b\c`}
	got := buildInfluxLine(s, "", time.Unix(1, 0))

	if !strings.HasPrefix(got, "dockhand,host=unknown ") {
		t.Fatalf("expected unknown host tag, got %q", got)
	}
	if !strings.Contains(got, `last_run_human="a\"b\\c"`) {
		t.Fatalf("string field was not escaped correctly: %q", got)
	}
	if !strings.Contains(got, "last_run=0i") {
		t.Fatalf("last_run must be an integer field: %q", got)
	}
}

func TestPushToInflux(t *testing.T) {
	var got struct {
		method      string
		path        string
		query       url.Values
		auth        string
		contentType string
		body        string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method = r.Method
		got.path = r.URL.Path
		got.query = r.URL.Query()
		got.auth = r.Header.Get("Authorization")
		got.contentType = r.Header.Get("Content-Type")
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		got.body = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	writeURL := influxWriteURL(srv.URL, "my org", "my bucket")
	if err := pushToInflux(context.Background(), srv.Client(), writeURL, "secret", "test-host"); err != nil {
		t.Fatalf("pushToInflux returned error: %v", err)
	}

	if got.method != http.MethodPost {
		t.Fatalf("method = %q, want POST", got.method)
	}
	if got.path != "/api/v2/write" {
		t.Fatalf("path = %q, want /api/v2/write", got.path)
	}
	if got.query.Get("org") != "my org" || got.query.Get("bucket") != "my bucket" {
		t.Fatalf("unexpected query: %v", got.query)
	}
	if got.auth != "Token secret" {
		t.Fatalf("Authorization = %q, want %q", got.auth, "Token secret")
	}
	if got.contentType != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got.contentType)
	}
	if !strings.HasPrefix(got.body, "dockhand,host=test-host ") {
		t.Fatalf("missing host tag in line: %q", got.body)
	}
	for _, field := range []string{
		"updates=",
		"updates_failed=",
		"rollbacks=",
		"cleanup_failed=",
		"patch_window_skips=",
		"image_pulls_success=",
		"image_pulls_failure=",
		"last_run=",
		"last_run_human=",
	} {
		if !strings.Contains(got.body, field) {
			t.Errorf("line protocol is missing field %q: %s", field, got.body)
		}
	}
}

func TestPushToInfluxErrorIncludesResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "unable to parse line protocol")
	}))
	defer srv.Close()

	err := pushToInflux(context.Background(), srv.Client(), srv.URL, "token", "host")
	if err == nil {
		t.Fatal("expected an error for a 400 response")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Fatalf("error does not mention status: %v", err)
	}
	if !strings.Contains(err.Error(), "unable to parse line protocol") {
		t.Fatalf("error does not include response body: %v", err)
	}
}

func TestPushToInfluxBoundsErrorBody(t *testing.T) {
	payload := strings.Repeat("Q", maxInfluxErrorBody*2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, payload)
	}))
	defer srv.Close()

	err := pushToInflux(context.Background(), srv.Client(), srv.URL, "token", "host")
	if err == nil {
		t.Fatal("expected an error for a 500 response")
	}
	if !strings.Contains(err.Error(), "...") {
		t.Fatalf("expected truncation marker in error: %v", err)
	}
	if n := strings.Count(err.Error(), "Q"); n > maxInfluxErrorBody {
		t.Fatalf("error body was not bounded: got %d bytes", n)
	}
}

func TestPushToInfluxHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := pushToInflux(ctx, &http.Client{Timeout: time.Second}, "http://127.0.0.1:1/api/v2/write", "token", "host")
	if err == nil {
		t.Fatal("expected an error from a canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestStartInfluxPusherNonPositiveIntervalFallsBack(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // return immediately; a zero ticker would panic before this

			done := make(chan struct{})
			go func() {
				defer close(done)
				StartInfluxPusher(ctx, "http://127.0.0.1:1", "token", "org", "bucket", interval)
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("StartInfluxPusher did not return after context cancellation")
			}
		})
	}
}
