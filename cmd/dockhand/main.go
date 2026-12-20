package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/daemon"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/endpoint"
	"github.com/dockhand/dockhand/internal/history"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
	"github.com/dockhand/dockhand/internal/registryauth"
)

func main() {
	// 1. Define ALL flags at the top
	cfgFile := flag.String("config", "", "Path to config file (reloaded on SIGHUP)")
	poll := flag.Duration("poll-interval", 10*time.Minute, "Poll interval")
	// CLI run-once / dry-run flags
	runOnce := flag.Bool("run-once", false, "run one reconciliation pass and exit")
	dryRun := flag.Bool("dry-run", false, "perform a dry run (detect updates but do not apply)")
	showVersion := flag.Bool("version", false, "print version information and exit")
	healthcheck := flag.Bool("healthcheck", false, "check daemon health and exit (0 healthy, 1 unhealthy)")
	rollbackTarget := flag.String("rollback", "", "restore a retained rollback point (container name or ID) and exit")
	listRollbacks := flag.Bool("list-rollbacks", false, "list retained rollback points and exit")

	// Internal / Worker flags
	selfUpdateTarget := flag.String("self-update-worker", "", "INTERNAL: Target container ID to update (worker mode)")
	selfUpdateImage := flag.String("self-update-image", "", "INTERNAL: New image to apply when running as worker")

	// 2. Parse ONCE
	flag.Parse()

	// Track which flags the user actually passed so defaults don't override
	// env/file configuration.
	visited := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	if *showVersion {
		fmt.Println(versionString())
		return
	}

	configPath := resolveConfigPath(*cfgFile)

	// 3. Check for Worker Mode immediately
	// If this is a worker, we don't need the full daemon setup (metrics,
	// signal handling), but it must see the same configuration as the daemon:
	// sanitize_names and registry auth decide how the replacement is created.
	if *selfUpdateTarget != "" {
		cfg, err := loadConfig(configPath)
		if err != nil {
			log.Fatalf("worker failed loading config: %v", err)
		}
		if err := runWorker(cfg, *selfUpdateTarget, *selfUpdateImage); err != nil {
			log.Fatalf("worker failed: %v", err)
		}
		return
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		log.Fatalf("failed loading config: %v", err)
	}

	// CLI flags have highest precedence, but only when explicitly passed.
	if visited["poll-interval"] {
		cfg.PollInterval = *poll
	}
	if visited["dry-run"] {
		cfg.DryRun = *dryRun
	}

	// Healthcheck mode is deliberately quiet and never starts the daemon.
	if *healthcheck {
		if err := runHealthcheck(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// initialize logging
	cleanup := initLogging()
	defer cleanup()

	// Reject values that would panic or misbehave at runtime.
	if err := cfg.ValidateValues(); err != nil {
		logging.Get().Fatal().Err(err).Msg("invalid configuration")
	}

	// Listing retained rollback points only needs the state directory.
	if *listRollbacks && *rollbackTarget == "" {
		if err := printRollbackPoints(os.Stdout); err != nil {
			logging.Get().Fatal().Err(err).Msg("failed to list rollback points")
		}
		return
	}

	// Report how many registry credentials were resolved, never the secrets.
	logRegistryAuth(cfg.RegistryCredentials())

	// start metrics & influx if configured
	initMetricsAndInflux(cfg)

	// Build the environment map once and use it for endpoint selection and
	// registry credentials.
	env := config.EnvironMap(os.Environ())
	endpoints, err := prepareDockerEndpoints(cfg, env)
	if err != nil {
		logging.Get().Fatal().Err(err).Msg("invalid Docker host configuration")
	}
	logEndpointDetection(endpoints)

	// Verify Docker socket is accessible (common pitfall when running in containers)
	if hasLocalDockerHost(endpoints) {
		ensureDockerSocketAccessible(cfg.HostSocketPath)
	}

	// create docker clients (one per effective host) then start daemon
	ctx := context.Background()
	var hosts []daemon.Host
	for _, e := range endpoints {
		host := endpointURL(e)
		name := host
		if len(cfg.DockerHosts) == 0 {
			name = "local"
		}
		cli := createDockerClientOrFatal(cfg, host)
		hosts = append(hosts, daemon.Host{Name: name, Client: cli})
	}
	// Restoring a rollback point is a one-shot command, not a daemon run.
	if *rollbackTarget != "" {
		if err := runRollback(ctx, hosts, *rollbackTarget); err != nil {
			logging.Get().Fatal().Err(err).Msg("rollback failed")
		}
		return
	}
	startDaemonAndWait(ctx, cfg, hosts, *runOnce, func() (*config.Config, error) {
		return reloadConfig(configPath, visited, *poll, *dryRun)
	})
}

// Version is the release version, injected at build time with
// -ldflags "-X main.Version=...". It stays "dev" for local builds.
var Version = "dev"

// versionString renders the version plus the VCS revision when available.
func versionString() string {
	suffix := ""
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				rev := s.Value
				if len(rev) > 12 {
					rev = rev[:12]
				}
				suffix = fmt.Sprintf(" (commit %s)", rev)
			}
		}
	}
	return fmt.Sprintf("dockhand %s%s", Version, suffix)
}

