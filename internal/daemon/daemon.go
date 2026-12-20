package daemon

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/history"
	"github.com/dockhand/dockhand/internal/imageverify"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
	"github.com/dockhand/dockhand/internal/notify"
	"github.com/dockhand/dockhand/internal/schedule"
	"github.com/dockhand/dockhand/internal/semver"
	"github.com/dockhand/dockhand/internal/stack"
	"github.com/dockhand/dockhand/internal/state"
)

// failureInfo tracks consecutive pull failures for circuit breaker state.
type failureInfo struct {
	count           int
	lastFailureAt   time.Time
	suppressedUntil time.Time
}

// Daemon is the core loop that checks for image updates and applies them.
type Daemon struct {
	// cfgMu guards cfg and sched. Config pointers are never mutated after
	// publication; Reload swaps the pointer and rebuilds sched together so
	// readers keep a consistent snapshot of both.
	cfgMu    sync.RWMutex
	cfg      *config.Config
	sched    schedule.Scheduler
	hosts    []Host
	resolver *semver.Resolver // FIELD ADDED
	// verifier checks image signatures before an update is applied. It is
	// built from the configuration at startup and injectable for tests.
	verifier imageverify.Verifier
	quit     chan struct{}
	quitOnce sync.Once
	wg       sync.WaitGroup   // tracks active reconciliation passes
	Now      func() time.Time // injectable clock for testing
	notifier *notify.MultiNotifier
	exitFunc func(int) // injectable exit function (defaults to os.Exit)
	cancel   func()    // cancel function for active context (set at Start)
	// stateMu guards cancel/stopping so Stop and Start cannot race.
	stateMu  sync.Mutex
	stopping bool
	// passSem ensures reconciliation passes never overlap.
	passSem chan struct{}
	// reloadCh wakes the poll loop after a configuration reload.
	reloadCh chan struct{}
	// circuit breaker state for pull failures
	cbMu         sync.Mutex
	pullFailures map[string]*failureInfo
	// per-registry rate-limit backoff state
	rateMu     sync.Mutex
	rateLimits map[string]*rateLimitInfo
	// historyAppend is the audit-trail writer (injectable for tests). It is
	// best-effort: errors are logged and never affect the update.
	historyAppend func(history.Record) error
	// inContainer and hostname identify the daemon's own container. They are
	// injectable because the test process does not run inside a container.
	inContainer func() bool
	hostname    func() (string, error)
	// handoffMu guards handoff, which is set while a durable self-update
	// worker owns the update. While set, reconciliation passes are skipped.
	handoffMu sync.Mutex
	handoff   *handoffState
}

// Host represents a managed Docker endpoint.
type Host struct {
	Name   string
	Client docker.Client
}

// New creates a daemon with an injected list of hosts to manage
func New(cfg *config.Config, hosts []Host) *Daemon {
	d := &Daemon{
		hosts:         hosts,
		resolver:      newResolver(cfg),
		verifier:      buildVerifier(cfg),
		quit:          make(chan struct{}),
		passSem:       make(chan struct{}, 1),
		reloadCh:      make(chan struct{}, 1),
		Now:           time.Now,
		exitFunc:      os.Exit,
		historyAppend: history.Append,
		inContainer:   detectContainerEnvironment,
		hostname:      os.Hostname,
	}
	d.cfg = cfg
	if sched, err := schedulerFromConfig(cfg); err != nil {
		// ValidateValues rejects this before New in normal startup. Stay
		// closed (no updates) if a caller bypasses validation with a broken
		// schedule rather than silently ignoring the restriction.
		logging.Get().Error().Err(err).Msg("invalid scheduling configuration; container updates are disabled until it is fixed")
	} else {
		d.sched = sched
	}

	// Initialize notifiers
	d.initNotifiers()

	// Log config validation warnings
	for _, w := range cfg.Validate() {
		logging.Get().Warn().Str("warning", w).Msg("config validation")
	}

	return d
}

// initNotifiers initializes all configured notifiers for the daemon
func (d *Daemon) initNotifiers() {
	d.notifier = NewNotifier(d.Config())
}

