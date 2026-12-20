package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/daemon"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/endpoint"
)

func TestMainFlags(t *testing.T) {
	// Test that we can parse flags without crashing
	// This is a basic smoke test for flag parsing
	os.Args = []string{"dockhand", "--help"}

	// We expect --help to exit, so we don't actually call main()
	// This test just verifies the file compiles and imports work
}

func TestGracefulShutdown(t *testing.T) {
	// This test verifies that the shutdown signal handling works
	// We can't easily test the full main() function, but we can verify
	// that signal channels work as expected

	sig := make(chan os.Signal, 1)
	done := make(chan bool, 1)

	go func() {
		<-sig
		done <- true
	}()

	// Send a test signal
	sig <- syscall.SIGTERM

	select {
	case <-done:
		// Success - signal was received
	case <-time.After(1 * time.Second):
		t.Error("signal handler did not receive signal")
	}
}

func TestContextTimeout(t *testing.T) {
	// Test that context timeout works as expected for shutdown
	ctx := context.Background()
	shutdownCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()

	select {
	case <-shutdownCtx.Done():
		// Expected - context timed out
	case <-time.After(200 * time.Millisecond):
		t.Error("context did not timeout as expected")
	}
}

func TestResolveConfigPathFrom(t *testing.T) {
	const def = "/etc/dockhand/config.yaml"
	exists := func(p string) bool { return p == def }

	tests := []struct {
		name     string
		explicit string
		exists   func(string) bool
		want     string
	}{
		{"explicit wins", "/custom/config.yaml", exists, "/custom/config.yaml"},
		{"default when present", "", exists, def},
		{"empty when default missing", "", func(string) bool { return false }, ""},
		{"explicit wins even when default exists", "/custom.yaml", exists, "/custom.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveConfigPathFrom(tc.explicit, def, tc.exists); got != tc.want {
				t.Fatalf("resolveConfigPathFrom(%q) = %q, want %q", tc.explicit, got, tc.want)
			}
		})
	}
}

func TestLoadConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("sanitize_names: false\nregistry_user: from-file\npoll_interval: 5m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Environment overrides the file.
	t.Setenv("DOCKHAND_SANITIZE_NAMES", "true")
	t.Setenv("DOCKHAND_REGISTRY_USER", "from-env")

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.SanitizeNames {
		t.Fatal("expected environment to override sanitize_names from the file")
	}
	if cfg.RegistryUser != "from-env" {
		t.Fatalf("expected environment registry user, got %q", cfg.RegistryUser)
	}
	if cfg.PollInterval != 5*time.Minute {
		t.Fatalf("expected file poll interval, got %v", cfg.PollInterval)
	}
}

func TestLoadConfigDefaultsWithoutFile(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected a config")
	}
	if !cfg.SanitizeNames {
		t.Fatal("expected sanitize_names to default to true")
	}
}

func TestEndpointURL(t *testing.T) {
	tests := []struct {
		ep   endpoint.Endpoint
		want string
	}{
		{endpoint.Endpoint{Scheme: endpoint.SchemeUnix, Address: "/var/run/docker.sock"}, "unix:///var/run/docker.sock"},
		{endpoint.Endpoint{Scheme: endpoint.SchemeTCP, Address: "127.0.0.1:2375"}, "tcp://127.0.0.1:2375"},
		{endpoint.Endpoint{Scheme: endpoint.SchemeNpipe, Address: "//./pipe/docker_engine"}, "npipe:////./pipe/docker_engine"},
		{endpoint.Endpoint{Scheme: endpoint.SchemeSSH, Address: "user@host:22"}, "ssh://user@host:22"},
	}
	for _, tt := range tests {
		if got := endpointURL(tt.ep); got != tt.want {
			t.Errorf("endpointURL(%#v) = %q, want %q", tt.ep, got, tt.want)
		}
	}
}