// defaultConfigPath is used when no --config flag is provided and the file exists.
const defaultConfigPath = "/etc/dockhand/config.yaml"

// resolveConfigPath returns the explicit config path when given, otherwise the
// conventional default location when it exists, otherwise "".
func resolveConfigPath(explicit string) string {
	return resolveConfigPathFrom(explicit, defaultConfigPath, func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	})
}

// resolveConfigPathFrom is the testable core of resolveConfigPath.
func resolveConfigPathFrom(explicit, defaultPath string, exists func(string) bool) string {
	if explicit != "" {
		return explicit
	}
	if defaultPath != "" && exists(defaultPath) {
		return defaultPath
	}
	return ""
}

// loadConfig builds the effective configuration with defaults < file <
// environment. CLI flags are applied by the caller afterwards.
func loadConfig(path string) (*config.Config, error) {
	cfg := config.DefaultConfig()
	if path != "" {
		c, err := config.LoadConfigFromFile(path)
		if err != nil {
			return nil, err
		}
		cfg = c
	}
	if err := config.ApplyEnvOverrides(cfg); err != nil {
		return nil, fmt.Errorf("invalid environment configuration: %w", err)
	}
	return cfg, nil
}

// checkDockerSocketAccess verifies the socket exists and is reachable.
// Returns nil if the socket is absent (allowed), nil if accessible, or an error
// indicating why it isn't accessible (permission, other IO error, etc.).
func checkDockerSocketAccess(path string) error {
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		// socket missing - not fatal here; Docker might not be present
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		// Not a Unix socket (e.g. a TCP endpoint was configured) - nothing to check.
		return nil
	}
	// Opening a Unix socket with O_RDWR fails with ENXIO even when the socket is
	// healthy, so probe it with a short dial instead.
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return err
	}
	return conn.Close()
}

// hasLocalDockerHost reports whether any effective endpoint is a local Unix
// socket, so the local socket check is skipped for remote-only setups.
func hasLocalDockerHost(hosts []endpoint.Endpoint) bool {
	for _, e := range hosts {
		if e.Scheme == endpoint.SchemeUnix {
			return true
		}
	}
	return false
}

// initLogging initializes log subsystem from env and returns a cleanup func
func initLogging() func() {
	logLevel := os.Getenv("DOCKHAND_LOG_LEVEL")
	logFile := os.Getenv("DOCKHAND_LOG_FILE")
	cleanup, err := logging.Init(logFile, logLevel)
	if err != nil {
		log.Fatalf("failed to initialize logger: %v", err)
	}
	return cleanup
}

// Timeouts for the metrics HTTP server. They keep slow or idle clients from
// holding connections (and goroutines) open indefinitely; the endpoints only
// serve small responses, so these are generous but finite.
const (
	metricsReadHeaderTimeout = 5 * time.Second
	metricsReadTimeout       = 30 * time.Second
	metricsWriteTimeout      = 30 * time.Second
	metricsIdleTimeout       = 2 * time.Minute
)

// metricsMux registers the metrics, status and health endpoints.
func metricsMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", metrics.PromHandler())
	mux.Handle("/status", metrics.JSONHandler())
	mux.Handle("/healthz", healthzHandler())
	return mux
}

