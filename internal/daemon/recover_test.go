package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/state"
)

type fakeClientForRecover struct {
	containers []docker.Container
	running    []docker.Container
	renamed    map[string]string // containerID -> newName
	stopped    []string
}

func (f *fakeClientForRecover) ListRunningContainers(ctx context.Context) ([]docker.Container, error) {
	return f.running, nil
}
func (f *fakeClientForRecover) ListAllContainers(ctx context.Context) ([]docker.Container, error) {
	return f.containers, nil
}
func (f *fakeClientForRecover) PullImage(ctx context.Context, image string) (string, string, error) {
	return "", "", nil
}
func (f *fakeClientForRecover) RecreateContainer(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
	return nil
}
func (f *fakeClientForRecover) RemoveImage(ctx context.Context, imageID string) error { return nil }
func (f *fakeClientForRecover) RenameContainer(ctx context.Context, containerID, newName string) error {
	if f.renamed == nil {
		f.renamed = make(map[string]string)
	}
	f.renamed[containerID] = newName
	return nil
}
func (f *fakeClientForRecover) SpawnWorker(ctx context.Context, image string, cmd []string, opts docker.WorkerOptions) (string, error) {
	return "", nil
}
func (f *fakeClientForRecover) ReplaceContainer(ctx context.Context, targetID, newImage string) error {
	return nil
}

// fakeClientForRecoverStoppable adds the optional StopContainer capability
// that the bundled docker client does not implement yet.
type fakeClientForRecoverStoppable struct {
	*fakeClientForRecover
}

func (f *fakeClientForRecoverStoppable) StopContainer(ctx context.Context, containerID string) error {
	f.stopped = append(f.stopped, containerID)
	return nil
}

func newRecoverDaemon(cli docker.Client) *Daemon {
	return &Daemon{cfg: config.DefaultConfig(), hosts: []Host{{Name: "test", Client: cli}}, notifier: nil}
}

func addRenameRecord(t *testing.T, containerID, tmpName, origName string) {
	t.Helper()
	if err := state.AddRenameRecord(state.RenameRecord{ContainerID: containerID, TmpName: tmpName, OrigName: origName, Timestamp: time.Now()}); err != nil {
		t.Fatalf("failed to setup state: %v", err)
	}
}

func assertNoRenameRecords(t *testing.T) {
	t.Helper()
	all, err := state.GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("expected state records to be cleaned up, got %v", all)
	}
}

func TestRecoverStaleOldRenamesWhenNoNewContainer(t *testing.T) {
	// configure state dir for test
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	// record the rename that we expect to recover
	addRenameRecord(t, "oldid", "myapp-old-123", "myapp")
	fc := &fakeClientForRecover{
		containers: []docker.Container{{ID: "oldid", Names: []string{"/myapp-old-123"}}},
	}
	newRecoverDaemon(fc).recoverStaleOldContainers(context.Background())
	if newName, ok := fc.renamed["oldid"]; !ok || newName != "myapp" {
		t.Fatalf("expected rename of oldid to myapp, got %v", fc.renamed)
	}
	assertNoRenameRecords(t)
}

func TestRecoverStaleOldNoRenameWhenNewExists(t *testing.T) {
	fc := &fakeClientForRecover{
		containers: []docker.Container{
			{ID: "oldid", Names: []string{"/myapp-old-123"}},
			{ID: "newid", Names: []string{"/myapp"}},
		},
	}
	newRecoverDaemon(fc).recoverStaleOldContainers(context.Background())
	if len(fc.renamed) != 0 {
		t.Fatalf("expected no renames, got %v", fc.renamed)
	}
}

func TestRecoverStaleWithReplacementStopsOldContainer(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	addRenameRecord(t, "oldid", "myapp-old-123", "myapp")
	base := &fakeClientForRecover{
		containers: []docker.Container{
			{ID: "oldid", Names: []string{"/myapp-old-123"}},
			{ID: "newid", Names: []string{"/myapp"}},
		},
		// both containers are running: the old one must be stopped, not renamed
		running: []docker.Container{{ID: "oldid"}, {ID: "newid"}},
	}
	fc := &fakeClientForRecoverStoppable{fakeClientForRecover: base}
	newRecoverDaemon(fc).recoverStaleOldContainers(context.Background())

	if len(base.stopped) != 1 || base.stopped[0] != "oldid" {
		t.Fatalf("expected oldid to be stopped, got %v", base.stopped)
	}
	if len(base.renamed) != 0 {
		t.Fatalf("expected no renames when the replacement exists, got %v", base.renamed)
	}
	assertNoRenameRecords(t)
}

func TestRecoverStaleWithReplacementStoppedOldClearsRecord(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	addRenameRecord(t, "oldid", "myapp-old-123", "myapp")
	fc := &fakeClientForRecover{
		containers: []docker.Container{
			{ID: "oldid", Names: []string{"/myapp-old-123"}},
			{ID: "newid", Names: []string{"/myapp"}},
		},
		// only the replacement is running
		running: []docker.Container{{ID: "newid"}},
	}
	newRecoverDaemon(fc).recoverStaleOldContainers(context.Background())

	if len(fc.renamed) != 0 {
		t.Fatalf("expected no renames, got %v", fc.renamed)
	}
	if len(fc.stopped) != 0 {
		t.Fatalf("expected stopped old container to be left alone, got %v", fc.stopped)
	}
	assertNoRenameRecords(t)
}

func TestRecoverStaleWithReplacementKeepsRecordWithoutStopper(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	addRenameRecord(t, "oldid", "myapp-old-123", "myapp")
	fc := &fakeClientForRecover{
		containers: []docker.Container{
			{ID: "oldid", Names: []string{"/myapp-old-123"}},
			{ID: "newid", Names: []string{"/myapp"}},
		},
		running: []docker.Container{{ID: "oldid"}, {ID: "newid"}},
	}
	newRecoverDaemon(fc).recoverStaleOldContainers(context.Background())

	if len(fc.renamed) != 0 {
		t.Fatalf("expected no renames, got %v", fc.renamed)
	}
	all, err := state.GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("expected the record to be kept when the stale container cannot be stopped, got %v", all)
	}
}
