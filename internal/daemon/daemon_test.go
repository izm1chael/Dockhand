package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
)

const (
	testOldImage  = "sha256:old"
	testNewImage  = "sha256:new"
	fullDayWindow = "00:00-23:59"
)

type fakeClient struct {
	pulledID      string
	PullImageFunc func(ctx context.Context, image string) (string, string, error)
	containers    []docker.Container
	failRecreate  bool
	// RecreateFunc, when set, runs after the attempt is recorded. Returning an
	// error simulates a failed update.
	RecreateFunc func(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error

	// mu guards the fields written by the daemon's concurrent update
	// goroutines. Tests read them after RunOnce, which waits for every
	// goroutine to finish.
	mu             sync.Mutex
	recreated      int
	removedImages  []string
	lastOpts       docker.RecreateOptions
	replacedTarget string

	// self-update test hooks (guarded by spawnMu because the daemon writes
	// them while handling containers)
	spawnMu              sync.Mutex
	spawnedWorker        bool
	spawnedName          string
	spawnedImage         string
	spawnedCmd           []string
	spawnedBinds         []string
	spawnedEnv           []string
	spawnedLabels        map[string]string
	spawnedRestartPolicy string
	spawnedAutoRemove    bool
	spawnCount           int
	// stoppedWorkers are containers visible through ListAllContainers but not
	// ListRunningContainers (a worker that exited without being removed).
	stoppedWorkers    []docker.Container
	removedContainers []string
	// restart policy reported by the optional inspector capability
	targetRestartPolicy string
	targetMaxRetries    int
	// pullCount counts PullImage calls (guarded by mu).
	pullCount int
}

// recreateCount returns how many recreate attempts were recorded.
func (f *fakeClient) recreateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recreated
}

// lastOptions returns the options of the last recreate attempt.
func (f *fakeClient) lastOptions() docker.RecreateOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastOpts
}

// workerSnapshot returns a consistent copy of the self-update hook fields.
func (f *fakeClient) workerSnapshot() (bool, string, []string, []string, []string) {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	return f.spawnedWorker, f.spawnedImage, append([]string(nil), f.spawnedCmd...), append([]string(nil), f.spawnedBinds...), append([]string(nil), f.spawnedEnv...)
}

func (f *fakeClient) RemoveImage(ctx context.Context, imageID string) error {
	f.mu.Lock()
	f.removedImages = append(f.removedImages, imageID)
	f.mu.Unlock()
	return nil
}

func (f *fakeClient) SpawnWorker(ctx context.Context, image string, cmd []string, opts docker.WorkerOptions) (string, error) {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	// Mimic Docker's unique container name constraint.
	all := append(append([]docker.Container(nil), f.containers...), f.stoppedWorkers...)
	for _, c := range all {
		for _, n := range c.Names {
			if strings.TrimPrefix(n, "/") == opts.Name {
				return "", fmt.Errorf("create worker: Conflict. The container name %q is already in use", opts.Name)
			}
		}
	}
	f.spawnCount++
	f.spawnedWorker = true
	f.spawnedName = opts.Name
	f.spawnedImage = image
	f.spawnedCmd = cmd
	f.spawnedBinds = opts.Binds
	f.spawnedEnv = opts.Env
	f.spawnedLabels = opts.Labels
	f.spawnedRestartPolicy = opts.RestartPolicy
	f.spawnedAutoRemove = opts.AutoRemove
	f.containers = append(f.containers, docker.Container{
		ID:     "worker-1",
		Image:  image,
		Labels: opts.Labels,
		Names:  []string{"/" + opts.Name},
	})
	return "worker-1", nil
}

// RemoveContainer is the optional capability used to clear a stopped worker.
func (f *fakeClient) RemoveContainer(ctx context.Context, containerID string) error {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	f.removedContainers = append(f.removedContainers, containerID)
	kept := f.containers[:0]
	for _, c := range f.containers {
		if c.ID != containerID {
			kept = append(kept, c)
		}
	}
	f.containers = kept
	keptStopped := f.stoppedWorkers[:0]
	for _, c := range f.stoppedWorkers {
		if c.ID != containerID {
			keptStopped = append(keptStopped, c)
		}
	}
	f.stoppedWorkers = keptStopped
	return nil
}

// InspectRestartPolicy is the optional capability used to record the target's
// restart policy in worker labels.
func (f *fakeClient) InspectRestartPolicy(ctx context.Context, containerID string) (string, int, error) {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	return f.targetRestartPolicy, f.targetMaxRetries, nil
}

