package daemon

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/logging"
)

// Labels carried by the durable self-update worker. They are the transaction
// inputs the worker reads back from its own container, so they must describe
// everything the worker cannot recover from the target container alone.
const (
	// WorkerLabel marks a container as a Dockhand update worker.
	WorkerLabel = "dockhand.worker"
	// WorkerDisableLabel keeps the worker itself out of the managed set.
	WorkerDisableLabel = "dockhand.disable"
	// WorkerTargetLabel is the ID of the container being replaced.
	WorkerTargetLabel = "dockhand.worker.target"
	// WorkerTargetNameLabel is the primary name of the target (no leading /).
	WorkerTargetNameLabel = "dockhand.worker.target_name"
	// WorkerImageLabel is the image the target is being updated to.
	WorkerImageLabel = "dockhand.worker.image"
	// WorkerRestartPolicyLabel records the target's restart policy as
	// "<name>" or "<name>:<max retries>".
	WorkerRestartPolicyLabel = "dockhand.worker.restart_policy"
	// WorkerCreatedLabel records when the handoff started (RFC3339Nano).
	WorkerCreatedLabel = "dockhand.worker.created"
)

// containerEnvironmentFiles are the markers Docker and Podman leave inside a
// container. Their presence is what allows self-identification at all: a host
// process must never treat a container as "itself".
var containerEnvironmentFiles = []string{"/.dockerenv", "/run/.containerenv"}

// containerRemover is an optional capability a docker.Client may implement to
// remove a stopped worker that still owns the deterministic worker name.
type containerRemover interface {
	RemoveContainer(ctx context.Context, containerID string) error
}

// restartPolicyInspector is an optional capability a docker.Client may
// implement to expose a container's restart policy (HostConfig lives behind
// the Docker SDK and is not part of the Client interface).
type restartPolicyInspector interface {
	InspectRestartPolicy(ctx context.Context, containerID string) (name string, maximumRetryCount int, err error)
}

// handoffState describes the worker the daemon handed its self-update to.
type handoffState struct {
	client     docker.Client
	workerID   string
	workerName string
}

