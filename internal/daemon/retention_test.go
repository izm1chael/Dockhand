package daemon

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/retention"
	"github.com/dockhand/dockhand/internal/state"
)

// retentionFake implements docker.Client plus the optional capabilities used
// by retention, image cleanup and rollback.
type retentionFake struct {
	mu         sync.Mutex
	containers []docker.Container
	all        []docker.Container
	allSet     bool
	retained   []docker.Container
	images     []docker.ImageInfo

	pulledID          string
	startErr          map[string]error
	opts              []docker.RecreateOptions
	recreated         []string
	removedContainers []string
	removedImages     []string
	renamed           map[string]string
	started           []string
	stopped           []string
}

func (f *retentionFake) setRunning(cs ...docker.Container) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers = cs
}

func (f *retentionFake) setAll(cs ...docker.Container) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.all = cs
	f.allSet = true
}

func (f *retentionFake) ListRunningContainers(ctx context.Context) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]docker.Container(nil), f.containers...), nil
}

func (f *retentionFake) ListAllContainers(ctx context.Context) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := f.containers
	if f.allSet {
		base = f.all
	}
	out := append([]docker.Container(nil), base...)
	return append(out, f.retained...), nil
}

func (f *retentionFake) PullImage(ctx context.Context, image string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.pulledID
	if id == "" {
		id = testNewImage
	}
	return id, "", nil
}

func (f *retentionFake) RecreateContainer(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opts = append(f.opts, opts)
	f.recreated = append(f.recreated, c.ID)
	if opts.RetainOld {
		f.retained = append(f.retained, docker.Container{
			ID:      c.ID,
			ImageID: c.ImageID,
			Names:   []string{"/" + containerName(c) + "-old-123"},
		})
	}
	if f.allSet && !opts.RetainOld {
		f.all = slices.DeleteFunc(f.all, func(other docker.Container) bool { return other.ID == c.ID })
	}
	return nil
}

func (f *retentionFake) RemoveImage(ctx context.Context, imageID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedImages = append(f.removedImages, imageID)
	return nil
}

func (f *retentionFake) RenameContainer(ctx context.Context, containerID, newName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renamed == nil {
		f.renamed = make(map[string]string)
	}
	f.renamed[containerID] = newName
	for i := range f.all {
		if f.all[i].ID == containerID {
			f.all[i].Names = []string{"/" + newName}
		}
	}
	return nil
}

func (f *retentionFake) SpawnWorker(ctx context.Context, image string, cmd []string, opts docker.WorkerOptions) (string, error) {
	return "", nil
}

func (f *retentionFake) ReplaceContainer(ctx context.Context, targetID, newImage string) error {
	return nil
}

func (f *retentionFake) ListImages(ctx context.Context) ([]docker.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]docker.ImageInfo(nil), f.images...), nil
}

func (f *retentionFake) StartContainer(ctx context.Context, containerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.startErr[containerID]; err != nil {
		return err
	}
	f.started = append(f.started, containerID)
	return nil
}

func (f *retentionFake) StopContainer(ctx context.Context, containerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, containerID)
	return nil
}

func (f *retentionFake) RemoveContainer(ctx context.Context, containerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedContainers = append(f.removedContainers, containerID)
	f.all = slices.DeleteFunc(f.all, func(other docker.Container) bool { return other.ID == containerID })
	f.containers = slices.DeleteFunc(f.containers, func(other docker.Container) bool { return other.ID == containerID })
	f.retained = slices.DeleteFunc(f.retained, func(other docker.Container) bool { return other.ID == containerID })
	return nil
}

func (f *retentionFake) snapshots() (opts []docker.RecreateOptions, removedContainers, removedImages, started []string, renamed map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	opts = append([]docker.RecreateOptions(nil), f.opts...)
	removedContainers = append([]string(nil), f.removedContainers...)
	removedImages = append([]string(nil), f.removedImages...)
	started = append([]string(nil), f.started...)
	renamed = make(map[string]string, len(f.renamed))
	for k, v := range f.renamed {
		renamed[k] = v
	}
	return opts, removedContainers, removedImages, started, renamed
}

// newRetentionDaemon isolates state and builds a daemon with a full-day window.
func newRetentionDaemon(t *testing.T, cfg *config.Config, cli docker.Client) *Daemon {
	t.Helper()
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	cfg.PatchWindow = fullDayWindow
	return New(cfg, []Host{{Name: "test", Client: cli}})
}

func webContainer(id, imageID string) docker.Container {
	return docker.Container{
		ID:      id,
		Image:   "nginx:latest",
		ImageID: imageID,
		Labels:  map[string]string{},
		Names:   []string{"/" + id},
	}
}