func TestPrepareDockerEndpointsDerivesHostSocketPath(t *testing.T) {
	cfg := config.DefaultConfig()
	hosts, err := prepareDockerEndpoints(cfg, map[string]string{
		"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock",
	})
	if err != nil {
		t.Fatalf("prepareDockerEndpoints: %v", err)
	}
	if len(hosts) != 1 || !endpoint.IsPodman(hosts[0]) {
		t.Fatalf("expected one podman endpoint, got %#v", hosts)
	}
	if want := "/run/user/1000/podman/podman.sock"; cfg.HostSocketPath != want {
		t.Fatalf("HostSocketPath = %q, want %q", cfg.HostSocketPath, want)
	}

	// An explicit DOCKHAND_HOST_SOCKET_PATH is never overridden.
	cfg = config.DefaultConfig()
	cfg.HostSocketPath = "/explicit/docker.sock"
	if _, err := prepareDockerEndpoints(cfg, map[string]string{
		"PODMAN_HOST":               "unix:///run/user/1000/podman/podman.sock",
		"DOCKHAND_HOST_SOCKET_PATH": "/explicit/docker.sock",
	}); err != nil {
		t.Fatalf("prepareDockerEndpoints: %v", err)
	}
	if cfg.HostSocketPath != "/explicit/docker.sock" {
		t.Fatalf("explicit HostSocketPath was overridden: %q", cfg.HostSocketPath)
	}

	// Configured DockerHosts are used instead of the default endpoint.
	cfg = config.DefaultConfig()
	cfg.DockerHosts = []string{"unix:///run/user/1000/podman/podman.sock"}
	if _, err := prepareDockerEndpoints(cfg, map[string]string{"DOCKER_HOST": "tcp://127.0.0.1:2375"}); err != nil {
		t.Fatalf("prepareDockerEndpoints: %v", err)
	}
	if want := "/run/user/1000/podman/podman.sock"; cfg.HostSocketPath != want {
		t.Fatalf("HostSocketPath = %q, want %q", cfg.HostSocketPath, want)
	}
}

func TestBuildSelfUpdateSpecPrefersLabels(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.VerifyTimeout = 42 * time.Second
	cfg.VerifyInterval = 250 * time.Millisecond
	cfg.VerifyCommand = []string{"/bin/true"}
	created := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	labels := map[string]string{
		daemon.WorkerTargetLabel:     "label-target",
		daemon.WorkerTargetNameLabel: "/dockhand-main",
		daemon.WorkerImageLabel:      "dockhand:new",
		daemon.WorkerCreatedLabel:    created.Format(time.RFC3339Nano),
	}

	spec, err := buildSelfUpdateSpec(labels, "flag-target", "flag-image", cfg)
	if err != nil {
		t.Fatalf("buildSelfUpdateSpec: %v", err)
	}
	if spec.TargetID != "label-target" {
		t.Fatalf("target = %q, want the label value", spec.TargetID)
	}
	if spec.TargetName != "dockhand-main" {
		t.Fatalf("target name = %q, want the leading slash removed", spec.TargetName)
	}
	if spec.Image != "dockhand:new" {
		t.Fatalf("image = %q, want the label value", spec.Image)
	}
	if !spec.Created.Equal(created) {
		t.Fatalf("created = %v, want %v", spec.Created, created)
	}
	if spec.Verify.VerifyTimeout != 42*time.Second || spec.Verify.VerifyInterval != 250*time.Millisecond ||
		len(spec.Verify.HealthcheckCmd) != 1 || spec.Verify.HealthcheckCmd[0] != "/bin/true" {
		t.Fatalf("verify options not carried from config: %+v", spec.Verify)
	}
}

func TestBuildSelfUpdateSpecFallsBackToFlags(t *testing.T) {
	spec, err := buildSelfUpdateSpec(nil, "flag-target", "flag-image", config.DefaultConfig())
	if err != nil {
		t.Fatalf("buildSelfUpdateSpec: %v", err)
	}
	if spec.TargetID != "flag-target" || spec.Image != "flag-image" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if !spec.Created.IsZero() {
		t.Fatalf("expected no created time without a label, got %v", spec.Created)
	}
}

func TestBuildSelfUpdateSpecRequiresTargetAndImage(t *testing.T) {
	if _, err := buildSelfUpdateSpec(nil, "", "", config.DefaultConfig()); err == nil || !strings.Contains(err.Error(), "target") {
		t.Fatalf("expected a target error, got %v", err)
	}
	if _, err := buildSelfUpdateSpec(nil, "target", "", config.DefaultConfig()); err == nil || !strings.Contains(err.Error(), "image") {
		t.Fatalf("expected an image error, got %v", err)
	}
}

func TestParseWorkerCreated(t *testing.T) {
	want := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if got := parseWorkerCreated(want.Format(time.RFC3339Nano)); !got.Equal(want) {
		t.Fatalf("RFC3339 parse = %v, want %v", got, want)
	}
	if got := parseWorkerCreated("1700000000"); !got.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("unix parse = %v", got)
	}
	if got := parseWorkerCreated("garbage"); !got.IsZero() {
		t.Fatalf("malformed timestamp should be ignored, got %v", got)
	}
}