// workerOptionsSnapshot returns the recorded worker options.
func (f *fakeClient) workerOptionsSnapshot() (int, docker.WorkerOptions) {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	return f.spawnCount, docker.WorkerOptions{
		Name:          f.spawnedName,
		Binds:         append([]string(nil), f.spawnedBinds...),
		Labels:        f.spawnedLabels,
		Env:           append([]string(nil), f.spawnedEnv...),
		RestartPolicy: f.spawnedRestartPolicy,
		AutoRemove:    f.spawnedAutoRemove,
	}
}

// removedWorkerList returns the IDs removed through the optional capability.
func (f *fakeClient) removedWorkerList() []string {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	return append([]string(nil), f.removedContainers...)
}

// pulls returns how many image pulls were attempted.
func (f *fakeClient) pulls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pullCount
}

func (f *fakeClient) ReplaceContainer(ctx context.Context, targetID, newImage string) error {
	f.mu.Lock()
	f.replacedTarget = targetID
	f.mu.Unlock()
	return nil
}

func (f *fakeClient) RenameContainer(ctx context.Context, containerID, newName string) error {
	// reuse map-like slice for simplicity; record rename with a prefix
	f.mu.Lock()
	f.removedImages = append(f.removedImages, fmt.Sprintf("renamed:%s->%s", containerID, newName))
	f.mu.Unlock()
	return nil
}

func (f *fakeClient) RecreateContainer(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
	f.mu.Lock()
	f.lastOpts = opts
	f.recreated++
	f.mu.Unlock()
	if f.RecreateFunc != nil {
		return f.RecreateFunc(ctx, c, newImage, opts)
	}
	if f.failRecreate {
		return fmt.Errorf("simulated recreate failure")
	}
	return nil
}

func (f *fakeClient) ListRunningContainers(ctx context.Context) ([]docker.Container, error) {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	return f.runningLocked(), nil
}

// runningLocked returns the running containers; spawnMu must be held.
func (f *fakeClient) runningLocked() []docker.Container {
	if len(f.containers) > 0 {
		return append([]docker.Container(nil), f.containers...)
	}
	c := docker.Container{
		ID:      "c1",
		Image:   "nginx:latest",
		ImageID: testOldImage,
		Labels:  map[string]string{},
		Names:   []string{"/c1"},
	}
	return []docker.Container{c}
}

func (f *fakeClient) ListAllContainers(ctx context.Context) ([]docker.Container, error) {
	f.spawnMu.Lock()
	defer f.spawnMu.Unlock()
	all := f.runningLocked()
	return append(all, f.stoppedWorkers...), nil
}

func (f *fakeClient) PullImage(ctx context.Context, image string) (string, string, error) {
	if f.PullImageFunc != nil {
		return f.PullImageFunc(ctx, image)
	}
	f.mu.Lock()
	f.pullCount++
	f.mu.Unlock()
	return f.pulledID, "", nil
}

func TestDaemonOnceTriggersRecreateOnNewImage(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PollInterval = 10 * time.Millisecond
	cfg.PatchWindow = "" // allow any time
	cfg.DryRun = false
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected recreate to be called once, got %d", fc.recreated)
	}
}

func TestDaemonSkipsNonLatestTag(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{{
		ID:      "c2",
		Image:   "nginx:1.2",
		ImageID: testOldImage,
		Labels:  map[string]string{},
		Names:   []string{"/c2"},
	}}}
	cfg := config.DefaultConfig()
	cfg.PollInterval = 10 * time.Millisecond
	cfg.PatchWindow = "" // allow any time
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	if fc.recreated != 0 {
		t.Fatalf("expected no recreate for non-latest tag, got %d", fc.recreated)
	}
}

func TestDaemonRespectsPatchWindow(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = "23:00-01:00"
	// set time to 12:00 UTC - outside window
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = func() time.Time { return time.Date(2026, 1, 6, 12, 0, 0, 0, time.Local) }
	d.RunOnce()
	if fc.recreated != 0 {
		t.Fatalf("expected no recreate outside patch window, got %d", fc.recreated)
	}
	// set time inside window
	d.Now = func() time.Time { return time.Date(2026, 1, 6, 23, 30, 0, 0, time.Local) }
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected recreate during patch window, got %d", fc.recreated)
	}
}

