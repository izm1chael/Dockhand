package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/daemon"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/history"
	"github.com/dockhand/dockhand/internal/logging"
)

// restartPolicyUpdater is an optional capability used to disarm the worker
// after it has reached a terminal outcome.
type restartPolicyUpdater interface {
	UpdateRestartPolicy(ctx context.Context, containerID, policy string) error
}

// findSelfContainer locates the worker container itself. Docker sets the
// hostname to the short container ID unless it was overridden; the explicit
// DOCKHAND_SELF_CONTAINER override covers custom hostnames.
func findSelfContainer(ctx context.Context, cli docker.Client) (docker.Container, bool) {
	list, err := cli.ListAllContainers(ctx)
	if err != nil {
		logging.Get().Warn().Err(err).Msg("failed to list containers to identify the worker container")
		return docker.Container{}, false
	}
	host, _ := os.Hostname()
	// The hostname is the worker's own short container ID and therefore wins
	// over an inherited override (which may name the daemon container).
	if host != "" {
		for _, c := range list {
			if c.ID == host || strings.HasPrefix(c.ID, host) {
				return c, true
			}
		}
	}
	override := strings.TrimPrefix(strings.TrimSpace(os.Getenv("DOCKHAND_SELF_CONTAINER")), "/")
	if override == "" {
		return docker.Container{}, false
	}
	for _, c := range list {
		if c.ID == override || strings.HasPrefix(c.ID, override) {
			return c, true
		}
		for _, n := range c.Names {
			if strings.TrimPrefix(n, "/") == override {
				return c, true
			}
		}
	}
	return docker.Container{}, false
}

// buildSelfUpdateSpec turns the worker labels into the transaction spec.
// Labels win over the legacy flags, which are kept for compatibility with
// workers created by older daemons.
func buildSelfUpdateSpec(labels map[string]string, targetFlag, imageFlag string, cfg *config.Config) (docker.SelfUpdateSpec, error) {
	target := strings.TrimSpace(labels[daemon.WorkerTargetLabel])
	if target == "" {
		target = strings.TrimSpace(targetFlag)
	}
	image := strings.TrimSpace(labels[daemon.WorkerImageLabel])
	if image == "" {
		image = strings.TrimSpace(imageFlag)
	}
	if target == "" {
		return docker.SelfUpdateSpec{}, fmt.Errorf("self-update worker requires a target container (label %s or --self-update-worker)", daemon.WorkerTargetLabel)
	}
	if image == "" {
		return docker.SelfUpdateSpec{}, fmt.Errorf("self-update worker requires a non-empty image (label %s or --self-update-image)", daemon.WorkerImageLabel)
	}
	spec := docker.SelfUpdateSpec{
		TargetID:   target,
		TargetName: strings.TrimPrefix(labels[daemon.WorkerTargetNameLabel], "/"),
		Image:      image,
		Created:    parseWorkerCreated(labels[daemon.WorkerCreatedLabel]),
	}
	if cfg != nil {
		spec.Verify = docker.RecreateOptions{
			VerifyTimeout:  cfg.VerifyTimeout,
			VerifyInterval: cfg.VerifyInterval,
			HealthcheckCmd: cfg.VerifyCommand,
		}
	}
	return spec, nil
}

// parseWorkerCreated accepts both RFC3339 timestamps (current workers) and
// Unix seconds (older/foreign workers). A malformed value means "unknown" so
// the engine derives the start time from Docker state instead.
func parseWorkerCreated(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(secs, 0)
	}
	logging.Get().Warn().Str("value", v).Msg("ignoring malformed worker created timestamp")
	return time.Time{}
}

// runWorker is the entry point used by main in --self-update-worker mode.
func runWorker(cfg *config.Config, target, image string) error {
	if _, err := logging.Init("", "info"); err != nil {
		return fmt.Errorf("failed to initialize logger: %w", err)
	}
	// Use the same sanitize-names and registry auth settings as the daemon,
	// whether they came from the config file or the environment.
	cli, err := docker.NewClientForHostWithRegistryAuth("", cfg.RegistryCredentials(), cfg.SanitizeNames)
	if err != nil {
		return fmt.Errorf("failed to create docker client: %w", err)
	}
	return runWorkerWithClient(context.Background(), cfg, cli, target, image)
}

