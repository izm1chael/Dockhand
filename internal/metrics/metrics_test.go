package metrics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetricsCounters(t *testing.T) {
	// Get initial state
	s := GetSnapshot()
	initialUpdates := s.Updates
	initialFailed := s.UpdatesFailed
	initialRollbacks := s.Rollbacks
	initialCleanup := s.CleanupFailed
	initialPatchSkips := s.PatchWindowSkips
	initialPullSuccess := s.ImagePullsSuccess
	initialPullFailure := s.ImagePullsFailure

	IncUpdate()
	IncUpdateFailed()
	IncRollback()
	IncCleanupFailed()
	IncPatchWindowSkip()
	IncImagePullSuccess()
	IncImagePullFailure()
	SetLastRun(time.Unix(123456789, 0))

	s2 := GetSnapshot()
	if s2.Updates != initialUpdates+1 {
		t.Fatalf("expected updates to increment by 1, got %d", s2.Updates)
	}
	if s2.UpdatesFailed != initialFailed+1 {
		t.Fatalf("expected updates_failed to increment by 1, got %d", s2.UpdatesFailed)
	}
	if s2.Rollbacks != initialRollbacks+1 {
		t.Fatalf("expected rollbacks to increment by 1, got %d", s2.Rollbacks)
	}
	if s2.CleanupFailed != initialCleanup+1 {
		t.Fatalf("expected cleanup_failed to increment by 1, got %d", s2.CleanupFailed)
	}
	if s2.PatchWindowSkips != initialPatchSkips+1 {
		t.Fatalf("expected patch_window_skips to increment by 1, got %d", s2.PatchWindowSkips)
	}
	if s2.ImagePullsSuccess != initialPullSuccess+1 {
		t.Fatalf("expected image_pulls_success to increment by 1, got %d", s2.ImagePullsSuccess)
	}
	if s2.ImagePullsFailure != initialPullFailure+1 {
		t.Fatalf("expected image_pulls_failure to increment by 1, got %d", s2.ImagePullsFailure)
	}
	if s2.LastRun != 123456789 {
		t.Fatalf("expected last run timestamp 123456789, got %d", s2.LastRun)
	}
	wantHuman := time.Unix(123456789, 0).UTC().Format(time.RFC3339)
	if s2.LastRunHuman != wantHuman {
		t.Fatalf("expected LastRunHuman %q, got %q", wantHuman, s2.LastRunHuman)
	}
}

func TestFormatLastRun(t *testing.T) {
	for _, ts := range []int64{0, -1} {
		if got := formatLastRun(ts); got != "never" {
			t.Errorf("formatLastRun(%d) = %q, want %q", ts, got, "never")
		}
	}

	const ts int64 = 123456789
	want := "1973-11-29T21:33:09Z"
	if got := formatLastRun(ts); got != want {
		t.Fatalf("formatLastRun(%d) = %q, want %q", ts, got, want)
	}
	if !strings.HasSuffix(formatLastRun(ts), "Z") {
		t.Fatalf("expected UTC timestamp, got %q", formatLastRun(ts))
	}
}

func TestGetSnapshotLastRunHumanNever(t *testing.T) {
	prev := atomic.SwapInt64(&lastRun, 0)
	t.Cleanup(func() { atomic.StoreInt64(&lastRun, prev) })

	s := GetSnapshot()
	if s.LastRun != 0 {
		t.Fatalf("expected zero LastRun, got %d", s.LastRun)
	}
	if s.LastRunHuman != "never" {
		t.Fatalf("expected LastRunHuman %q, got %q", "never", s.LastRunHuman)
	}
}

func TestObserveUpdateDuration(t *testing.T) {
	// Just verify the function doesn't panic
	ObserveUpdateDuration(1.5)
	ObserveUpdateDuration(30.0)
	ObserveUpdateDuration(120.5)
}

func TestPromHandler(t *testing.T) {
	handler := PromHandler()
	if handler == nil {
		t.Fatal("PromHandler returned nil")
	}
}

func TestJSONHandler(t *testing.T) {
	handler := JSONHandler()
	if handler == nil {
		t.Fatal("JSONHandler returned nil")
	}

	t.Run("GET", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		var snap StatsSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatalf("response is not a StatsSnapshot: %v", err)
		}
	})

	t.Run("HEAD", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/status", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
		}
	})

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(method, "/status", nil))

			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
			}
			if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
				t.Fatalf("Allow = %q, want %q", allow, "GET, HEAD")
			}
		})
	}
}