// NewNotifier builds the notifier described by cfg. It is exported so the
// self-update worker (which has no Daemon) can report the transaction outcome
// through the same transports as the daemon.
func NewNotifier(cfg *config.Config) *notify.MultiNotifier {
	m := notify.NewMultiNotifier()
	if cfg == nil {
		return m
	}
	// Use a compact entries list to reduce cognitive complexity (avoids many inline ifs)
	entries := []struct {
		enabled bool
		add     func()
	}{
		{cfg.DiscordWebhook != "", func() { m.Add(&notify.Discord{WebhookURL: cfg.DiscordWebhook}) }},
		{cfg.SlackWebhook != "", func() { m.Add(&notify.Slack{WebhookURL: cfg.SlackWebhook}) }},
		{cfg.TeamsWebhook != "", func() { m.Add(&notify.Teams{WebhookURL: cfg.TeamsWebhook}) }},
		{cfg.TelegramToken != "" && cfg.TelegramChatID != "", func() { m.Add(&notify.Telegram{BotToken: cfg.TelegramToken, ChatID: cfg.TelegramChatID}) }},
		{cfg.MastodonServer != "" && cfg.MastodonToken != "", func() {
			m.Add(&notify.Mastodon{ServerURL: cfg.MastodonServer, AccessToken: cfg.MastodonToken})
		}},
		{cfg.EmailHost != "" && len(cfg.EmailTo) > 0, func() {
			m.Add(&notify.Email{Host: cfg.EmailHost, Port: cfg.EmailPort, User: cfg.EmailUser, Pass: cfg.EmailPass, To: cfg.EmailTo})
		}},
		{cfg.GenericWebhookURL != "", func() { m.Add(&notify.Generic{WebhookURL: cfg.GenericWebhookURL}) }},
		{cfg.GotifyURL != "" && cfg.GotifyToken != "", func() { m.Add(&notify.Gotify{ServerURL: cfg.GotifyURL, Token: cfg.GotifyToken}) }},
		{cfg.PushoverUser != "" && cfg.PushoverToken != "", func() { m.Add(&notify.Pushover{UserKey: cfg.PushoverUser, APIToken: cfg.PushoverToken}) }},
		{cfg.AppriseURL != "", func() { m.Add(&notify.Apprise{APIURL: cfg.AppriseURL}) }},
	}
	for _, e := range entries {
		if e.enabled {
			e.add()
		}
	}
	return m
}

// NotifyOutcome sends one notification for the self-update worker using cfg and
// waits briefly for delivery. It never fails the worker: notification problems
// are logged by the notifier.
func NotifyOutcome(ctx context.Context, cfg *config.Config, level, title, message string) {
	if cfg == nil {
		return
	}
	d := &Daemon{cfg: cfg, notifier: NewNotifier(cfg), Now: time.Now}
	if sched, err := schedulerFromConfig(cfg); err == nil {
		d.sched = sched
	}
	d.notify(ctx, level, title, message)
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = d.notifier.Wait(waitCtx)
}

// containerStopper is an optional capability a docker.Client may implement to
// stop a container. The bundled client does not implement it (yet); when a
// stale container is still running next to its replacement, recovery refuses
// to touch it instead of risking two containers sharing the same volumes.
type containerStopper interface {
	StopContainer(ctx context.Context, containerID string) error
}

// recoverStaleOldContainers attempts to find containers left in "-old-" state
// after a crash or interrupted update. When the original name is missing the
// old container is renamed back; when the replacement already exists the old
// one is the stale copy and must not keep running next to it.
func (d *Daemon) recoverStaleOldContainers(ctx context.Context) {
	for _, h := range d.hosts {
		list, err := h.Client.ListAllContainers(ctx)
		if err != nil {
			logging.Get().Warn().Err(err).Str("host", h.Name).Msg("failed listing containers for recovery pass")
			continue
		}
		running, runningKnown := d.runningContainerIDs(ctx, h.Client)
		existing := d.buildExistingNames(list)
		entries := d.findStaleEntries(list, existing)
		for _, e := range entries {
			d.recoverStaleEntry(ctx, h.Client, e, running[e.c.ID], runningKnown)
		}
	}
}

// runningContainerIDs returns the set of running container IDs. The boolean is
// false when the list could not be read, in which case callers must assume a
// container may still be running.
func (d *Daemon) runningContainerIDs(ctx context.Context, cli docker.Client) (map[string]bool, bool) {
	running := make(map[string]bool)
	list, err := cli.ListRunningContainers(ctx)
	if err != nil {
		logging.Get().Warn().Err(err).Msg("failed listing running containers for recovery; assuming stale containers may be running")
		return running, false
	}
	for _, c := range list {
		running[c.ID] = true
	}
	return running, true
}

// buildExistingNames returns a set of container names found in the provided list
func (d *Daemon) buildExistingNames(list []docker.Container) map[string]struct{} {
	existing := make(map[string]struct{})
	for _, c := range list {
		for _, n := range c.Names {
			trimmed := strings.TrimPrefix(n, "/")
			existing[trimmed] = struct{}{}
		}
	}
	return existing
}

type staleEntry struct {
	c       docker.Container
	trimmed string
	orig    string
	// replacementExists is true when a container already owns the original
	// name, meaning the "-old-" container is the leftover from a completed or
	// interrupted replace rather than from a rename that needs undoing.
	replacementExists bool
}