// runWorkerWithClient executes one durable self-update transaction. It is
// separated from runWorker so tests can inject a fake Docker client.
func runWorkerWithClient(ctx context.Context, cfg *config.Config, cli docker.Client, targetFlag, imageFlag string) error {
	if cli == nil {
		return fmt.Errorf("self-update worker requires a docker client")
	}
	labels := map[string]string{}
	self, selfFound := findSelfContainer(ctx, cli)
	if selfFound {
		labels = self.Labels
	}
	spec, err := buildSelfUpdateSpec(labels, targetFlag, imageFlag, cfg)
	if err != nil {
		return err
	}
	updater, ok := cli.(docker.SelfUpdater)
	if !ok {
		return fmt.Errorf("docker client does not support durable self-update")
	}

	logging.Get().Info().
		Str("target", spec.TargetID).
		Str("target_name", spec.TargetName).
		Str("image", spec.Image).
		Msg("performing durable self-update")

	res, runErr := updater.RunSelfUpdate(ctx, spec)
	recordWorkerHistory(spec, res, runErr)
	notifyWorkerOutcome(ctx, cfg, spec, res, runErr)

	if terminalSelfUpdateAction(res.Action) {
		disarmWorker(ctx, cli, self)
	}

	switch res.Action {
	case docker.SelfUpdateCommitted, docker.SelfUpdateAlreadyDone:
		return nil
	case docker.SelfUpdateRolledBack, docker.SelfUpdateLost, docker.SelfUpdatePending:
		if runErr != nil {
			return runErr
		}
		return fmt.Errorf("self-update %s for %s", res.Action, spec.TargetID)
	default:
		if runErr != nil {
			return runErr
		}
		return fmt.Errorf("self-update finished without a terminal outcome: %q", res.Action)
	}
}

// terminalSelfUpdateAction reports whether the transaction will not be
// resumed automatically, so the worker may disarm its restart policy.
func terminalSelfUpdateAction(a docker.SelfUpdateAction) bool {
	switch a {
	case docker.SelfUpdateCommitted, docker.SelfUpdateAlreadyDone, docker.SelfUpdateRolledBack, docker.SelfUpdateLost:
		return true
	default:
		return false
	}
}

// disarmWorker removes the worker's restart policy so it is not started again
// after it exits. A pending transaction deliberately stays armed to retry.
func disarmWorker(ctx context.Context, cli docker.Client, self docker.Container) {
	updater, ok := cli.(restartPolicyUpdater)
	if !ok {
		logging.Get().Debug().Msg("docker client cannot update restart policies; worker restart policy left unchanged")
		return
	}
	selfID := self.ID
	if selfID == "" {
		if host, err := os.Hostname(); err == nil {
			selfID = host
		}
	}
	if selfID == "" {
		logging.Get().Warn().Msg("could not identify the worker container; restart policy left unchanged")
		return
	}
	if err := updater.UpdateRestartPolicy(ctx, selfID, "no"); err != nil {
		logging.Get().Warn().Err(err).Str("container", selfID).Msg("failed to disarm worker restart policy")
		return
	}
	logging.Get().Info().Str("container", selfID).Msg("worker restart policy disarmed")
}

// recordWorkerHistory appends the transaction outcome to the audit trail. Like
// every history write it is best-effort.
func recordWorkerHistory(spec docker.SelfUpdateSpec, res docker.SelfUpdateResult, updateErr error) {
	now := time.Now()
	rec := history.Record{
		Timestamp:     now.UTC(),
		ContainerID:   spec.TargetID,
		ContainerName: spec.TargetName,
		NewImage:      spec.Image,
		Result:        history.Success,
	}
	if !spec.Created.IsZero() {
		if ms := now.Sub(spec.Created).Milliseconds(); ms > 0 {
			rec.DurationMS = ms
		}
	}
	switch res.Action {
	case docker.SelfUpdateRolledBack:
		rec.Result = history.Rollback
	case docker.SelfUpdateLost, docker.SelfUpdatePending:
		rec.Result = history.Failure
	}
	if updateErr != nil {
		rec.Error = updateErr.Error()
		switch res.Action {
		case docker.SelfUpdateRolledBack:
			rec.Result = history.Rollback
		case "":
			rec.Result = history.Failure
		}
	}
	if err := history.Append(rec); err != nil {
		logging.Get().Warn().Err(err).Msg("failed to append self-update history (ignored)")
	}
}

// notifyWorkerOutcome reports the result through the configured notifiers.
func notifyWorkerOutcome(ctx context.Context, cfg *config.Config, spec docker.SelfUpdateSpec, res docker.SelfUpdateResult, updateErr error) {
	level := "success"
	title := "Self-update completed"
	message := fmt.Sprintf("target=%s new=%s old=%s", spec.TargetID, res.NewID, res.OldID)
	switch res.Action {
	case docker.SelfUpdateRolledBack:
		level = "failure"
		title = "Self-update rolled back"
	case docker.SelfUpdateLost:
		level = "failure"
		title = "Self-update lost"
	case docker.SelfUpdatePending:
		level = "failure"
		title = "Self-update pending"
	}
	if updateErr != nil {
		message += "\nerror=" + updateErr.Error()
	}
	daemon.NotifyOutcome(ctx, cfg, level, title, message)
}