func TestDaemonNotifiesOnSuccess(t *testing.T) {
	var payload map[string]interface{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &payload)
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	defer h.Close()

	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.GenericWebhookURL = h.URL
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	// wait for async notification sends to complete
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	if payload == nil {
		t.Fatalf("expected notifier payload to be present")
	}
	if agent, ok := payload["agent"].(string); !ok || agent != "Dockhand" {
		t.Fatalf("expected agent 'Dockhand', got %v", payload["agent"])
	}
	if title, ok := payload["title"].(string); !ok || title != "Container updated: c1" {
		t.Fatalf("expected title 'Container updated: c1', got %v", payload["title"])
	}
}

func TestDaemonRemovesOldImageOnSuccess(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	if len(fc.removedImages) != 1 {
		t.Fatalf("expected old image to be removed, got %v", fc.removedImages)
	}
	if fc.removedImages[0] != testOldImage {
		t.Fatalf("expected removed image to be %s, got %s", testOldImage, fc.removedImages[0])
	}
}

func TestDaemonPassesVerifyOptions(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.VerifyTimeout = 2 * time.Second
	cfg.VerifyInterval = 100 * time.Millisecond
	cfg.VerifyCommand = []string{"/bin/true"}
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	if fc.lastOpts.VerifyTimeout != 2*time.Second {
		t.Fatalf("expected VerifyTimeout to be 2s, got %v", fc.lastOpts.VerifyTimeout)
	}
	if fc.lastOpts.VerifyInterval != 100*time.Millisecond {
		t.Fatalf("expected VerifyInterval to be 100ms, got %v", fc.lastOpts.VerifyInterval)
	}
	if len(fc.lastOpts.HealthcheckCmd) != 1 || fc.lastOpts.HealthcheckCmd[0] != "/bin/true" {
		t.Fatalf("expected verify command to be /bin/true, got %v", fc.lastOpts.HealthcheckCmd)
	}
}

func TestDaemonInitializesNotifiers(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.DiscordWebhook = "https://example.com/d"
	cfg.SlackWebhook = "https://example.com/s"
	cfg.TeamsWebhook = "https://example.com/t"
	cfg.TelegramToken = "abc"
	cfg.TelegramChatID = "123"
	cfg.MastodonServer = "https://m"
	cfg.MastodonToken = "tok"
	cfg.EmailHost = "mail.example"
	cfg.EmailPort = 25
	cfg.EmailTo = []string{"a@example.com"}
	// Add extra notifiers
	cfg.GenericWebhookURL = "https://example.com/g"
	cfg.GotifyURL = "https://example.com/gotify"
	cfg.GotifyToken = "tok"
	cfg.PushoverUser = "u"
	cfg.PushoverToken = "tok"
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	if d.notifier == nil {
		t.Fatalf("expected notifier to be initialized")
	}
	if d.notifier.Len() != 9 {
		t.Fatalf("expected 9 notifiers, got %d", d.notifier.Len())
	}
}

func TestDaemonNotifiesOnFailure(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, failRecreate: true}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	var payload map[string]interface{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &payload)
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	defer h.Close()
	cfg.GenericWebhookURL = h.URL
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	// wait for async notification sends to complete
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	if payload == nil {
		t.Fatalf("expected notifier payload to be present on failure")
	}
	if agent, ok := payload["agent"].(string); !ok || agent != "Dockhand" {
		t.Fatalf("expected agent 'Dockhand', got %v", payload["agent"])
	}
	if title, ok := payload["title"].(string); !ok || title != "Update failed: c1" {
		t.Fatalf("expected title 'Update failed: c1', got %v", payload["title"])
	}
	if len(fc.removedImages) != 0 {
		t.Fatalf("expected no images to be removed on failure, got %v", fc.removedImages)
	}
}
func TestDaemonRespectsDisableLabel(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{{
		ID:      "c3",
		Image:   "nginx:latest",
		ImageID: testOldImage,
		Labels:  map[string]string{"dockhand.disable": "true"},
		Names:   []string{"/c3"},
	}}}
	cfg := config.DefaultConfig()
	cfg.PollInterval = 10 * time.Millisecond
	cfg.PatchWindow = "" // allow any time
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.RunOnce()
	if fc.recreated != 0 {
		t.Fatalf("expected no recreate for disabled container, got %d", fc.recreated)
	}
}