// findStaleEntries returns containers whose name matches the '-old-<id>'
// pattern and which are known rename records previously performed by Dockhand.
// Entries are returned whether or not the original name still exists: the
// caller decides how to recover each case.
func (d *Daemon) findStaleEntries(list []docker.Container, existing map[string]struct{}) []staleEntry {
	out := make([]staleEntry, 0)
	seen := make(map[string]struct{})
	for _, c := range list {
		if _, ok := seen[c.ID]; ok {
			continue
		}
		// Retained rollback points are intentionally stopped under their
		// "-old-" name; recovery must leave them alone.
		if d.isRetainedContainer(c) {
			continue
		}
		for _, n := range c.Names {
			trimmed := strings.TrimPrefix(n, "/")
			m := oldContainerNameRe.FindStringSubmatch(trimmed)
			if m == nil {
				continue
			}
			orig := m[1]
			if !d.isRecordedStale(trimmed, orig) {
				continue
			}
			_, replaced := existing[orig]
			seen[c.ID] = struct{}{}
			out = append(out, staleEntry{c: c, trimmed: trimmed, orig: orig, replacementExists: replaced})
			break
		}
	}
	return out
}

// isRecordedStale reports whether the "-old-" name is one Dockhand recorded
// during a rename and whether it still belongs to the expected original name.
func (d *Daemon) isRecordedStale(trimmed, orig string) bool {
	// Only consider entries that we recorded earlier during a rename
	rec, found, err := state.GetRenameRecordByTmpName(trimmed)
	if err != nil {
		logging.Get().Warn().Err(err).Str("tmp_name", trimmed).Msg("failed reading state file when looking for stale entries")
		return false
	}
	if !found {
		// not our rename; skip
		return false
	}
	if rec.Retained {
		// A retained rollback point is deliberately kept stopped under its
		// temporary name; recovery must not rename or stop it.
		return false
	}
	if rec.OrigName != orig {
		// mismatch: skip to be safe
		return false
	}
	return true
}

// recoverStaleEntry recovers one recorded stale container. It never removes
// images or volumes; at most it stops a leftover container.
func (d *Daemon) recoverStaleEntry(ctx context.Context, cli docker.Client, e staleEntry, running, runningKnown bool) {
	if e.replacementExists {
		d.recoverStaleWithReplacement(ctx, cli, e, running, runningKnown)
		return
	}
	logging.Get().Warn().Str("found", e.trimmed).Str("target", e.orig).Msg("stale old container detected; attempting recovery")
	if err := cli.RenameContainer(ctx, e.c.ID, e.orig); err != nil {
		logging.Get().Error().Err(err).Str("container", e.c.ID).Msg("failed to rename stale container")
		d.notify(ctx, "warning", "Recovery failed", fmt.Sprintf("failed to rename %s back to %s: %v", e.trimmed, e.orig, err))
		return
	}
	logging.Get().Info().Str("container", e.c.ID).Str("new_name", e.orig).Msg("renamed stale container back to original name")
	// Clean up the state record now that recovery is complete
	d.removeRenameRecord(e.c.ID)
	d.notify(ctx, "warning", "Recovery performed", fmt.Sprintf("renamed %s back to %s", e.trimmed, e.orig))
}

// recoverStaleWithReplacement handles a crash after the replacement was
// created: the original name now belongs to the new, authoritative container
// while the old one may still be running under "-old-". The old container is
// stopped (never removed together with its volumes) and its state record is
// cleared.
func (d *Daemon) recoverStaleWithReplacement(ctx context.Context, cli docker.Client, e staleEntry, running, runningKnown bool) {
	log := logging.Get().Warn().Str("stale", e.trimmed).Str("replacement", e.orig).Str("container", e.c.ID)
	if runningKnown && !running {
		log.Msg("stale old container is stopped and its replacement is authoritative; clearing state record")
		d.removeRenameRecord(e.c.ID)
		return
	}
	stopper, canStop := cli.(containerStopper)
	if !canStop {
		// We cannot verify or stop it through the Client interface. Keep the
		// record so a capable version can retry, and make the condition loud.
		log.Msg("stale old container may still be running beside its replacement; refusing to touch it because this Docker client cannot stop containers")
		d.notify(ctx, "warning", "Recovery needed",
			fmt.Sprintf("%s may still be running beside %s; stop or remove it manually", e.trimmed, e.orig))
		return
	}
	if err := stopper.StopContainer(ctx, e.c.ID); err != nil {
		log.Err(err).Msg("failed to stop stale old container; keeping state record")
		d.notify(ctx, "warning", "Recovery failed", fmt.Sprintf("failed to stop stale container %s: %v", e.trimmed, err))
		return
	}
	log.Msg("stopped stale old container; the replacement remains authoritative")
	d.removeRenameRecord(e.c.ID)
	d.notify(ctx, "warning", "Recovery performed", fmt.Sprintf("stopped stale container %s; kept replacement %s", e.trimmed, e.orig))
}

// removeRenameRecord clears the persisted record for a recovered container.
func (d *Daemon) removeRenameRecord(containerID string) {
	if err := state.RemoveRenameRecordByContainerID(containerID); err != nil {
		logging.Get().Warn().Err(err).Str("container", containerID).Msg("failed to clean up state record after recovery")
	}
}

