package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/history"
)

// TestMain keeps update-history writes out of the repository (or /var/lib)
// during the daemon test suite. Individual tests may override the state
// directory with t.Setenv.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "dockhand-daemon-state-*")
	if err != nil {
		panic(err)
	}
	if os.Getenv("DOCKHAND_STATE_DIR") == "" {
		_ = os.Setenv("DOCKHAND_STATE_DIR", dir)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func readHistory(t *testing.T) []history.Record {
	t.Helper()
	records, err := history.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll history: %v", err)
	}
	return records
}

func TestPerformUpdateRecordsHistorySuccess(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()

	records := readHistory(t)
	if len(records) != 1 {
		t.Fatalf("expected 1 history record, got %d: %+v", len(records), records)
	}
	r := records[0]
	if r.Result != history.Success {
		t.Fatalf("expected success, got %q (%s)", r.Result, r.Error)
	}
	if r.ContainerID != "c1" || r.ContainerName != "c1" {
		t.Fatalf("unexpected container identity: %+v", r)
	}
	if r.OldImage != testOldImage || r.NewImage != "nginx:latest" {
		t.Fatalf("unexpected image fields: %+v", r)
	}
	if r.Timestamp.IsZero() {
		t.Fatal("expected a timestamp")
	}
}

func TestPerformUpdateRecordsHistoryFailure(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	fc := &fakeClient{pulledID: testNewImage, failRecreate: true}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()

	records := readHistory(t)
	if len(records) != 1 {
		t.Fatalf("expected 1 history record, got %d", len(records))
	}
	if records[0].Result != history.Failure {
		t.Fatalf("expected failure, got %q", records[0].Result)
	}
	if records[0].Error == "" {
		t.Fatal("expected the error text to be recorded")
	}
}

// rollbackClient reports a recreate error that describes a rollback.
type rollbackClient struct{ *fakeClient }

func (r *rollbackClient) RecreateContainer(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
	return fmt.Errorf("new container failed verification; rolled back to old container")
}

func TestPerformUpdateRecordsHistoryRollback(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: &rollbackClient{fakeClient: fc}}})
	d.RunOnce()

	records := readHistory(t)
	if len(records) != 1 {
		t.Fatalf("expected 1 history record, got %d", len(records))
	}
	if records[0].Result != history.Rollback {
		t.Fatalf("expected rollback, got %q (%s)", records[0].Result, records[0].Error)
	}
}

func TestHistoryFailureDoesNotBreakUpdate(t *testing.T) {
	dir := t.TempDir()
	blocked := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKHAND_STATE_DIR", blocked)

	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()

	if fc.recreated != 1 {
		t.Fatalf("update must succeed despite history failure, recreated=%d", fc.recreated)
	}
}

func TestRecordHistoryDuration(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := New(config.DefaultConfig(), nil)
	d.Now = func() time.Time { return start.Add(1500 * time.Millisecond) }
	d.recordHistory(docker.Container{ID: "c9", Names: []string{"/nine"}}, "old", "new", start, nil, nil)

	records := readHistory(t)
	if len(records) != 1 || records[0].DurationMS != 1500 {
		t.Fatalf("expected 1500ms duration, got %+v", records)
	}
	if records[0].ContainerName != "nine" {
		t.Fatalf("expected trimmed container name, got %q", records[0].ContainerName)
	}
}

func TestIsRollbackError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("plain failure"), false},
		{fmt.Errorf("new container failed verification; rolled back to old container"), true},
		{fmt.Errorf("rollback was incomplete: remove new container"), true},
	}
	for _, tc := range tests {
		if got := isRollbackError(tc.err); got != tc.want {
			t.Fatalf("isRollbackError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