// detectContainerEnvironment reports whether the process runs inside a
// Docker/Podman container.
func detectContainerEnvironment() bool {
	for _, path := range containerEnvironmentFiles {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

// runningInContainer reports whether the daemon runs inside a container. It
// falls back to the real environment when no override was injected.
func (d *Daemon) runningInContainer() bool {
	if d.inContainer != nil {
		return d.inContainer()
	}
	return detectContainerEnvironment()
}

// processHostname returns the hostname Docker gave the container (normally the
// short container ID). It falls back to the real hostname for hand-built
// Daemons.
func (d *Daemon) processHostname() string {
	if d.hostname != nil {
		if h, err := d.hostname(); err == nil {
			return h
		}
		return ""
	}
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

// isLocalHostName reports whether a configured host name denotes the local
// Docker endpoint. Only the local endpoint can host the daemon's own
// container; remote endpoints are always ordinary targets.
func isLocalHostName(name string) bool {
	if name == "" || name == "local" {
		return true
	}
	return strings.HasPrefix(name, "unix://") || strings.HasPrefix(name, "npipe://")
}

// idMatches reports whether a container ID and a hostname refer to the same
// container. Docker truncates the ID used as hostname, so either side may be
// the shorter prefix.
func idMatches(containerID, hostname string) bool {
	if containerID == "" || hostname == "" {
		return false
	}
	return containerID == hostname ||
		strings.HasPrefix(containerID, hostname) ||
		strings.HasPrefix(hostname, containerID)
}

// containerMatchesRef reports whether ref (a container ID or name) identifies
// c.
func containerMatchesRef(c docker.Container, ref string) bool {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if ref == "" {
		return false
	}
	if idMatches(c.ID, ref) {
		return true
	}
	for _, n := range c.Names {
		if strings.TrimPrefix(n, "/") == ref {
			return true
		}
	}
	return false
}

// isSelfContainer reports whether c is the container running this daemon. It
// only answers true inside a container, on the local endpoint, and when the
// container ID matches the process hostname (or DOCKHAND_SELF_CONTAINER
// explicitly names it). There is deliberately no image/name heuristic: a host
// process must never update "itself".
func (d *Daemon) isSelfContainer(c docker.Container, hostNames ...string) bool {
	hostName := ""
	if len(hostNames) > 0 {
		hostName = hostNames[0]
	}
	if !d.runningInContainer() {
		return false
	}
	if !isLocalHostName(hostName) {
		return false
	}
	if override := strings.TrimSpace(os.Getenv("DOCKHAND_SELF_CONTAINER")); override != "" {
		return containerMatchesRef(c, override)
	}
	return idMatches(c.ID, d.processHostname())
}

// enterHandoff records that the durable worker owns the self-update from now
// on. While the handoff is active reconciliation passes are skipped.
func (d *Daemon) enterHandoff(cli docker.Client, workerID, workerName string) {
	d.handoffMu.Lock()
	d.handoff = &handoffState{client: cli, workerID: workerID, workerName: workerName}
	d.handoffMu.Unlock()
}

// clearHandoff resumes normal reconciliation after the worker vanished.
func (d *Daemon) clearHandoff() {
	d.handoffMu.Lock()
	d.handoff = nil
	d.handoffMu.Unlock()
}

// handoffSnapshot returns a consistent copy of the handoff state.
func (d *Daemon) handoffSnapshot() (handoffState, bool) {
	d.handoffMu.Lock()
	defer d.handoffMu.Unlock()
	if d.handoff == nil {
		return handoffState{}, false
	}
	return *d.handoff, true
}

// handoffActive reports whether a handoff is currently in progress.
func (d *Daemon) handoffActive() bool {
	_, ok := d.handoffSnapshot()
	return ok
}

// containerHasName reports whether c owns name (with or without Docker's
// leading slash).
func containerHasName(c docker.Container, name string) bool {
	if name == "" {
		return false
	}
	for _, n := range c.Names {
		if strings.TrimPrefix(n, "/") == name {
			return true
		}
	}
	return false
}

// workerExists reports whether the handoff worker is still present. On a
// listing error it conservatively reports true so a transient Docker failure
// cannot make the daemon race its own worker.
func (d *Daemon) workerExists(ctx context.Context, st handoffState) bool {
	if st.client == nil {
		return false
	}
	list, err := st.client.ListAllContainers(ctx)
	if err != nil {
		logging.Get().Warn().Err(err).Str("worker", st.workerName).Msg("could not check self-update worker; keeping handoff")
		return true
	}
	return handoffWorkerInList(st, list)
}

// handoffWorkerInList reports whether the worker described by st appears in
// list.
func handoffWorkerInList(st handoffState, list []docker.Container) bool {
	for _, c := range list {
		if st.workerID != "" && c.ID == st.workerID {
			return true
		}
		if containerHasName(c, st.workerName) {
			return true
		}
	}
	return false
}

// skipPassDuringHandoff returns true when a reconciliation pass must be
// skipped because a durable worker is handling the self-update. When the
// worker has vanished the handoff is cleared and the pass continues.
func (d *Daemon) skipPassDuringHandoff(ctx context.Context) bool {
	st, ok := d.handoffSnapshot()
	if !ok {
		return false
	}
	if d.workerExists(ctx, st) {
		logging.Get().Debug().Str("worker", st.workerName).Msg("self-update in progress; skipping reconciliation pass")
		return true
	}
	logging.Get().Info().Str("worker", st.workerName).Msg("self-update worker is gone; resuming reconciliation")
	d.clearHandoff()
	return false
}

// resumeExistingWorker looks for a worker left behind by a previous daemon
// process. It runs before stale-container recovery so recovery never races an
// in-flight self-update.
func (d *Daemon) resumeExistingWorker(ctx context.Context) bool {
	// A host process can never be replaced by a worker, so it must keep
	// reconciling even if a worker container is left over on the host.
	if !d.runningInContainer() {
		return false
	}
	for _, h := range d.hosts {
		if !isLocalHostName(h.Name) {
			continue
		}
		list, err := h.Client.ListAllContainers(ctx)
		if err != nil {
			logging.Get().Warn().Err(err).Str("host", h.Name).Msg("could not list containers for self-update worker check")
			continue
		}
		running, runningKnown := d.runningContainerIDs(ctx, h.Client)
		for _, c := range list {
			if c.Labels[WorkerLabel] != "true" {
				continue
			}
			if runningKnown && !running[c.ID] {
				// A worker that already reached a terminal outcome stays
				// around (no auto-remove) but no longer owns anything. Do not
				// hand off to it forever; the normal pass will retire it.
				logging.Get().Info().Str("id", c.ID).Msg("ignoring stopped self-update worker")
				continue
			}
			name := containerName(c)
			d.enterHandoff(h.Client, c.ID, name)
			logging.Get().Info().Str("worker", name).Str("id", c.ID).Msg("existing self-update worker found; entering handoff")
			return true
		}
	}
	return false
}

// handleSelfUpdate reports whether c is the daemon's own container and
// whether the pass must stop after handling it. It never exits the process:
// the durable worker performs the replacement while this daemon stays in
// handoff. A disabled self-update skips only this container, without aborting
// the rest of the pass.
func (d *Daemon) handleSelfUpdate(ctx context.Context, cli docker.Client, c docker.Container, newImage string, hostNames ...string) (handled, stop bool) {
	if !d.isSelfContainer(c, hostNames...) {
		return false, false
	}
	if !d.Config().SelfUpdateEnabled() {
		logging.Get().Info().Str("container", c.ID).Msg("self-update is disabled (self_update: off); skipping own container")
		return true, false
	}
	if newImage == "" {
		logging.Get().Error().Str("container", c.ID).Msg("self-update detected but no target image is available; skipping")
		return true, false
	}
	logging.Get().Info().Str("container", c.ID).Str("image", newImage).Msg("self-update detected! handing off to a durable worker")
	d.notify(ctx, "success", "Self-Update Initiated", "Spawning durable worker to apply the update...")
	d.triggerSelfUpdate(ctx, cli, c, newImage)
	// Never fall through to a direct self-replacement, even when the worker
	// could not be created.
	return true, true
}

// triggerSelfUpdate creates the durable worker and enters handoff. The
// deterministic worker name is the lock: a concurrent daemon can only ever
// collide with it, never spawn a second worker.
func (d *Daemon) triggerSelfUpdate(ctx context.Context, cli docker.Client, c docker.Container, newImage string) bool {
	if newImage == "" {
		logging.Get().Error().Msg("refusing to spawn self-update worker without a target image")
		return false
	}
	name := docker.WorkerName(c.ID)
	if st, ok := d.handoffSnapshot(); ok && st.workerName == name {
		logging.Get().Info().Str("worker", name).Msg("self-update worker already active; keeping handoff")
		return true
	}

	opts := d.workerOptions(ctx, cli, c, name, newImage)
	cmd := []string{"--self-update-worker", c.ID, "--self-update-image", newImage}
	logging.Get().Info().Str("target", c.ID).Str("worker", name).Str("worker_image", c.Image).Str("image", newImage).Msg("spawning durable self-update worker")
	id, err := cli.SpawnWorker(ctx, c.Image, cmd, opts)
	if err == nil {
		d.enterHandoff(cli, id, name)
		return true
	}
	logging.Get().Error().Err(err).Str("worker", name).Msg("failed to spawn self-update worker")

	// The name is the lock: if it already exists, inspect it instead of
	// racing. A running worker is adopted; a stopped one is removed once and
	// the create is retried.
	existing, found, running := d.findWorkerByName(ctx, cli, name)
	if !found {
		return false
	}
	if running {
		logging.Get().Info().Str("worker", name).Str("id", existing.ID).Msg("self-update worker already running; entering handoff")
		d.enterHandoff(cli, existing.ID, name)
		return true
	}
	if err := d.retireStoppedWorker(ctx, cli, existing, name); err != nil {
		logging.Get().Warn().Err(err).Str("worker", name).Str("id", existing.ID).Msg("could not retire the stopped self-update worker; not entering handoff")
		return false
	}
	logging.Get().Info().Str("worker", name).Msg("retired stopped self-update worker; retrying create once")
	id, err = cli.SpawnWorker(ctx, c.Image, cmd, opts)
	if err == nil {
		d.enterHandoff(cli, id, name)
		return true
	}
	logging.Get().Error().Err(err).Str("worker", name).Msg("failed to spawn self-update worker after retry")
	if retried, found, _ := d.findWorkerByName(ctx, cli, name); found {
		d.enterHandoff(cli, retried.ID, name)
		return true
	}
	return false
}

// retireStoppedWorker frees the deterministic worker name. Removal is
// preferred when the client supports it; otherwise the stopped worker is
// renamed aside, which every docker.Client can do and which releases the name
// just the same.
func (d *Daemon) retireStoppedWorker(ctx context.Context, cli docker.Client, worker docker.Container, name string) error {
	if remover, ok := cli.(containerRemover); ok {
		if err := remover.RemoveContainer(ctx, worker.ID); err != nil {
			return fmt.Errorf("remove stopped worker %s: %w", worker.ID, err)
		}
		return nil
	}
	staleName := fmt.Sprintf("%s-stale-%d", name, d.now().UnixNano())
	if err := cli.RenameContainer(ctx, worker.ID, staleName); err != nil {
		return fmt.Errorf("rename stopped worker %s aside: %w", worker.ID, err)
	}
	logging.Get().Info().Str("worker", name).Str("stale_name", staleName).Msg("renamed stopped self-update worker aside")
	return nil
}

// findWorkerByName locates the deterministic worker and reports whether it is
// running. When the running list cannot be read it assumes the worker is
// running, which is the safe choice for the lock.
func (d *Daemon) findWorkerByName(ctx context.Context, cli docker.Client, name string) (docker.Container, bool, bool) {
	list, err := cli.ListAllContainers(ctx)
	if err != nil {
		logging.Get().Warn().Err(err).Str("worker", name).Msg("could not inspect existing worker")
		return docker.Container{}, false, false
	}
	running, runningKnown := d.runningContainerIDs(ctx, cli)
	for _, c := range list {
		if !containerHasName(c, name) {
			continue
		}
		isRunning := !runningKnown || running[c.ID]
		return c, true, isRunning
	}
	return docker.Container{}, false, false
}

// workerOptions builds the durable worker container description. The worker
// runs the daemon's current image (it must contain the same binary and config
// support) with the target's transaction inputs recorded as labels.
func (d *Daemon) workerOptions(ctx context.Context, cli docker.Client, c docker.Container, name, newImage string) docker.WorkerOptions {
	labels := map[string]string{
		WorkerLabel:           "true",
		WorkerDisableLabel:    "true",
		WorkerTargetLabel:     c.ID,
		WorkerTargetNameLabel: containerName(c),
		WorkerImageLabel:      newImage,
		WorkerCreatedLabel:    d.now().UTC().Format(time.RFC3339Nano),
	}
	if inspector, ok := cli.(restartPolicyInspector); ok {
		policyName, retries, err := inspector.InspectRestartPolicy(ctx, c.ID)
		switch {
		case err != nil:
			logging.Get().Warn().Err(err).Str("container", c.ID).Msg("could not read target restart policy for worker labels")
		case policyName != "":
			labels[WorkerRestartPolicyLabel] = formatRestartPolicy(policyName, retries)
		}
	}
	return docker.WorkerOptions{
		Name:          name,
		Binds:         []string{fmt.Sprintf("%s:/var/run/docker.sock", d.Config().HostSocketPath)},
		Labels:        labels,
		Env:           workerEnv(os.Environ()),
		RestartPolicy: "unless-stopped",
		AutoRemove:    false,
	}
}

// formatRestartPolicy renders a restart policy as Docker's CLI syntax
// ("on-failure:3", "unless-stopped", ...).
func formatRestartPolicy(name string, maximumRetryCount int) string {
	if maximumRetryCount > 0 {
		return fmt.Sprintf("%s:%d", name, maximumRetryCount)
	}
	return name
}

// parseRestartPolicy is the inverse of formatRestartPolicy.
func parseRestartPolicy(v string) (name string, maximumRetryCount int, err error) {
	name = strings.TrimSpace(v)
	if i := strings.LastIndex(name, ":"); i >= 0 {
		n, convErr := strconv.Atoi(name[i+1:])
		if convErr != nil {
			return "", 0, fmt.Errorf("invalid restart policy %q: %w", v, convErr)
		}
		maximumRetryCount = n
		name = name[:i]
	}
	if name == "" {
		return "", 0, fmt.Errorf("invalid restart policy %q", v)
	}
	return name, maximumRetryCount, nil
}

// workerEnv keeps only DOCKHAND_* variables from the provided environment so
// the self-update worker inherits the daemon's configuration without leaking
// unrelated host variables into the worker container.
func workerEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		if strings.HasPrefix(kv, "DOCKHAND_") {
			out = append(out, kv)
		}
	}
	return out
}