// Start runs the main polling loop
func (d *Daemon) Start() {
	logging.Get().Info().Dur("interval", d.Config().PollInterval).Msg("starting dockhand daemon")
	ctx, cancel := context.WithCancel(context.Background())
	d.stateMu.Lock()
	d.cancel = cancel
	d.stateMu.Unlock()
	// A worker left by a previous process owns any in-flight self-update.
	// Check it before recovery so the two never race over the same container.
	if !d.resumeExistingWorker(ctx) {
		// Attempt recovery of stale '-old-...' containers on startup
		d.recoverStaleOldContainers(ctx)
	}

	// Run an immediate pass so users don't wait for the first tick
	if d.beginPass() {
		go func() {
			defer d.wg.Done()
			d.once(ctx)
		}()
	}

	ticker := time.NewTicker(d.Config().PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if !d.beginPass() {
				return
			}
			d.once(ctx)
			d.wg.Done()
		case <-d.reloadCh:
			interval := d.Config().PollInterval
			ticker.Reset(interval)
			logging.Get().Info().Dur("interval", interval).Msg("poll interval reloaded")
		case <-d.quit:
			logging.Get().Info().Msg("stopping daemon")
			return
		}
	}
}

// beginPass registers a reconciliation pass with the wait group unless the
// daemon is already stopping. Reguarding with stateMu prevents Add racing Wait.
func (d *Daemon) beginPass() bool {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	if d.stopping {
		return false
	}
	d.wg.Add(1)
	return true
}

// once runs one reconciliation pass
func (d *Daemon) once(ctx context.Context) {
	// While a durable self-update worker exists this process must not touch
	// any container: the worker owns the transaction. Health endpoints are
	// served outside the daemon loop and stay up.
	if d.skipPassDuringHandoff(ctx) {
		metrics.SetLastRun(d.Now())
		return
	}
	// Never let two passes run at the same time: a slow pass (pull, verify
	// timeout) plus a short poll interval could otherwise update the same
	// container twice concurrently.
	select {
	case d.passSem <- struct{}{}:
		defer func() { <-d.passSem }()
	default:
		logging.Get().Warn().Msg("previous reconciliation pass still running; skipping this tick")
		return
	}
	logging.Get().Info().Msg("polling for updates")
	cfg := d.Config()
	sched := d.Scheduler()
	now := d.Now()

	// A configured cron expression is a pass-wide gate: a pass/container is
	// allowed only when BOTH the window policy and the cron match. There is
	// no per-container cron override, so a non-matching minute skips the
	// whole pass. Cron fields are evaluated in now's location.
	if sched.Cron != nil && !sched.Cron.Matches(now) {
		logging.Get().Info().Str("cron", cfg.ScheduleCron).Msg("outside cron schedule, skipping update pass")
		metrics.SetLastRun(now)
		return
	}
	// Evaluate the global window once per pass. It is only safe to skip a
	// host outright when no container on it could override the global window
	// through a label, which is checked after listing the containers.
	globalAllowed, globalReason := sched.Policy.Allowed(now, "", nil)
	windowSkipped := true
	// Shared concurrency limit across ALL hosts
	limit := cfg.MaxConcurrentUpdates
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup

	// Global stop signal
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	triggerStop := func() { stopOnce.Do(func() { close(stopCh) }) }

	// Iterate over all hosts
	for _, h := range d.hosts {
		containers, err := h.Client.ListRunningContainers(ctx)
		if err != nil {
			logging.Get().Error().Err(err).Str("host", h.Name).Msg("failed to list containers")
			continue
		}

		// Order this host's containers by declared dependencies and build the
		// gate that keeps dependents from starting before their dependencies
		// finished successfully.
		plan := planHost(containers)
		gate := newUpdateGate(plan.containers, plan.deps)

		// Fast path: the global window is closed and nothing on this host
		// can override it, so no container here could be updated.
		if !globalAllowed && !anyContainerAllowed(sched, now, plan.containers) {
			logging.Get().Info().Str("window", cfg.PatchWindow).Str("reason", globalReason).Msg("outside patch window, skipping host")
			continue
		}
		windowSkipped = false

		for _, c := range plan.containers {
			// Check stop signal
			select {
			case <-stopCh:
				goto WaitAndExit
			case <-ctx.Done():
				goto WaitAndExit
			default:
			}

			wg.Add(1)
			// PASS THE SPECIFIC CLIENT (h.Client) to the goroutine
			go func(cli docker.Client, c docker.Container, hostName string) {
				defer wg.Done()
				succeeded := false
				// Always release dependents, including when this container is
				// skipped, so a cancelled or failed update cannot leave the
				// gate blocked forever.
				defer func() { gate.finish(c.ID, succeeded) }()

				if !gate.wait(ctx, c.ID) {
					return
				}

				// Per-container window evaluation: a dockhand.patch_window
				// label (or a configured container override) wins over the
				// global window.
				if allowed, reason := containerAllowed(sched, now, c); !allowed {
					logging.Get().Info().Str("container", c.ID).Str("reason", reason).Msg("outside patch window for container; skipping")
					// Not a failure: release dependents instead of blocking them.
					succeeded = true
					return
				}

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-stopCh:
					return
				case <-ctx.Done():
					return
				}

				shouldStop, ok := d.handleContainer(ctx, cli, c, hostName)
				succeeded = ok
				if shouldStop {
					logging.Get().Info().Str("container", c.ID).Str("host", hostName).Msg("self-update triggered; aborting remaining parallel tasks")
					triggerStop()
				}
			}(h.Client, c, h.Name)
		}
	}

