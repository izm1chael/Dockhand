package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/daemon"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/retention"
)

// seedRollbackJournal writes a journal with one retained point.
func seedRollbackJournal(t *testing.T, rec retention.Record) {
	t.Helper()
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	j := &retention.Journal{}
	if err := j.Append(nil, rec); err != nil {
		t.Fatalf("append record: %v", err)
	}
	var buf bytes.Buffer
	if _, err := j.WriteTo(&buf); err != nil {
		t.Fatalf("encode journal: %v", err)
	}
	if err := os.WriteFile(daemon.RollbackJournalPath(), buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
}

func TestPrintRollbackPoints(t *testing.T) {
	var buf bytes.Buffer
	if err := printRollbackPoints(&buf); err != nil {
		t.Fatalf("printRollbackPoints (empty): %v", err)
	}
	if !strings.Contains(buf.String(), "no retained rollback points") {
		t.Fatalf("unexpected empty output: %q", buf.String())
	}

	seedRollbackJournal(t, retention.Record{
		ContainerID: "abcdef0123456789", ContainerName: "web", OldImageID: "sha256:old",
		Timestamp: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), Generation: 1,
	})
	buf.Reset()
	if err := printRollbackPoints(&buf); err != nil {
		t.Fatalf("printRollbackPoints: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"abcdef012345", "web", "sha256:old"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q missing %q", out, want)
		}
	}
}

// rollbackFake implements only the methods Rollback uses.
type rollbackFake struct {
	docker.Client
	all     []docker.Container
	renamed map[string]string
	started []string
	removed []string
}

func (f *rollbackFake) ListAllContainers(ctx context.Context) ([]docker.Container, error) {
	return f.all, nil
}

func (f *rollbackFake) RenameContainer(ctx context.Context, containerID, newName string) error {
	if f.renamed == nil {
		f.renamed = make(map[string]string)
	}
	f.renamed[containerID] = newName
	return nil
}

func (f *rollbackFake) StartContainer(ctx context.Context, containerID string) error {
	f.started = append(f.started, containerID)
	return nil
}

func (f *rollbackFake) StopContainer(ctx context.Context, containerID string) error {
	return nil
}

func (f *rollbackFake) RemoveContainer(ctx context.Context, containerID string) error {
	f.removed = append(f.removed, containerID)
	kept := f.all[:0]
	for _, c := range f.all {
		if c.ID != containerID {
			kept = append(kept, c)
		}
	}
	f.all = kept
	return nil
}

func TestRunRollbackCLI(t *testing.T) {
	seedRollbackJournal(t, retention.Record{
		ContainerID: "oldid", ContainerName: "myapp", OldImageID: "sha256:old",
		Timestamp: time.Now(), Generation: 1,
	})
	fc := &rollbackFake{all: []docker.Container{
		{ID: "oldid", Names: []string{"/myapp-old-1"}},
		{ID: "newid", Names: []string{"/myapp"}},
	}}
	if err := runRollback(context.Background(), []daemon.Host{{Name: "test", Client: fc}}, "myapp"); err != nil {
		t.Fatalf("runRollback: %v", err)
	}
	if fc.renamed["oldid"] != "myapp" {
		t.Fatalf("retained container not renamed: %v", fc.renamed)
	}
	if len(fc.started) != 1 || fc.started[0] != "oldid" {
		t.Fatalf("retained container not started: %v", fc.started)
	}
	if len(fc.removed) != 1 || fc.removed[0] != "newid" {
		t.Fatalf("current container not removed: %v", fc.removed)
	}
}
