package daemon

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
)

func selfContainer() docker.Container {
	return docker.Container{
		ID:      "selfid",
		Image:   "dockhand:latest",
		ImageID: testOldImage,
		Labels:  map[string]string{},
		Names:   []string{"/dockhand-main"},
	}
}

// enableSelf makes d believe it runs inside its own container (the test
// process does not).
func enableSelf(t *testing.T, d *Daemon, hostname string) {
	t.Helper()
	d.inContainer = func() bool { return true }
	d.hostname = func() (string, error) { return hostname, nil }
}

func localHost(fc *fakeClient) []Host {
	return []Host{{Name: "local", Client: fc}}
}

func TestSelfUpdateSpawnsDurableWorkerWithoutExit(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")
	var exits atomic.Int32
	d.exitFunc = func(int) { exits.Add(1) }

	d.RunOnce()

	if exits.Load() != 0 {
		t.Fatalf("self-update must not exit the daemon, got %d exit calls", exits.Load())
	}
	count, opts := fc.workerOptionsSnapshot()
	if count != 1 {
		t.Fatalf("expected exactly one worker spawn, got %d", count)
	}
	if opts.Name != docker.WorkerName("selfid") {
		t.Fatalf("worker name = %q, want deterministic %q", opts.Name, docker.WorkerName("selfid"))
	}
	if !d.handoffActive() {
		t.Fatal("expected the daemon to enter handoff after spawning the worker")
	}
	spawned, image, cmd, binds, _ := fc.workerSnapshot()
	if !spawned {
		t.Fatal("expected a worker to be spawned")
	}
	if image != selfContainer().Image {
		t.Fatalf("worker image = %q, want the daemon's current image %q", image, selfContainer().Image)
	}
	if len(cmd) < 2 || cmd[0] != "--self-update-worker" || cmd[1] != "selfid" {
		t.Fatalf("unexpected worker command: %v", cmd)
	}
	if len(binds) != 1 || binds[0] != cfg.HostSocketPath+":/var/run/docker.sock" {
		t.Fatalf("unexpected worker binds: %v", binds)
	}
	if fc.recreateCount() != 0 {
		t.Fatalf("self-update must not recreate the daemon directly, got %d", fc.recreateCount())
	}
}

func TestWorkerOptionsAreDurableAndDeterministic(t *testing.T) {
	fc := &fakeClient{
		targetRestartPolicy: "on-failure",
		targetMaxRetries:    3,
	}
	cfg := config.DefaultConfig()
	cfg.HostSocketPath = "/host/docker.sock"
	d := New(cfg, localHost(fc))
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	d.Now = func() time.Time { return fixed }

	opts := d.workerOptions(context.Background(), fc, selfContainer(), "worker-name", "dockhand:new")

	if opts.Name != "worker-name" {
		t.Fatalf("name = %q", opts.Name)
	}
	if opts.RestartPolicy != "unless-stopped" {
		t.Fatalf("restart policy = %q, want unless-stopped", opts.RestartPolicy)
	}
	if opts.AutoRemove {
		t.Fatal("durable worker must not auto-remove")
	}
	if len(opts.Binds) != 1 || opts.Binds[0] != "/host/docker.sock:/var/run/docker.sock" {
		t.Fatalf("binds = %v", opts.Binds)
	}
	wantLabels := map[string]string{
		WorkerLabel:              "true",
		WorkerDisableLabel:       "true",
		WorkerTargetLabel:        "selfid",
		WorkerTargetNameLabel:    "dockhand-main",
		WorkerImageLabel:         "dockhand:new",
		WorkerCreatedLabel:       fixed.Format(time.RFC3339Nano),
		WorkerRestartPolicyLabel: "on-failure:3",
	}
	for k, want := range wantLabels {
		if got := opts.Labels[k]; got != want {
			t.Errorf("label %s = %q, want %q", k, got, want)
		}
	}
}

func TestHandoffSkipsPasses(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")

	d.RunOnce()
	pullsAfterFirst := fc.pulls()
	if !d.handoffActive() {
		t.Fatal("expected handoff after the first pass")
	}

	d.RunOnce()

	if got := fc.pulls(); got != pullsAfterFirst {
		t.Fatalf("handoff pass must not pull images, pulls %d -> %d", pullsAfterFirst, got)
	}
	if count, _ := fc.workerOptionsSnapshot(); count != 1 {
		t.Fatalf("handoff pass must not spawn another worker, got %d spawns", count)
	}
	if !d.handoffActive() {
		t.Fatal("handoff must stay active while the worker exists")
	}
}

func TestSelfUpdateDoesNotSpawnSecondWorker(t *testing.T) {
	worker := docker.Container{
		ID:     "workerid",
		Image:  "dockhand:latest",
		Labels: map[string]string{WorkerLabel: "true", WorkerDisableLabel: "true"},
		Names:  []string{"/" + docker.WorkerName("selfid")},
	}
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{selfContainer(), worker},
	}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")

	d.RunOnce()

	if count, _ := fc.workerOptionsSnapshot(); count != 0 {
		t.Fatalf("expected no second worker while the deterministic one exists, got %d spawns", count)
	}
	if !d.handoffActive() {
		t.Fatal("expected handoff when the deterministic worker already exists")
	}
}