WaitAndExit:
	wg.Wait()
	if !globalAllowed && windowSkipped {
		metrics.IncPatchWindowSkip()
	}
	metrics.SetLastRun(d.Now())
}

// sourceImageLabel records the tag a digest-pinned container was created
// from. Without it a digest reference cannot be checked for updates.
const sourceImageLabel = "dockhand.source_image"

// isDigestRef reports whether the image reference is pinned by digest.
func isDigestRef(image string) bool { return strings.Contains(image, "@") }

// imageRepository returns the repository part of an image reference
// (registry/namespace/name) without tag or digest. A registry port such as
// "localhost:5000/nginx" is preserved because the colon is before the slash.
func imageRepository(image string) string {
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	lastSlash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > lastSlash {
		ref = ref[:i]
	}
	return ref
}

// manageableImage returns the reference used to look for updates for the
// container. Digest-pinned containers keep the source tag in a label; when the
// label is missing we fall back to "<repo>:latest" under manage_latest_only,
// since that is the only tag an unlabeled container could have been managed
// from. With an explicit semver policy the digest's repository is enough.
func (d *Daemon) manageableImage(c docker.Container) string {
	if !isDigestRef(c.Image) {
		return c.Image
	}
	if tag := c.Labels[sourceImageLabel]; tag != "" {
		return tag
	}
	if _, hasPolicy := c.Labels["dockhand.policy"]; hasPolicy {
		return c.Image
	}
	if d.Config().ManageLatestOnly {
		return imageRepository(c.Image) + ":latest"
	}
	return c.Image
}

// shouldManage returns whether the daemon should attempt to manage the given
// container.
func (d *Daemon) shouldManage(c docker.Container) bool {
	// Retained rollback points are kept stopped under their "-old-" name and
	// must never be updated, started or renamed by normal management.
	if d.isRetainedContainer(c) {
		logging.Get().Info().Strs("names", c.Names).Str("id", c.ID).Msg("skipping retained rollback container")
		return false
	}
	cfg := d.Config()
	view := stackContainer(c)
	compat := stack.CompatFor(view)

	// Compose awareness: replacing a Compose container outside Compose leaves
	// its Compose metadata stale, so warn once per container and pass and
	// honour manage_compose.
	if stack.ComposeManaged(view) {
		logging.Get().Warn().Str("container", c.ID).Msg(stack.ComposeWarning(view))
		if !cfg.ManageCompose {
			logging.Get().Info().Strs("names", c.Names).Str("id", c.ID).Msg("skipping compose-managed container because manage_compose is disabled")
			return false
		}
	}

	// Enabled is the normalized dockhand.enable/dockhand.disable/watchtower
	// opinion, with Dockhand's labels taking precedence. Without any opinion
	// the opt-in/opt-out default applies.
	if compat.Enabled != nil {
		if !*compat.Enabled {
			return false
		}
	} else if !cfg.OptOut {
		return false
	}

	// only manage containers using tag 'latest' by default if configured.
	// Containers with a semver policy are exempt: the policy decides the tag.
	if cfg.ManageLatestOnly && !isLatestTag(d.manageableImage(c)) {
		if _, hasPolicy := c.Labels["dockhand.policy"]; !hasPolicy {
			logging.Get().Info().Strs("names", c.Names).Str("id", c.ID).Msg("skipping container – not using latest tag")
			return false
		}
	}
	return true
}

// handleContainer pulls image for a container and triggers processing if an update is found.
// Returns stop=true when the daemon should stop (e.g., due to self-update
// initiation) and ok=false when the container could not be handled
// successfully, which makes dependents wait and then skip.
func (d *Daemon) handleContainer(ctx context.Context, cli docker.Client, c docker.Container, hostName string) (stop, ok bool) {
	compat := stack.CompatFor(stackContainer(c))
	if !d.shouldManage(c) {
		return false, true
	}

	// 1. Resolve target image (policy-aware)
	targetImage, resolved := d.resolveTargetImage(ctx, c)
	if !resolved {
		return false, false
	}

	logging.Get().Info().Strs("names", c.Names).Str("id", c.ID).Str("target", targetImage).Msg("considering container")

	// 2. Pull and compute run image (may be pinned). Watchtower's no-pull
	// label skips the registry entirely; without a pull there is no fresh
	// image ID, so only the container's current ID can be compared later.
	pulledID, runImage := "", targetImage
	if compat.NoPull {
		logging.Get().Info().Str("container", c.ID).Str("image", targetImage).Msg("no-pull label set; skipping image pull")
	} else {
		var err error
		pulledID, runImage, err = d.pullAndPin(ctx, cli, targetImage, c)
		if err != nil {
			return false, false
		}
	}

	// 3. Decide whether to process/update
	return d.decideAndProcess(ctx, cli, c, targetImage, pulledID, runImage, compat, hostName)
}

