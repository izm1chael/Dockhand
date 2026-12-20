package daemon

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
)

const (
	watchtowerEnable      = "com.centurylinklabs.watchtower.enable"
	watchtowerMonitorOnly = "com.centurylinklabs.watchtower.monitor-only"
	watchtowerNoPull      = "com.centurylinklabs.watchtower.no-pull"
	watchtowerStopTimeout = "com.centurylinklabs.watchtower.stop-timeout"
)

// stackTestContainer builds a manageable container with the given labels.
func stackTestContainer(id, name string, labels map[string]string) docker.Container {
	if labels == nil {
		labels = map[string]string{}
	}
	return docker.Container{
		ID:      id,
		Image:   "nginx:latest",
		ImageID: testOldImage,
		Labels:  labels,
		Names:   []string{"/" + name},
	}
}

func newStackTestDaemon(cfg *config.Config, fc *fakeClient) *Daemon {
	if cfg == nil {
		cfg = config.DefaultConfig()
	}
	return New(cfg, []Host{{Name: "test", Client: fc}})
}

func TestShouldManageWatchtowerPrecedence(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		optOut bool
		want   bool
	}{
		{"watchtower enabled is managed in opt-out", map[string]string{watchtowerEnable: "true"}, true, true},
		{"watchtower disabled is unmanaged", map[string]string{watchtowerEnable: "false"}, true, false},
		{"dockhand enable wins over watchtower disable", map[string]string{watchtowerEnable: "false", "dockhand.enable": "true"}, true, true},
		{"dockhand disable wins over watchtower enable", map[string]string{watchtowerEnable: "true", "dockhand.enable": "true", "dockhand.disable": "true"}, true, false},
		{"dockhand disable=false does not disable", map[string]string{"dockhand.disable": "false"}, true, true},
		{"opt-in without labels is unmanaged", nil, false, false},
		{"opt-in with dockhand enable", map[string]string{"dockhand.enable": "true"}, false, true},
		{"opt-in with watchtower enable", map[string]string{watchtowerEnable: "true"}, false, true},
		{"opt-in with watchtower disable", map[string]string{watchtowerEnable: "false"}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.OptOut = tt.optOut
			d := New(cfg, nil)
			c := stackTestContainer("c", "c", tt.labels)
			if got := d.shouldManage(c); got != tt.want {
				t.Fatalf("shouldManage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMonitorOnlyNotifiesWithoutRecreate(t *testing.T) {
	var pulls atomic.Int32
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{stackTestContainer("c1", "watched", map[string]string{watchtowerMonitorOnly: "true"})},
	}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		pulls.Add(1)
		return testNewImage, "", nil
	}
	d := newStackTestDaemon(nil, fc)
	d.RunOnce()

	if got := pulls.Load(); got != 1 {
		t.Fatalf("monitor-only should still check for updates (pull once), got %d pulls", got)
	}
	if got := fc.recreateCount(); got != 0 {
		t.Fatalf("monitor-only must never recreate, got %d recreates", got)
	}
}

func TestNoPullSkipsRegistry(t *testing.T) {
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{stackTestContainer("c1", "local", map[string]string{watchtowerNoPull: "true"})},
	}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		t.Errorf("no-pull container must not pull image %q", image)
		return testNewImage, "", nil
	}
	d := newStackTestDaemon(nil, fc)
	d.RunOnce()

	// Without a pull there is no fresh image ID, so the tag alone must not
	// trigger a recreate.
	if got := fc.recreateCount(); got != 0 {
		t.Fatalf("no-pull container must not be recreated on a tag alone, got %d recreates", got)
	}
}

func TestManageComposeConfig(t *testing.T) {
	composeLabels := map[string]string{
		"com.docker.compose.project":          "proj",
		"com.docker.compose.service":          "web",
		"com.docker.compose.container-number": "1",
		"com.docker.compose.config-hash":      "abc",
		"com.docker.compose.oneoff":           "False",
	}

	for _, tc := range []struct {
		name          string
		manageCompose bool
		wantRecreates int
	}{
		{"compose managed by default", true, 1},
		{"compose disabled by config", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeClient{
				pulledID:   testNewImage,
				containers: []docker.Container{stackTestContainer("c1", "web", composeLabels)},
			}
			cfg := config.DefaultConfig()
			cfg.ManageCompose = tc.manageCompose
			d := newStackTestDaemon(cfg, fc)
			d.RunOnce()
			if got := fc.recreateCount(); got != tc.wantRecreates {
				t.Fatalf("recreates = %d, want %d", got, tc.wantRecreates)
			}
		})
	}
}

func TestDependencyOrderingRunsDependencyFirst(t *testing.T) {
	var dbFinished atomic.Bool
	fc := &fakeClient{
		pulledID: testNewImage,
		containers: []docker.Container{
			// app is listed first and sorts first, but depends on db.
			stackTestContainer("app", "app", map[string]string{"dockhand.depends_on": "db"}),
			stackTestContainer("db", "db", nil),
		},
	}
	fc.RecreateFunc = func(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
		if c.ID == "db" {
			time.Sleep(20 * time.Millisecond)
			dbFinished.Store(true)
			return nil
		}
		if !dbFinished.Load() {
			t.Errorf("dependent %s started before dependency db finished", c.ID)
		}
		return nil
	}
	cfg := config.DefaultConfig()
	cfg.MaxConcurrentUpdates = 2
	d := newStackTestDaemon(cfg, fc)
	d.RunOnce()

	if got := fc.recreateCount(); got != 2 {
		t.Fatalf("expected both containers to be attempted, got %d", got)
	}
}