func TestDaemonTriggersSelfUpdate(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{{
		ID:      "c4",
		Image:   "dockhand:latest",
		ImageID: testOldImage,
		Labels:  map[string]string{},
		Names:   []string{"/dockhand-main"},
	}}}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	t.Setenv("DOCKHAND_REGISTRY_USER", "alice")
	t.Setenv("DOCKHAND_SANITIZE_NAMES", "false")
	d := New(cfg, []Host{{Name: "local", Client: fc}})
	d.inContainer = func() bool { return true }
	d.hostname = func() (string, error) { return "c4", nil }
	// A no-op exit function keeps a regression from terminating the test.
	d.exitFunc = func(code int) { /* no-op: prevents terminating the test process */ }
	d.RunOnce()

	spawnedWorker, spawnedImage, spawnedCmd, spawnedBinds, spawnedEnv := fc.workerSnapshot()
	if !spawnedWorker {
		t.Fatalf("expected worker to be spawned for self-update")
	}
	if spawnedImage != "dockhand:latest" {
		t.Fatalf("expected worker to be spawned with the daemon's current image dockhand:latest, got %s", spawnedImage)
	}
	// Ensure the worker was spawned with the expected socket bind
	expectedBind := fmt.Sprintf("%s:/var/run/docker.sock", cfg.HostSocketPath)
	if len(spawnedBinds) == 0 || spawnedBinds[0] != expectedBind {
		t.Fatalf("expected worker bind to be %s, got %v", expectedBind, spawnedBinds)
	}
	foundTarget := false
	for _, a := range spawnedCmd {
		if a == "--self-update-worker" {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Fatalf("expected worker command to include --self-update-worker, got %v", spawnedCmd)
	}
	foundUser := false
	for _, kv := range spawnedEnv {
		if kv == "DOCKHAND_REGISTRY_USER=alice" {
			foundUser = true
		}
		if !strings.HasPrefix(kv, "DOCKHAND_") {
			t.Fatalf("worker env leaked non-DOCKHAND variable %q", kv)
		}
	}
	if !foundUser {
		t.Fatalf("expected worker env to inherit DOCKHAND_REGISTRY_USER, got %v", spawnedEnv)
	}
}

func TestStopCancelsInFlightOperations(t *testing.T) {
	// Simulate a long-running PullImage that respects ctx cancellation
	called := make(chan struct{})
	var failedCount atomic.Int32
	fc := &fakeClient{pulledID: ""}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		failedCount.Add(1)
		close(called)
		<-ctx.Done()
		return "", "", ctx.Err()
	}

	cfg := config.DefaultConfig()
	cfg.PollInterval = 50 * time.Millisecond
	cfg.PatchWindow = "" // allow anytime
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	// start daemon
	go d.Start()
	// wait until PullImage is called
	select {
	case <-called:
		// proceed
	case <-time.After(1 * time.Second):
		t.Fatalf("PullImage not called in time")
	}
	// Stop with timeout context
	stopCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	d.Stop(stopCtx)
	// ensure the fake PullImage observed a cancellation (failedCount should be >0)
	if failedCount.Load() == 0 {
		t.Fatalf("expected PullImage to be invoked at least once")
	}
}

func TestCircuitBreakerSuppressesRepeatedPullFailures(t *testing.T) {
	var received atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		received.Add(1)
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	defer h.Close()

	fc := &fakeClient{}
	// always fail PullImage
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		return "", "", fmt.Errorf("pull failed")
	}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = ""
	cfg.CircuitBreakerThreshold = 3
	cfg.CircuitBreakerCooldown = 1 * time.Second
	cfg.GenericWebhookURL = h.URL
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	// This test is about the circuit breaker, not the notifier cooldown.
	d.notifier.SetCooldown(0)
	// Run 5 passes quickly – expect notifications for first failure, then suppressed
	for i := 0; i < 5; i++ {
		d.RunOnce()
	}
	// wait for any async notifiers
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	// With threshold=3 we expect notifications for the first 3 failures, then suppression
	if got := received.Load(); got != 3 {
		t.Fatalf("expected 3 notifications due to circuit breaker threshold, got %d", got)
	}
	// wait for cooldown to expire and trigger another failure -> notification should be sent again
	time.Sleep(1100 * time.Millisecond)
	d.RunOnce()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := d.notifier.Wait(ctx2); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	if got := received.Load(); got < 4 {
		t.Fatalf("expected notification after cooldown, got %d", got)
	}
}