// resolveTargetImage applies SemVer policy (if present) and returns the
// resolved target image. The returned boolean indicates whether processing
// should continue (false = skip this pass).
func (d *Daemon) resolveTargetImage(ctx context.Context, c docker.Container) (string, bool) {
	targetImage := d.manageableImage(c)
	if isDigestRef(c.Image) && targetImage == c.Image {
		logging.Get().Warn().Str("container", c.ID).Str("image", c.Image).Msg("digest-pinned container has no source tag; set the " + sourceImageLabel + " label to keep update checks working")
	}
	if policy, ok := c.Labels["dockhand.policy"]; ok && policy != "" {
		logging.Get().Debug().Str("container", c.ID).Str("policy", policy).Msg("resolving semver policy")
		resolved, err := d.resolver.Resolve(ctx, targetImage, policy)
		if err != nil {
			logging.Get().Error().Err(err).Str("container", c.ID).Msg("failed to resolve semver policy")
			// Skip this pass on resolution failure
			return "", false
		}
		if resolved != targetImage {
			logging.Get().Info().Str("container", c.ID).Str("current", targetImage).Str("target", resolved).Msg("semver policy resolved new tag")
			targetImage = resolved
		}
	}
	return targetImage, true
}

// pullAndPin pulls the target image and returns the pulled image ID and the
// actual runImage (which may be the repo digest if pinning is enabled).
// On error it logs, notifies if appropriate, increments metrics, and
// returns an error.
func (d *Daemon) pullAndPin(ctx context.Context, cli docker.Client, targetImage string, c docker.Container) (string, string, error) {
	// While a registry is backing off after rate limiting, skip the pull
	// entirely: retrying earlier only burns the remaining quota and produces
	// duplicate error notifications.
	if wait, limited := d.registryBackoff(targetImage); limited {
		logging.Get().Info().Str("registry", registryHost(targetImage)).Dur("retry_in", wait.Round(time.Second)).Msg("skipping pull during registry rate-limit backoff")
		return "", "", fmt.Errorf("registry %s is rate limited; retry in %s", registryHost(targetImage), wait.Round(time.Second))
	}

	pulledID, repoDigest, err := cli.PullImage(ctx, targetImage)
	if err != nil {
		logging.Get().Error().Err(err).Str("image", targetImage).Str("container", c.ID).Msg("failed pulling image")
		metrics.IncImagePullFailure()
		notifyAllowed := true
		if isRateLimitError(err) {
			backoff, first := d.noteRateLimit(targetImage)
			logging.Get().Warn().Str("registry", registryHost(targetImage)).Dur("backoff", backoff).Msg("registry rate limit detected; backing off")
			// Only the first failure of a backoff episode is worth a
			// notification; repeats are the same condition.
			notifyAllowed = first
		}
		if notifyAllowed && d.shouldNotifyPullFailure(targetImage) {
			d.notify(ctx, "failure", fmt.Sprintf("Pull failed: %s", c.ID), err.Error())
		}
		metrics.IncUpdateFailed()
		return "", "", err
	}

	d.clearPullFailure(targetImage)
	d.clearRateLimit(targetImage)
	metrics.IncImagePullSuccess()

	runImage := targetImage
	shouldPin := d.Config().PinDigests
	if v, ok := c.Labels["dockhand.pin"]; ok {
		shouldPin = (v == "true")
	}
	if shouldPin && repoDigest != "" {
		runImage = repoDigest
		logging.Get().Debug().Str("container", c.ID).Str("pinned_digest", runImage).Msg("pinning update to digest")
	}
	return pulledID, runImage, nil
}

// decideAndProcess determines if an update should be applied and triggers processing.
// Returns stop=true when the daemon should stop (e.g., self-update initiated)
// and ok=false when an update that was attempted failed.
func (d *Daemon) decideAndProcess(ctx context.Context, cli docker.Client, c docker.Container, targetImage, pulledID, runImage string, compat stack.Compat, hostName string) (stop, ok bool) {
	needsUpdate := d.updateNeeded(targetImage, pulledID, c)
	needsPin := !compat.NoPull && d.pinNeeded(c, runImage)
	if !needsUpdate && !needsPin {
		return false, true
	}

	if compat.MonitorOnly {
		reason := "update required"
		if !needsUpdate {
			reason = "digest pin required"
		}
		logging.Get().Info().Str("container", c.ID).Str("image_new", runImage).Msg("monitor-only label set: " + reason + "; not recreating")
		d.notify(ctx, "info", fmt.Sprintf("Update available (monitor-only): %s", c.ID), fmt.Sprintf("new_image=%s old_image=%s", runImage, c.ImageID))
		return false, true
	}

	if needsUpdate {
		logging.Get().Info().Str("container", c.ID).Str("image_new", runImage).Msg("update required")
	} else {
		logging.Get().Info().Str("container", c.ID).Str("image_new", runImage).Msg("content unchanged, but applying digest pin")
	}
	return d.processContainer(ctx, cli, c, pulledID, targetImage, runImage, hostName)
}