func TestRollbackRetentionKeepsLastN(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.RollbackRetention = "keep-last:2"
	cfg.ImageCleanup = "none"
	fc := &retentionFake{}
	d := newRetentionDaemon(t, cfg, fc)

	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("c%d", i)
		fc.setRunning(webContainer(id, "sha256:img-"+id))
		d.RunOnce()
	}

	points, err := ListRollbackPoints()
	if err != nil {
		t.Fatalf("ListRollbackPoints: %v", err)
	}
	var ids []string
	for _, p := range points {
		ids = append(ids, p.ContainerID)
	}
	if want := []string{"c3", "c2"}; !slices.Equal(ids, want) {
		t.Fatalf("retained points = %v, want %v", ids, want)
	}

	opts, removedContainers, _, _, _ := fc.snapshots()
	for i, o := range opts {
		if !o.RetainOld {
			t.Fatalf("update %d did not ask to retain the old container", i)
		}
	}
	if !slices.Contains(removedContainers, "c1") {
		t.Fatalf("oldest retained container c1 was not pruned: %v", removedContainers)
	}
	if slices.Contains(removedContainers, "c2") || slices.Contains(removedContainers, "c3") {
		t.Fatalf("policy removed retained containers that should survive: %v", removedContainers)
	}
}

func TestRollbackRetentionPrunesByAge(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.RollbackRetention = "age:1h"
	cfg.ImageCleanup = "none"
	fc := &retentionFake{}
	d := newRetentionDaemon(t, cfg, fc)
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return base }

	fc.setRunning(webContainer("c1", "sha256:img-c1"))
	d.RunOnce()
	d.Now = func() time.Time { return base.Add(2 * time.Hour) }
	fc.setRunning(webContainer("c2", "sha256:img-c2"))
	d.RunOnce()

	points, err := ListRollbackPoints()
	if err != nil {
		t.Fatalf("ListRollbackPoints: %v", err)
	}
	if len(points) != 1 || points[0].ContainerID != "c2" {
		t.Fatalf("retained points = %+v, want only c2", points)
	}
	if _, removedContainers, _, _, _ := fc.snapshots(); !slices.Contains(removedContainers, "c1") {
		t.Fatalf("expired retained container c1 was not pruned: %v", removedContainers)
	}
}

func TestRollbackRetentionDisabledRemovesOld(t *testing.T) {
	cfg := config.DefaultConfig() // rollback_retention defaults to none
	cfg.ImageCleanup = "none"
	fc := &retentionFake{}
	d := newRetentionDaemon(t, cfg, fc)

	fc.setRunning(webContainer("c1", testOldImage))
	d.RunOnce()

	opts, removedContainers, _, _, _ := fc.snapshots()
	if len(opts) != 1 || opts[0].RetainOld {
		t.Fatalf("retention disabled but RetainOld was set: %+v", opts)
	}
	points, err := ListRollbackPoints()
	if err != nil {
		t.Fatalf("ListRollbackPoints: %v", err)
	}
	if len(points) != 0 {
		t.Fatalf("retention disabled but points were recorded: %+v", points)
	}
	if len(removedContainers) != 0 {
		t.Fatalf("retention disabled but containers were removed by the daemon: %v", removedContainers)
	}
}

func TestRecoverySkipsRetainedContainers(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	if err := state.AddRenameRecord(state.RenameRecord{
		ContainerID: "oldid", TmpName: "myapp-old-123", OrigName: "myapp", Timestamp: time.Now(), Retained: true,
	}); err != nil {
		t.Fatalf("setup state: %v", err)
	}
	base := &fakeClientForRecover{
		containers: []docker.Container{
			{ID: "oldid", Names: []string{"/myapp-old-123"}},
			{ID: "newid", Names: []string{"/myapp"}},
		},
		running: []docker.Container{{ID: "oldid"}, {ID: "newid"}},
	}
	newRecoverDaemon(&fakeClientForRecoverStoppable{fakeClientForRecover: base}).recoverStaleOldContainers(context.Background())

	if len(base.stopped) != 0 || len(base.renamed) != 0 {
		t.Fatalf("recovery touched a retained container: stopped=%v renamed=%v", base.stopped, base.renamed)
	}
	records, err := state.GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("retained rename record was cleared: %v", records)
	}
}