func TestStoppedWorkerIsRemovedAndCreateRetriedOnce(t *testing.T) {
	name := docker.WorkerName("selfid")
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{selfContainer()},
		stoppedWorkers: []docker.Container{{
			ID:     "stopped-worker",
			Labels: map[string]string{WorkerLabel: "true"},
			Names:  []string{"/" + name},
		}},
	}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")

	d.RunOnce()

	removed := fc.removedWorkerList()
	if len(removed) != 1 || removed[0] != "stopped-worker" {
		t.Fatalf("expected the stopped worker to be removed once, got %v", removed)
	}
	if count, _ := fc.workerOptionsSnapshot(); count != 1 {
		t.Fatalf("expected one successful retry, got %d spawns", count)
	}
	if !d.handoffActive() {
		t.Fatal("expected handoff after the retry")
	}
}

// renameOnlyClient implements only the methods retireStoppedWorker needs in
// its fallback path (no optional RemoveContainer capability).
type renameOnlyClient struct {
	docker.Client
	renamed string
}

func (f *renameOnlyClient) RenameContainer(ctx context.Context, containerID, newName string) error {
	f.renamed = containerID + "->" + newName
	return nil
}

func TestRetireStoppedWorkerFallsBackToRename(t *testing.T) {
	d := New(config.DefaultConfig(), nil)
	d.Now = func() time.Time { return time.Unix(1700000000, 42) }
	cli := &renameOnlyClient{}

	err := d.retireStoppedWorker(context.Background(), cli, docker.Container{ID: "worker-id"}, "dockhand-updater-selfid")
	if err != nil {
		t.Fatalf("retireStoppedWorker: %v", err)
	}
	want := "worker-id->dockhand-updater-selfid-stale-1700000000000000042"
	if cli.renamed != want {
		t.Fatalf("renamed = %q, want %q", cli.renamed, want)
	}
}

func TestWorkerDisappearanceClearsHandoff(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")

	d.RunOnce()
	if !d.handoffActive() {
		t.Fatal("expected handoff after the first pass")
	}
	// The worker vanished and no update is pending any more.
	if err := fc.RemoveContainer(context.Background(), "worker-1"); err != nil {
		t.Fatalf("remove worker: %v", err)
	}
	fc.pulledID = testOldImage
	pullsBefore := fc.pulls()

	d.RunOnce()

	if d.handoffActive() {
		t.Fatal("expected the handoff to be cleared after the worker vanished")
	}
	if got := fc.pulls(); got <= pullsBefore {
		t.Fatalf("expected reconciliation to resume after the worker vanished, pulls %d -> %d", pullsBefore, got)
	}
	if fc.recreateCount() != 0 {
		t.Fatalf("no update was pending, got %d recreates", fc.recreateCount())
	}
}

func TestHostProcessNeverSelfUpdates(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	// A host process may share the hostname prefix but is not in a container.
	d.inContainer = func() bool { return false }
	d.hostname = func() (string, error) { return "selfid", nil }
	var exits atomic.Int32
	d.exitFunc = func(int) { exits.Add(1) }

	d.RunOnce()

	if exits.Load() != 0 {
		t.Fatalf("host process must not exit, got %d", exits.Load())
	}
	if count, _ := fc.workerOptionsSnapshot(); count != 0 {
		t.Fatalf("host process must not spawn a self-update worker, got %d", count)
	}
	if fc.recreateCount() != 1 {
		t.Fatalf("host process should update the Dockhand container as a normal target, got %d recreates", fc.recreateCount())
	}
	if d.handoffActive() {
		t.Fatal("host process must not enter handoff")
	}
}

func TestSelfIdentificationIgnoresImageAndNameHeuristics(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "some-other-hostname")

	d.RunOnce()

	if count, _ := fc.workerOptionsSnapshot(); count != 0 {
		t.Fatalf("image/name must not identify self, got %d worker spawns", count)
	}
	if fc.recreateCount() != 1 {
		t.Fatalf("expected the container to be updated as a normal target, got %d", fc.recreateCount())
	}
}

func TestSelfIdentificationRequiresLocalEndpoint(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "tcp://remote:2375", Client: fc}})
	enableSelf(t, d, "selfid")

	d.RunOnce()

	if count, _ := fc.workerOptionsSnapshot(); count != 0 {
		t.Fatalf("remote endpoint must not be treated as self, got %d worker spawns", count)
	}
	if fc.recreateCount() != 1 {
		t.Fatalf("expected a normal remote update, got %d", fc.recreateCount())
	}
}

func TestSelfContainerOverride(t *testing.T) {
	t.Setenv("DOCKHAND_SELF_CONTAINER", "dockhand-main")
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "custom-hostname")

	d.RunOnce()

	if count, _ := fc.workerOptionsSnapshot(); count != 1 {
		t.Fatalf("expected the override to identify self, got %d spawns", count)
	}
}