// updateNeeded returns true when the image tag or content indicates an update is required.
func (d *Daemon) updateNeeded(targetImage, pulledID string, c docker.Container) bool {
	compat := stack.CompatFor(stackContainer(c))
	if compat.NoPull {
		// The image was not pulled, so no fresh ID exists to compare. Only an
		// ID we already have can prove an update; a tag alone is not enough.
		return pulledID != "" && pulledID != c.ImageID
	}
	if isDigestRef(c.Image) {
		// c.Image is an immutable digest, so a tag/ref comparison would always
		// report an update. Compare content instead to avoid recreating the
		// container on every pass.
		return pulledID != "" && pulledID != c.ImageID
	}
	return targetImage != c.Image || (pulledID != "" && pulledID != c.ImageID)
}

// pinNeeded returns true when a digest pin should be applied even if content appears unchanged
func (d *Daemon) pinNeeded(c docker.Container, runImage string) bool {
	shouldPin := d.Config().PinDigests
	if v, ok := c.Labels["dockhand.pin"]; ok {
		shouldPin = (v == "true")
	}
	return runImage != c.Image && shouldPin
}

// processContainer handles update logic for a single container. Returns
// stop=true if the daemon should stop (e.g. when initiating self-update) and
// ok=false when the update failed.
func (d *Daemon) processContainer(ctx context.Context, cli docker.Client, c docker.Container, pulledID, targetImage, runImage, hostName string) (stop, ok bool) {
	// Dry-run must be checked before self-update: a dry run must never spawn
	// a worker or shut the daemon down. It never recreates anything, so
	// signature verification is skipped as well.
	if d.handleDryRun(ctx, c, pulledID, runImage) {
		return false, true
	}
	// Verify the image signature before anything is recreated or a
	// self-update worker is spawned for it.
	verified, err := d.verifyTargetImage(ctx, c, targetImage)
	if err != nil {
		return false, false
	}
	// Self-update protection
	if handled, stop := d.handleSelfUpdate(ctx, cli, c, targetImage, hostName); handled {
		return stop, true
	}
	// Perform actual update
	return false, d.performUpdate(ctx, cli, c, pulledID, targetImage, runImage, verified)
}

// handleDryRun returns true when dry-run handling was performed
func (d *Daemon) handleDryRun(ctx context.Context, c docker.Container, pulledID string, targetImage string) bool {
	if !d.Config().DryRun {
		return false
	}
	logging.Get().Info().Str("container", c.ID).Msg("dry-run mode: update available (skipping recreate)")
	d.notify(ctx, "info", fmt.Sprintf("Update available (dry-run): %s", c.ID), fmt.Sprintf("new_image=%s (%s) old_image=%s", targetImage, pulledID, c.ImageID))
	return true
}

// performUpdate performs RecreateContainer and handles success/failure
// notifications and cleanup. It returns false when the update failed.
// verified is the image signature verification outcome recorded in history
// (nil when verification was not attempted).
func (d *Daemon) performUpdate(ctx context.Context, cli docker.Client, c docker.Container, newImageID, sourceTag, targetImage string, verified *bool) bool {
	oldImage := c.ImageID
	cfg := d.Config()
	compat := stack.CompatFor(stackContainer(c))
	_, keepOld := d.rollbackPolicy()
	opts := docker.RecreateOptions{
		VerifyTimeout:  cfg.VerifyTimeout,
		VerifyInterval: cfg.VerifyInterval,
		HealthcheckCmd: cfg.VerifyCommand,
		HookTimeout:    cfg.HookTimeout,
		StopTimeout:    compat.StopTimeout,
		RetainOld:      keepOld,
	}
	if sourceTag != "" && !strings.Contains(sourceTag, "@") {
		// Remember which tag this container came from so digest-pinned
		// containers remain manageable on later passes.
		opts.Labels = map[string]string{sourceImageLabel: sourceTag}
	}
	updateStart := d.Now()
	// Use targetImage here instead of c.Image
	err := cli.RecreateContainer(ctx, c, targetImage, opts)
	// The audit trail is best-effort and must never influence the update.
	d.recordHistory(c, oldImage, targetImage, updateStart, err, verified)
	if err != nil {
		logging.Get().Error().Err(err).Str("container", c.ID).Msg("failed to update container")
		d.notify(ctx, "failure", fmt.Sprintf("Update failed: %s", c.ID), err.Error())
		metrics.IncUpdateFailed()
		return false
	}
	updateDuration := d.Now().Sub(updateStart).Seconds()
	metrics.ObserveUpdateDuration(updateDuration)
	logging.Get().Info().Str("container", c.ID).Float64("duration_seconds", updateDuration).Msg("updated container")
	metrics.IncUpdate()

	d.notify(ctx, "success", fmt.Sprintf("Container updated: %s", c.ID), fmt.Sprintf("image=%s old_image=%s", targetImage, oldImage))

	// Retention is best-effort: the update already succeeded.
	if keepOld {
		d.recordRollbackPoint(ctx, cli, c, oldImage, newImageID)
	}
	d.cleanupImages(ctx, cli, oldImage, newImageID, targetImage)
	return true
}