func TestShouldManageSkipsRetainedContainers(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	d := New(config.DefaultConfig(), nil)

	labeled := docker.Container{
		ID: "labeled", Image: "nginx:latest",
		Labels: map[string]string{docker.RollbackRetainedLabel: "true"},
		Names:  []string{"/labeled"},
	}
	if d.shouldManage(labeled) {
		t.Fatal("a container carrying the retained label must not be managed")
	}

	if err := state.AddRenameRecord(state.RenameRecord{
		ContainerID: "oldid", TmpName: "app-old-1", OrigName: "app", Retained: true,
	}); err != nil {
		t.Fatalf("setup state: %v", err)
	}
	recorded := docker.Container{ID: "oldid", Image: "nginx:latest", Labels: map[string]string{}, Names: []string{"/app-old-1"}}
	if d.shouldManage(recorded) {
		t.Fatal("a container recorded as a retained rollback point must not be managed")
	}

	normal := docker.Container{ID: "normal", Image: "nginx:latest", Labels: map[string]string{}, Names: []string{"/normal"}}
	if !d.shouldManage(normal) {
		t.Fatal("a normal container should still be managed")
	}
}

func TestRollbackRestoresRetainedContainer(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	if err := updateRollbackJournal(func(j *retention.Journal) error {
		return j.Append(nil, retention.Record{
			ContainerID: "oldid", ContainerName: "myapp", OldImageID: "sha256:old",
			Timestamp: time.Now(), Generation: 1,
		})
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	fc := &retentionFake{}
	fc.setAll(
		docker.Container{ID: "oldid", ImageID: "sha256:old", Names: []string{"/myapp-old-123"}},
		docker.Container{ID: "newid", ImageID: "sha256:new", Names: []string{"/myapp"}},
	)

	rec, err := Rollback(context.Background(), []Host{{Name: "test", Client: fc}}, "myapp")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rec.ContainerID != "oldid" {
		t.Fatalf("rolled back %q, want oldid", rec.ContainerID)
	}
	_, removedContainers, _, started, renamed := fc.snapshots()
	if !slices.Contains(removedContainers, "newid") {
		t.Fatalf("current container was not removed: %v", removedContainers)
	}
	if renamed["oldid"] != "myapp" {
		t.Fatalf("retained container was not renamed back: %v", renamed)
	}
	if !slices.Contains(started, "oldid") {
		t.Fatalf("retained container was not started: %v", started)
	}
	points, err := ListRollbackPoints()
	if err != nil {
		t.Fatalf("ListRollbackPoints: %v", err)
	}
	if len(points) != 0 {
		t.Fatalf("rollback record was not removed: %+v", points)
	}
}

func TestRollbackRestoresCurrentWhenStartFails(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	if err := updateRollbackJournal(func(j *retention.Journal) error {
		return j.Append(nil, retention.Record{
			ContainerID: "oldid", ContainerName: "myapp", OldImageID: "sha256:old",
			Timestamp: time.Now(), Generation: 1,
		})
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	fc := &retentionFake{startErr: map[string]error{"oldid": fmt.Errorf("cannot start")}}
	fc.setAll(
		docker.Container{ID: "oldid", ImageID: "sha256:old", Names: []string{"/myapp-old-123"}},
		docker.Container{ID: "newid", ImageID: "sha256:new", Names: []string{"/myapp"}},
	)

	if _, err := Rollback(context.Background(), []Host{{Name: "test", Client: fc}}, "myapp"); err == nil {
		t.Fatal("expected the start failure to surface")
	}
	_, _, _, _, renamed := fc.snapshots()
	if renamed["newid"] != "myapp" {
		t.Fatalf("current container was not restored after a failed rollback: %v", renamed)
	}
	points, err := ListRollbackPoints()
	if err != nil {
		t.Fatalf("ListRollbackPoints: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("rollback record must survive a failed rollback, got %+v", points)
	}
}

func TestRollbackRejectsUnknownTarget(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	if _, err := Rollback(context.Background(), nil, "missing"); err == nil {
		t.Fatal("expected an error for an unknown rollback target")
	}
}

func TestImageCleanupNoneRemovesNothing(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ImageCleanup = "none"
	fc := &retentionFake{
		images: []docker.ImageInfo{{ID: testOldImage, RepoTags: []string{"nginx:latest"}, CreatedAt: time.Now().Add(-time.Hour)}},
	}
	d := newRetentionDaemon(t, cfg, fc)
	fc.setRunning(webContainer("c1", testOldImage))
	d.RunOnce()

	if _, _, removedImages, _, _ := fc.snapshots(); len(removedImages) != 0 {
		t.Fatalf("image_cleanup=none removed images: %v", removedImages)
	}
}

func TestImageCleanupOldRemovesReplacedImage(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ImageCleanup = "old"
	fc := &retentionFake{
		images: []docker.ImageInfo{
			{ID: testOldImage, RepoTags: []string{"nginx:latest"}, CreatedAt: time.Now().Add(-time.Hour)},
			{ID: "sha256:unrelated", RepoTags: []string{"other:latest"}, CreatedAt: time.Now()},
		},
	}
	d := newRetentionDaemon(t, cfg, fc)
	fc.setRunning(webContainer("c1", testOldImage))
	fc.setAll(docker.Container{ID: "new", ImageID: testNewImage, Names: []string{"/c1"}})
	d.RunOnce()

	_, _, removedImages, _, _ := fc.snapshots()
	if !slices.Equal(removedImages, []string{testOldImage}) {
		t.Fatalf("removed images = %v, want [%s]", removedImages, testOldImage)
	}
}

func TestImageCleanupNeverRemovesInUse(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ImageCleanup = "old"
	fc := &retentionFake{
		images: []docker.ImageInfo{{ID: testOldImage, RepoTags: []string{"nginx:latest"}, CreatedAt: time.Now()}},
	}
	d := newRetentionDaemon(t, cfg, fc)
	fc.setRunning(webContainer("c1", testOldImage))
	// A retained or stopped container still references the old image.
	fc.setAll(docker.Container{ID: "retained", ImageID: testOldImage, Names: []string{"/c1-old-1"}})
	d.RunOnce()

	if _, _, removedImages, _, _ := fc.snapshots(); len(removedImages) != 0 {
		t.Fatalf("in-use image was removed: %v", removedImages)
	}
}

func TestImageCleanupKeepLast(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ImageCleanup = "keep-last:2"
	now := time.Now()
	fc := &retentionFake{
		images: []docker.ImageInfo{
			{ID: testOldImage, RepoTags: []string{"nginx:old"}, CreatedAt: now.Add(-3 * time.Hour)},
			{ID: "sha256:middle", RepoTags: []string{"nginx:middle"}, CreatedAt: now.Add(-2 * time.Hour)},
			{ID: "sha256:newest", RepoTags: []string{"nginx:newest"}, CreatedAt: now.Add(-time.Hour)},
			{ID: "sha256:other-repo", RepoTags: []string{"other:latest"}, CreatedAt: now.Add(-100 * time.Hour)},
		},
	}
	d := newRetentionDaemon(t, cfg, fc)
	fc.setRunning(webContainer("c1", testOldImage))
	fc.setAll()
	d.RunOnce()

	_, _, removedImages, _, _ := fc.snapshots()
	if !slices.Equal(removedImages, []string{testOldImage}) {
		t.Fatalf("removed images = %v, want [%s]", removedImages, testOldImage)
	}
}

func TestImageCleanupKeepLastRespectsInUse(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ImageCleanup = "keep-last:1"
	now := time.Now()
	fc := &retentionFake{
		images: []docker.ImageInfo{
			{ID: testOldImage, RepoTags: []string{"nginx:old"}, CreatedAt: now.Add(-100 * time.Hour)},
			{ID: "sha256:middle", RepoTags: []string{"nginx:middle"}, CreatedAt: now.Add(-2 * time.Hour)},
			{ID: "sha256:newest", RepoTags: []string{"nginx:newest"}, CreatedAt: now.Add(-time.Hour)},
		},
	}
	d := newRetentionDaemon(t, cfg, fc)
	fc.setRunning(webContainer("c1", testOldImage))
	// The old (oldest) image is still referenced by a stopped container.
	fc.setAll(docker.Container{ID: "stopped", ImageID: testOldImage})
	d.RunOnce()

	_, _, removedImages, _, _ := fc.snapshots()
	if !slices.Equal(removedImages, []string{"sha256:middle"}) {
		t.Fatalf("removed images = %v, want [sha256:middle] (oldest is in use)", removedImages)
	}
}

func TestImageCleanupAge(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ImageCleanup = "age:24h"
	now := time.Now()
	fc := &retentionFake{
		images: []docker.ImageInfo{
			{ID: testOldImage, RepoTags: []string{"nginx:old"}, CreatedAt: now.Add(-48 * time.Hour)},
			{ID: "sha256:recent", RepoTags: []string{"nginx:recent"}, CreatedAt: now.Add(-time.Hour)},
		},
	}
	d := newRetentionDaemon(t, cfg, fc)
	fc.setRunning(webContainer("c1", testOldImage))
	fc.setAll()
	d.RunOnce()

	_, _, removedImages, _, _ := fc.snapshots()
	if !slices.Equal(removedImages, []string{testOldImage}) {
		t.Fatalf("removed images = %v, want [%s]", removedImages, testOldImage)
	}
}