func TestDependencyFailureSkipsDependent(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
	)
	fc := &fakeClient{
		pulledID: testNewImage,
		containers: []docker.Container{
			stackTestContainer("app", "app", map[string]string{"dockhand.depends_on": "db"}),
			stackTestContainer("db", "db", nil),
		},
	}
	fc.RecreateFunc = func(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
		mu.Lock()
		attempts = append(attempts, c.ID)
		mu.Unlock()
		if c.ID == "db" {
			return fmt.Errorf("db update failed")
		}
		return nil
	}
	cfg := config.DefaultConfig()
	cfg.MaxConcurrentUpdates = 2
	d := newStackTestDaemon(cfg, fc)
	d.RunOnce()

	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 1 || attempts[0] != "db" {
		t.Fatalf("expected only db to be attempted after its failure, got %v", attempts)
	}
}

func TestIndependentContainersRunConcurrently(t *testing.T) {
	var (
		mu     sync.Mutex
		inside int
		both   = make(chan struct{})
	)
	fc := &fakeClient{
		pulledID: testNewImage,
		containers: []docker.Container{
			stackTestContainer("a", "a", nil),
			stackTestContainer("b", "b", nil),
		},
	}
	fc.RecreateFunc = func(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
		mu.Lock()
		inside++
		if inside == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
			return nil
		case <-time.After(2 * time.Second):
			return fmt.Errorf("container %s did not run concurrently with its independent peer", c.ID)
		}
	}
	cfg := config.DefaultConfig()
	cfg.MaxConcurrentUpdates = 2
	d := newStackTestDaemon(cfg, fc)
	d.RunOnce()

	if got := fc.recreateCount(); got != 2 {
		t.Fatalf("expected both independent containers to be attempted, got %d", got)
	}
}

func TestDependencyCycleFallsBackToListingOrder(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
	)
	fc := &fakeClient{
		pulledID: testNewImage,
		containers: []docker.Container{
			stackTestContainer("a", "a", map[string]string{"dockhand.depends_on": "b"}),
			stackTestContainer("b", "b", map[string]string{"dockhand.depends_on": "a"}),
		},
	}
	fc.RecreateFunc = func(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
		mu.Lock()
		attempts = append(attempts, c.ID)
		mu.Unlock()
		return nil
	}
	// A single slot would deadlock if the cycle were gated.
	cfg := config.DefaultConfig()
	cfg.MaxConcurrentUpdates = 1
	d := newStackTestDaemon(cfg, fc)
	d.RunOnce()

	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 2 {
		t.Fatalf("expected the cycle to fall back and attempt both containers, got %v", attempts)
	}
}

func TestUnknownDependencyDoesNotBlock(t *testing.T) {
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{stackTestContainer("a", "a", map[string]string{"dockhand.depends_on": "ghost"})},
	}
	cfg := config.DefaultConfig()
	cfg.MaxConcurrentUpdates = 1
	d := newStackTestDaemon(cfg, fc)
	d.RunOnce()

	if got := fc.recreateCount(); got != 1 {
		t.Fatalf("expected the container with an unknown dependency to run, got %d", got)
	}
}

func TestComposeServiceDependencyOrdering(t *testing.T) {
	var (
		mu    sync.Mutex
		order []string
	)
	compose := func(service string, extra map[string]string) map[string]string {
		labels := map[string]string{
			"com.docker.compose.project": "proj",
			"com.docker.compose.service": service,
		}
		for k, v := range extra {
			labels[k] = v
		}
		return labels
	}
	fc := &fakeClient{
		pulledID: testNewImage,
		containers: []docker.Container{
			stackTestContainer("app", "app", compose("app", map[string]string{"com.docker.compose.depends_on": "db:service_started:false"})),
			stackTestContainer("db", "db", compose("db", nil)),
		},
	}
	dbFinished := atomic.Bool{}
	fc.RecreateFunc = func(ctx context.Context, c docker.Container, newImage string, opts docker.RecreateOptions) error {
		mu.Lock()
		order = append(order, c.ID)
		mu.Unlock()
		if c.ID == "db" {
			time.Sleep(20 * time.Millisecond)
			dbFinished.Store(true)
		} else if !dbFinished.Load() {
			t.Errorf("compose dependent %s started before service db finished", c.ID)
		}
		return nil
	}
	cfg := config.DefaultConfig()
	cfg.MaxConcurrentUpdates = 2
	d := newStackTestDaemon(cfg, fc)
	d.RunOnce()

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "db" {
		t.Fatalf("expected compose dependency db to run first, got %v", order)
	}
}

func TestStopTimeoutLabelWiredIntoRecreateOptions(t *testing.T) {
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{stackTestContainer("c1", "slowstop", map[string]string{watchtowerStopTimeout: "42s"})},
	}
	d := newStackTestDaemon(nil, fc)
	d.RunOnce()

	if got := fc.lastOptions().StopTimeout; got != 42*time.Second {
		t.Fatalf("RecreateOptions.StopTimeout = %v, want 42s", got)
	}
}