// newMetricsServer builds the metrics HTTP server with explicit timeouts
// (gosec G114) around the provided handler.
func newMetricsServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: metricsReadHeaderTimeout,
		ReadTimeout:       metricsReadTimeout,
		WriteTimeout:      metricsWriteTimeout,
		IdleTimeout:       metricsIdleTimeout,
	}
}

// initMetricsAndInflux starts optional metrics server and Influx pusher
func initMetricsAndInflux(cfg *config.Config) {
	if cfg.MetricsEnabled {
		go func() {
			addr := fmt.Sprintf(":%d", cfg.MetricsPort)
			srv := newMetricsServer(addr, metricsMux())
			cert := os.Getenv("DOCKHAND_METRICS_TLS_CERT")
			key := os.Getenv("DOCKHAND_METRICS_TLS_KEY")
			if cert != "" && key != "" {
				logging.Get().Info().Str("addr", addr).Msg("starting metrics server with TLS")
				if err := srv.ListenAndServeTLS(cert, key); err != nil {
					logging.Get().Fatal().Err(err).Msg("metrics TLS server failed")
				}
				return
			}
			logging.Get().Warn().Str("addr", addr).Msg("starting metrics server without TLS; consider enabling DOCKHAND_METRICS_TLS_CERT/_KEY or using a TLS terminator")
			if err := srv.ListenAndServe(); err != nil { // nosemgrep: go.lang.security.audit.net.use-tls.use-tls
				logging.Get().Fatal().Err(err).Msg("metrics server failed")
			}
		}()
	}
	if cfg.InfluxURL != "" {
		go metrics.StartInfluxPusher(context.Background(), cfg.InfluxURL, cfg.InfluxToken, cfg.InfluxOrg, cfg.InfluxBucket, cfg.InfluxInterval)
	}
}

// ensureDockerSocketAccessible wraps checkDockerSocketAccess and logs/fatals appropriately
func ensureDockerSocketAccessible(socketPath string) {
	if err := checkDockerSocketAccess(socketPath); err != nil {
		if errors.Is(err, os.ErrPermission) {
			logging.Get().Fatal().Msgf("permission denied accessing %s: ensure the container user has appropriate group access (e.g., --group-add docker) or bind mount with matching GID)", socketPath)
		} else {
			logging.Get().Warn().Err(err).Msgf("warning: problem accessing %s; continuing but operations may fail", socketPath)
		}
	}
}

// createDockerClientOrFatal creates a docker client for a given host (empty
// means default/env) or exits on failure.
func createDockerClientOrFatal(cfg *config.Config, host string) docker.Client {
	cli, err := docker.NewClientForHostWithRegistryAuth(host, cfg.RegistryCredentials(), cfg.SanitizeNames)
	if err != nil {
		logging.Get().Fatal().Err(err).Str("host", host).Msg("failed to create docker client")
	}
	return cli
}

// endpointURL renders a normalized endpoint as a URL accepted by the Docker
// client (and by endpoint.Normalize).
func endpointURL(e endpoint.Endpoint) string {
	return e.Scheme + "://" + e.Address
}

// prepareDockerEndpoints returns the normalized effective endpoints and, when
// the user did not set DOCKHAND_HOST_SOCKET_PATH explicitly, derives the host
// socket path used by the self-update bind mount.
func prepareDockerEndpoints(cfg *config.Config, env map[string]string) ([]endpoint.Endpoint, error) {
	hosts, err := cfg.EffectiveDockerHosts(env)
	if err != nil {
		return nil, err
	}
	if _, explicit := env["DOCKHAND_HOST_SOCKET_PATH"]; !explicit {
		cfg.HostSocketPath = cfg.EffectiveHostSocketPath(hosts)
	}
	return hosts, nil
}

// logEndpointDetection reports Podman and rootless sockets once at startup.
func logEndpointDetection(hosts []endpoint.Endpoint) {
	for _, e := range hosts {
		podman := endpoint.IsPodman(e)
		rootless := endpoint.IsRootless(e)
		if !podman && !rootless {
			continue
		}
		logging.Get().
			Info().
			Str("endpoint", endpointURL(e)).
			Bool("podman", podman).
			Bool("rootless", rootless).
			Msg("container daemon endpoint detected")
	}
}