// workerFake embeds the interface so only the methods used by the worker need
// an implementation.
type workerFake struct {
	docker.Client
	self     docker.Container
	listErr  error
	spec     docker.SelfUpdateSpec
	result   docker.SelfUpdateResult
	runErr   error
	disarmed string
}

func (f *workerFake) ListAllContainers(ctx context.Context) ([]docker.Container, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return []docker.Container{f.self}, nil
}

func (f *workerFake) RunSelfUpdate(ctx context.Context, spec docker.SelfUpdateSpec) (docker.SelfUpdateResult, error) {
	f.spec = spec
	return f.result, f.runErr
}

func (f *workerFake) UpdateRestartPolicy(ctx context.Context, containerID, policy string) error {
	f.disarmed = containerID + ":" + policy
	return nil
}

// workerTestEnv isolates state and makes the fake worker identifiable in a
// test process whose hostname is not a container ID.
func workerTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	t.Setenv("DOCKHAND_SELF_CONTAINER", "worker-id")
}

func TestRunWorkerCommittedDisarms(t *testing.T) {
	workerTestEnv(t)
	cli := &workerFake{
		self: docker.Container{ID: "worker-id", Labels: map[string]string{
			daemon.WorkerTargetLabel: "target-id",
			daemon.WorkerImageLabel:  "dockhand:new",
		}},
		result: docker.SelfUpdateResult{Action: docker.SelfUpdateCommitted, OldID: "target-id", NewID: "new-id"},
	}
	if err := runWorkerWithClient(context.Background(), config.DefaultConfig(), cli, "", ""); err != nil {
		t.Fatalf("runWorkerWithClient: %v", err)
	}
	if cli.spec.TargetID != "target-id" || cli.spec.Image != "dockhand:new" {
		t.Fatalf("worker did not build the spec from its labels: %+v", cli.spec)
	}
	if cli.disarmed != "worker-id:no" {
		t.Fatalf("worker was not disarmed, got %q", cli.disarmed)
	}
}

func TestRunWorkerTerminalFailuresReturnError(t *testing.T) {
	for _, action := range []docker.SelfUpdateAction{docker.SelfUpdateRolledBack, docker.SelfUpdateLost} {
		t.Run(string(action), func(t *testing.T) {
			workerTestEnv(t)
			cli := &workerFake{
				self:   docker.Container{ID: "worker-id"},
				result: docker.SelfUpdateResult{Action: action},
			}
			err := runWorkerWithClient(context.Background(), config.DefaultConfig(), cli, "target-id", "dockhand:new")
			if err == nil {
				t.Fatalf("expected an error for action %s", action)
			}
			if cli.disarmed != "worker-id:no" {
				t.Fatalf("terminal action %s must disarm the worker, got %q", action, cli.disarmed)
			}
		})
	}
}

func TestRunWorkerPendingStaysArmed(t *testing.T) {
	workerTestEnv(t)
	cli := &workerFake{
		self:   docker.Container{ID: "worker-id"},
		result: docker.SelfUpdateResult{Action: docker.SelfUpdatePending},
	}
	if err := runWorkerWithClient(context.Background(), config.DefaultConfig(), cli, "target-id", "dockhand:new"); err == nil {
		t.Fatal("expected pending to return an error so the worker retries")
	}
	if cli.disarmed != "" {
		t.Fatalf("pending worker must stay armed, got %q", cli.disarmed)
	}
}

func TestIsReloadSignal(t *testing.T) {
	if !isReloadSignal(syscall.SIGHUP) {
		t.Fatal("expected SIGHUP to trigger a reload")
	}
	if isReloadSignal(syscall.SIGTERM) || isReloadSignal(syscall.SIGINT) {
		t.Fatal("only SIGHUP should trigger a reload")
	}
}

func TestReloadConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("notification_level: failure\npoll_interval: 5m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Environment overrides the file.
	t.Setenv("DOCKHAND_NOTIFICATION_LEVEL", "none")

	// Explicit CLI flags win over both file and environment.
	cfg, err := reloadConfig(path, map[string]bool{"poll-interval": true, "dry-run": true}, time.Minute, true)
	if err != nil {
		t.Fatalf("reloadConfig: %v", err)
	}
	if cfg.NotificationLevel != "none" {
		t.Fatalf("expected env notification level none, got %q", cfg.NotificationLevel)
	}
	if cfg.PollInterval != time.Minute {
		t.Fatalf("expected CLI poll interval 1m, got %v", cfg.PollInterval)
	}
	if !cfg.DryRun {
		t.Fatal("expected CLI dry-run to be applied")
	}

	// Without visited flags the file values survive.
	cfg, err = reloadConfig(path, map[string]bool{}, time.Minute, true)
	if err != nil {
		t.Fatalf("reloadConfig: %v", err)
	}
	if cfg.PollInterval != 5*time.Minute {
		t.Fatalf("expected file poll interval 5m, got %v", cfg.PollInterval)
	}
}

func TestReloadDaemonConfig(t *testing.T) {
	d := daemon.New(config.DefaultConfig(), nil)
	next := config.DefaultConfig()
	next.NotificationLevel = "failure"
	reloadDaemonConfig(d, func() (*config.Config, error) { return next, nil })
	if got := d.Config().NotificationLevel; got != "failure" {
		t.Fatalf("expected reloaded notification level failure, got %q", got)
	}

	// A failing reload must leave the previous configuration untouched.
	reloadDaemonConfig(d, func() (*config.Config, error) { return nil, errors.New("boom") })
	if got := d.Config().NotificationLevel; got != "failure" {
		t.Fatalf("failed reload changed the config: %q", got)
	}
	// A nil reload func must not panic.
	reloadDaemonConfig(d, nil)
}

func TestCheckMetricsStatus(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	port := serverPort(t, ok.URL)
	if err := checkMetricsStatus(port, time.Second); err != nil {
		t.Fatalf("healthy server: %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	if err := checkMetricsStatus(serverPort(t, bad.URL), time.Second); err == nil {
		t.Fatal("expected a non-200 status to be unhealthy")
	}

	// A port with no listener must fail quickly rather than hang.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	if err := checkMetricsStatus(closedPort, 200*time.Millisecond); err == nil {
		t.Fatal("expected an unreachable metrics server to be unhealthy")
	}

	if err := checkMetricsStatus(0, time.Second); err == nil {
		t.Fatal("expected an invalid port to fail")
	}
}

func serverPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestCheckLocalHealth(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	cfg := config.DefaultConfig()
	if err := checkLocalHealth(cfg); err != nil {
		t.Fatalf("expected healthy config: %v", err)
	}

	invalid := config.DefaultConfig()
	invalid.PollInterval = 0
	if err := checkLocalHealth(invalid); err == nil {
		t.Fatal("expected invalid config values to be unhealthy")
	}

	dir := t.TempDir()
	blocked := filepath.Join(dir, "file")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKHAND_STATE_DIR", blocked)
	if err := checkLocalHealth(config.DefaultConfig()); err == nil {
		t.Fatal("expected an unwritable state dir to be unhealthy")
	}
}

func TestRunHealthcheckSelectsMode(t *testing.T) {
	// Metrics disabled: local check (valid config + writable state dir).
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
	if err := runHealthcheck(config.DefaultConfig()); err != nil {
		t.Fatalf("local healthcheck: %v", err)
	}

	// Metrics enabled: probe the status endpoint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	metricsCfg := config.DefaultConfig()
	metricsCfg.MetricsEnabled = true
	metricsCfg.MetricsPort = serverPort(t, srv.URL)
	if err := runHealthcheck(metricsCfg); err != nil {
		t.Fatalf("metrics healthcheck: %v", err)
	}

	if err := runHealthcheck(nil); err == nil {
		t.Fatal("expected nil config to be unhealthy")
	}
}

func TestNewMetricsServerSetsTimeouts(t *testing.T) {
	srv := newMetricsServer(":0", http.NewServeMux())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("expected all metrics server timeouts to be set, got read-header=%v read=%v write=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
	if srv.Addr != ":0" {
		t.Fatalf("expected addr :0, got %q", srv.Addr)
	}
}

func TestMetricsMuxRoutes(t *testing.T) {
	mux := metricsMux()
	for _, path := range []string{"/metrics", "/status", "/healthz"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}

func TestHealthzHandler(t *testing.T) {
	h := healthzHandler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); body != "ok" {
		t.Fatalf("GET /healthz body = %q, want ok", body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/healthz", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD /healthz = %d body %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Fatalf("Allow header = %q", allow)
	}
}