// shouldNotifyPullFailure updates circuit breaker state for the given image and
// returns true when a notification should be sent (first failure and after cooldown).
func (d *Daemon) shouldNotifyPullFailure(image string) bool {
	now := d.Now()
	cfg := d.Config()
	d.cbMu.Lock()
	if d.pullFailures == nil {
		d.pullFailures = make(map[string]*failureInfo)
	}
	fi, ok := d.pullFailures[image]
	if !ok {
		fi = &failureInfo{count: 1, lastFailureAt: now}
		d.pullFailures[image] = fi
		// first failure -> notify
		d.cbMu.Unlock()
		return true
	}
	// if currently suppressed and cooldown hasn't elapsed, keep suppressing
	if fi.suppressedUntil.After(now) {
		fi.count++
		// Do not refresh lastFailureAt here: doing so would keep extending the
		// cooldown forever while failures continue.
		d.cbMu.Unlock()
		return false
	}
	// if cooldown elapsed, reset count (measure from the end of suppression)
	if now.Sub(fi.lastFailureAt) > cfg.CircuitBreakerCooldown {
		fi.count = 1
		fi.lastFailureAt = now
		fi.suppressedUntil = time.Time{}
		d.cbMu.Unlock()
		return true
	}
	fi.count++
	fi.lastFailureAt = now
	// if threshold exceeded, suppress for cooldown (allow notifications up to threshold)
	if cfg.CircuitBreakerThreshold > 0 && fi.count > cfg.CircuitBreakerThreshold {
		fi.suppressedUntil = now.Add(cfg.CircuitBreakerCooldown)
		d.cbMu.Unlock()
		return false
	}
	d.cbMu.Unlock()
	return true
}

func (d *Daemon) clearPullFailure(image string) {
	d.cbMu.Lock()
	defer d.cbMu.Unlock()
	delete(d.pullFailures, image)
}

// notify sends a notification if the configured level allows it
// level: "success" | "failure"
func (d *Daemon) notify(ctx context.Context, level, title, message string) {
	if d.notifier == nil {
		// A Daemon assembled by hand (or one whose notifier failed to
		// initialize) must not panic while reporting an update.
		return
	}
	if !d.notifyAllowed(level) {
		return
	}
	// Quiet hours only silence non-failure notifications: an update that
	// failed must still be reported. Update history is written regardless,
	// before notifications are attempted.
	if level != "failure" && d.Scheduler().QuietHours.InQuietHours(d.Now()) {
		logging.Get().Info().Str("level", level).Str("title", title).Msg("quiet hours active; suppressing notification")
		return
	}
	d.notifier.Send(ctx, title, message)
}

// notifyAllowed reports whether the current configuration permits a
// notification of the given level. It reads one consistent config snapshot.
func (d *Daemon) notifyAllowed(level string) bool {
	configLevel := strings.ToLower(d.Config().NotificationLevel)
	if configLevel == "none" {
		return false
	}
	if configLevel == "failure" && level != "failure" {
		return false
	}
	return true
}

// isLatestTag returns true when the image reference does not provide a tag (implicit latest) or explicitly uses 'latest'
func isLatestTag(image string) bool {
	if strings.Contains(image, "@") {
		// image pinned by digest, not 'latest'
		return false
	}
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon == -1 || lastColon < lastSlash {
		// no explicit tag => implicit latest
		return true
	}
	tag := image[lastColon+1:]
	return tag == "latest"
}

// Stop signals the daemon to stop and waits for active operations to complete.
// It is safe to call more than once.
func (d *Daemon) Stop(ctx context.Context) {
	// Mark stopping before cancelling so no new pass can be registered.
	d.stateMu.Lock()
	d.stopping = true
	cancel := d.cancel
	d.stateMu.Unlock()
	// Cancel background context to signal in-flight operations to stop
	if cancel != nil {
		cancel()
	}
	d.quitOnce.Do(func() { close(d.quit) })

	// Wait for active reconciliation passes to complete
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		logging.Get().Info().Msg("all active operations completed")
	case <-ctx.Done():
		logging.Get().Warn().Msg("shutdown timeout exceeded, some operations may be incomplete")
	}

	// Allow some time for pending notifications to finish (best-effort)
	if d.notifier != nil {
		notifyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.notifier.Wait(notifyCtx); err != nil {
			logging.Get().Warn().Err(err).Msg("timed out waiting for notifiers to finish")
		}
	}
}

// RunOnce runs a single reconciliation pass (public wrapper for tests / CLI)
func (d *Daemon) RunOnce() {
	d.once(context.Background())
}