// logRegistryAuth summarizes the resolved registry credentials without ever
// logging a secret.
func logRegistryAuth(auth registryauth.Config) {
	count := len(auth.Credentials)
	if auth.Legacy != (registryauth.Credential{}) {
		count++
	}
	logging.Get().
		Info().
		Int("credentials", count).
		Int("per_registry", len(auth.Credentials)).
		Str("legacy", registryauth.Redact(auth.Legacy.String())).
		Msg("registry credentials resolved")
}

// startDaemonAndWait starts the daemon (or runs once) and waits for shutdown
// signal. SIGHUP reloads the configuration through the provided reload func.
func startDaemonAndWait(ctx context.Context, cfg *config.Config, hosts []daemon.Host, runOnce bool, reload func() (*config.Config, error)) {
	d := daemon.New(cfg, hosts)
	if runOnce {
		logging.Get().Info().Msg("run-once: performing a single reconciliation pass")
		d.RunOnce()
		return
	}
	go d.Start()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	for {
		s := <-sig
		if isReloadSignal(s) {
			reloadDaemonConfig(d, reload)
			continue
		}
		break
	}

	// Graceful shutdown: give up to 5 seconds for active operations to complete
	logging.Get().Info().Msg("shutdown signal received, waiting for active operations to complete")
	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	d.Stop(shutdownCtx)
}

// isReloadSignal reports whether s should trigger a configuration reload.
func isReloadSignal(s os.Signal) bool {
	return s == syscall.SIGHUP
}

// reloadDaemonConfig reloads the configuration and hands it to the daemon.
// Errors are logged and leave the daemon running with its previous config.
func reloadDaemonConfig(d *daemon.Daemon, reload func() (*config.Config, error)) {
	if reload == nil {
		logging.Get().Warn().Msg("SIGHUP received but configuration reload is not available")
		return
	}
	cfg, err := reload()
	if err != nil {
		logging.Get().Error().Err(err).Msg("failed to reload configuration; keeping the previous config")
		return
	}
	if err := d.Reload(cfg); err != nil {
		logging.Get().Error().Err(err).Msg("daemon rejected the reloaded configuration; keeping the previous config")
		return
	}
	logging.Get().Info().Msg("configuration reloaded after SIGHUP")
}

// reloadConfig re-reads the config file and environment, then reapplies the
// CLI flags that were explicitly passed on the command line.
func reloadConfig(path string, visited map[string]bool, poll time.Duration, dryRun bool) (*config.Config, error) {
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	if _, err := prepareDockerEndpoints(cfg, config.EnvironMap(os.Environ())); err != nil {
		return nil, err
	}
	if visited["poll-interval"] {
		cfg.PollInterval = poll
	}
	if visited["dry-run"] {
		cfg.DryRun = dryRun
	}
	return cfg, nil
}

// healthcheckTimeout bounds the metrics status probe.
const healthcheckTimeout = 2 * time.Second

// runHealthcheck returns nil when the daemon looks healthy. With metrics
// enabled it probes the local /status endpoint; otherwise it verifies the
// configuration can start and the state directory is writable.
func runHealthcheck(cfg *config.Config) error {
	if cfg == nil {
		return errors.New("no configuration")
	}
	if cfg.MetricsEnabled {
		return checkMetricsStatus(cfg.MetricsPort, healthcheckTimeout)
	}
	return checkLocalHealth(cfg)
}

// checkMetricsStatus GETs the metrics /status endpoint on the loopback
// interface and treats any non-200 answer as unhealthy.
func checkMetricsStatus(port int, timeout time.Duration) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid metrics port %d", port)
	}
	client := &http.Client{Timeout: timeout}
	url := fmt.Sprintf("http://127.0.0.1:%d/status", port)
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("metrics status: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("metrics status: unexpected HTTP %d", resp.StatusCode)
	}
	return nil
}

// checkLocalHealth verifies the daemon could start: valid values and a
// writable state directory.
func checkLocalHealth(cfg *config.Config) error {
	if err := cfg.ValidateValues(); err != nil {
		return fmt.Errorf("configuration cannot start: %w", err)
	}
	dir := history.StateDir()
	if err := probeWritableDir(dir); err != nil {
		return fmt.Errorf("state directory %s is not writable: %w", dir, err)
	}
	return nil
}

// probeWritableDir verifies dir exists (or can be created) and accepts writes.
func probeWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".dockhand-health-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

// healthzHandler is the liveness endpoint served by the metrics mux.
func healthzHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, "ok")
		}
	})
}