func TestSelfUpdateOffSkipsOwnContainer(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.SelfUpdate = config.SelfUpdateOff
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")

	d.RunOnce()

	if count, _ := fc.workerOptionsSnapshot(); count != 0 {
		t.Fatalf("self_update=off must not spawn a worker, got %d", count)
	}
	if fc.recreateCount() != 0 {
		t.Fatalf("self_update=off must not recreate the daemon, got %d", fc.recreateCount())
	}
	if d.handoffActive() {
		t.Fatal("self_update=off must not enter handoff")
	}
}

func TestDryRunSelfUpdateDoesNotSpawnWorker(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.DryRun = true
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")
	var exits atomic.Int32
	d.exitFunc = func(int) { exits.Add(1) }

	d.RunOnce()

	if count, _ := fc.workerOptionsSnapshot(); count != 0 {
		t.Fatalf("dry-run must not spawn a self-update worker, got %d", count)
	}
	if exits.Load() != 0 {
		t.Fatalf("dry-run must not exit the daemon, got %d exit calls", exits.Load())
	}
	if d.handoffActive() {
		t.Fatal("dry-run must not enter handoff")
	}
}

func TestResumeExistingWorkerEntersHandoff(t *testing.T) {
	worker := docker.Container{
		ID:     "workerid",
		Labels: map[string]string{WorkerLabel: "true"},
		Names:  []string{"/dockhand-updater-abcdef"},
	}
	fc := &fakeClient{containers: []docker.Container{worker}}
	d := New(config.DefaultConfig(), localHost(fc))
	enableSelf(t, d, "selfid")

	if !d.resumeExistingWorker(context.Background()) {
		t.Fatal("expected an existing worker to be found")
	}
	if !d.handoffActive() {
		t.Fatal("expected handoff after finding an existing worker")
	}
}

func TestStartResumesExistingWorkerBeforeRecovery(t *testing.T) {
	worker := docker.Container{
		ID:     "workerid",
		Labels: map[string]string{WorkerLabel: "true"},
		Names:  []string{"/dockhand-updater-abcdef"},
	}
	fc := &fakeClient{containers: []docker.Container{worker}}
	cfg := config.DefaultConfig()
	cfg.PollInterval = time.Hour
	d := New(cfg, localHost(fc))
	enableSelf(t, d, "selfid")

	go d.Start()
	deadline := time.Now().Add(time.Second)
	for !d.handoffActive() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	d.Stop(stopCtx)
	if !d.handoffActive() {
		t.Fatal("Start did not enter handoff for the existing worker")
	}
}

func TestWorkerEnvOnlyInheritsDockhandVariables(t *testing.T) {
	env := workerEnv([]string{
		"PATH=/usr/bin",
		"DOCKHAND_REGISTRY_USER=alice",
		"HOME=/root",
		"DOCKHAND_SANITIZE_NAMES=false",
		"DOCKER_HOST=unix:///var/run/docker.sock",
	})
	want := []string{"DOCKHAND_REGISTRY_USER=alice", "DOCKHAND_SANITIZE_NAMES=false"}
	if len(env) != len(want) {
		t.Fatalf("expected %v, got %v", want, env)
	}
	for i := range want {
		if env[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, env)
		}
	}
}

func TestFormatAndParseRestartPolicy(t *testing.T) {
	cases := []struct {
		in      string
		name    string
		retries int
	}{
		{"unless-stopped", "unless-stopped", 0},
		{"on-failure:3", "on-failure", 3},
		{"always", "always", 0},
	}
	for _, tc := range cases {
		name, retries, err := parseRestartPolicy(tc.in)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.in, err)
		}
		if name != tc.name || retries != tc.retries {
			t.Fatalf("parse %q = %q, %d; want %q, %d", tc.in, name, retries, tc.name, tc.retries)
		}
		if got := formatRestartPolicy(name, retries); got != tc.in {
			t.Fatalf("format(%q, %d) = %q, want %q", name, retries, got, tc.in)
		}
	}
	if _, _, err := parseRestartPolicy("on-failure:abc"); err == nil {
		t.Fatal("expected an error for a malformed retry count")
	}
	if _, _, err := parseRestartPolicy(""); err == nil {
		t.Fatal("expected an error for an empty policy")
	}
}

func TestNotifyWithoutNotifierDoesNotPanic(t *testing.T) {
	for _, d := range []*Daemon{{}, {cfg: config.DefaultConfig()}} {
		// Must be a no-op instead of a nil-pointer panic.
		d.notify(context.Background(), "success", "title", "message")
	}
}

func TestWorkerLabelsAreNotSourceLabels(t *testing.T) {
	if strings.HasPrefix(WorkerTargetLabel, "dockhand.source") {
		t.Fatalf("worker labels must not collide with source image labels: %s", WorkerTargetLabel)
	}
}
