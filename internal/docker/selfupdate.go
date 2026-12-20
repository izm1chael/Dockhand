package docker

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
	"github.com/dockhand/dockhand/internal/state"
)

const (
	// updateTxnLabel marks a container created by a self-update transaction.
	// Its value is the name of the worker that owns the transaction, so a
	// replacement created by another transaction is never touched.
	updateTxnLabel = "dockhand.update.txn"
	// updateCreatedLabel records when a transaction started (Unix seconds).
	// It is used to bound retries when no rename record is available.
	updateCreatedLabel = "dockhand.update.created"

	// oldContainerInfix separates a container's original name from the
	// timestamp suffix used while it is kept around during a replacement.
	oldContainerInfix = "-old-"
)

// selfUpdateMaxAge bounds how long a self-update transaction may keep retrying
// before it is rolled back instead. It is a variable so tests can shorten it.
var selfUpdateMaxAge = 20 * time.Minute

// renamedOldSuffix matches the timestamp suffix Dockhand appends to the old
// container's name while a replacement is in flight.
var renamedOldSuffix = regexp.MustCompile(`-old-[0-9]+$`)

// selfUpdateMu serializes transactions inside one process; Docker's unique
// container names serialize them across processes.
var selfUpdateMu sync.Mutex

// SelfUpdateSpec describes one durable self-update transaction for the
// container that is currently running the daemon.
type SelfUpdateSpec struct {
	// TargetID is the ID of the container being replaced (the running daemon).
	TargetID string
	// TargetName is the name the replacement must end up with.
	TargetName string
	// Image is the new image for the replacement.
	Image string
	// Verify controls verification of the replacement (timeouts, healthcheck
	// command, extra labels, ...).
	Verify RecreateOptions
	// Labels are extra labels applied to the replacement.
	Labels map[string]string
	// Created is the time the transaction was originally started. When zero
	// it is derived from the Docker state (replacement label/creation time or
	// the persisted rename record).
	Created time.Time
	// VerifyFn overrides the built-in verification when set. It must return
	// nil once the replacement is healthy; the engine keeps the old container
	// until it does.
	VerifyFn func(ctx context.Context, newID string) error
}

// SelfUpdateAction is the outcome of one RunSelfUpdate invocation.
type SelfUpdateAction string

const (
	// SelfUpdateCommitted means the replacement is verified, owns the target
	// name and its restart policy, and the old container was removed.
	SelfUpdateCommitted SelfUpdateAction = "committed"
	// SelfUpdateRolledBack means the transaction failed and the old container
	// was restored (name, restart policy and running state).
	SelfUpdateRolledBack SelfUpdateAction = "rolledback"
	// SelfUpdateLost means neither the old container nor a replacement could
	// be found; there is nothing left to recover.
	SelfUpdateLost SelfUpdateAction = "lost"
	// SelfUpdateAlreadyDone means a previous run already committed: only the
	// remaining transaction state was disarmed.
	SelfUpdateAlreadyDone SelfUpdateAction = "already-done"
	// SelfUpdatePending means the replacement is verified but a retryable
	// step (for example restoring its restart policy) failed. The next run
	// resumes from the observed Docker state.
	SelfUpdatePending SelfUpdateAction = "pending"
)

// SelfUpdateResult reports which container IDs were involved and what the
// transaction engine decided to do.
type SelfUpdateResult struct {
	Action SelfUpdateAction
	OldID  string
	NewID  string
}

// SelfUpdater is an optional capability implemented by the SDK-backed client.
// Callers holding a Client can type-assert to it to run the durable
// self-update transaction.
type SelfUpdater interface {
	RunSelfUpdate(ctx context.Context, spec SelfUpdateSpec) (SelfUpdateResult, error)
}

var _ SelfUpdater = (*sdkClient)(nil)

// WorkerName returns the deterministic name of the worker container that
// handles the self-update of targetID. Determinism makes a second worker
// collide with the first instead of racing it.
func WorkerName(targetID string) string {
	short := targetID
	if len(short) > 12 {
		short = short[:12]
	}
	return "dockhand-updater-" + short
}

// selfUpdateObservation is the Docker state the state machine is derived from.
type selfUpdateObservation struct {
	targetName string
	origName   string

	old        *containertypes.InspectResponse
	oldName    string
	oldRunning bool
	oldRenamed bool

	replacement        *containertypes.InspectResponse
	replacementRunning bool
	replacementTxn     string
	foreign            bool

	startedAt time.Time
}

func (o *selfUpdateObservation) inProgress() bool {
	return o.oldRenamed || o.replacement != nil
}

func (o *selfUpdateObservation) expired(now time.Time) bool {
	return !o.startedAt.IsZero() && now.Sub(o.startedAt) > selfUpdateMaxAge
}

// RunSelfUpdate drives the durable self-update transaction. It is idempotent:
// every decision is derived from the observed Docker state, so a worker that
// is restarted (or a second worker for the same target) resumes the same
// transaction instead of starting a competing replacement.
func (s *sdkClient) RunSelfUpdate(ctx context.Context, spec SelfUpdateSpec) (SelfUpdateResult, error) {
	if spec.TargetID == "" {
		return SelfUpdateResult{}, fmt.Errorf("self-update: target container ID is required")
	}
	if spec.Image == "" {
		return SelfUpdateResult{}, fmt.Errorf("self-update: new image is required")
	}
	spec.TargetName = displayName(spec.TargetName)

	selfUpdateMu.Lock()
	defer selfUpdateMu.Unlock()

	obs, err := s.observeSelfUpdate(ctx, spec)
	if err != nil {
		return SelfUpdateResult{OldID: spec.TargetID}, err
	}
	if obs.foreign {
		return SelfUpdateResult{OldID: spec.TargetID, NewID: obs.replacement.ID},
			fmt.Errorf(
				"self-update: container %q already exists with %s=%q (want %q); refusing to touch it",
				obs.targetName, updateTxnLabel, obs.replacementTxn, WorkerName(spec.TargetID),
			)
	}
	if obs.inProgress() && obs.expired(time.Now()) {
		return s.expireSelfUpdate(ctx, spec, obs)
	}

	switch {
	case obs.old == nil && obs.replacement == nil:
		s.disarmSelfUpdateState(spec.TargetID)
		return SelfUpdateResult{Action: SelfUpdateLost, OldID: spec.TargetID},
			fmt.Errorf("self-update: target %s and any replacement are gone", spec.TargetID)
	case obs.old == nil:
		return s.resumeWithoutOld(ctx, spec, obs)
	default:
		return s.runSelfUpdateWithOld(ctx, spec, obs)
	}
}

// observeSelfUpdate inspects the target, the name owner and the persisted
// rename record to derive the current state of the transaction.
func (s *sdkClient) observeSelfUpdate(ctx context.Context, spec SelfUpdateSpec) (*selfUpdateObservation, error) {
	obs := &selfUpdateObservation{targetName: spec.TargetName}

	if res, err := s.cli.ContainerInspect(ctx, spec.TargetID, client.ContainerInspectOptions{}); err == nil {
		old := res.Container
		obs.old = &old
		obs.oldName = displayName(old.Name)
		obs.oldRunning = old.State != nil && old.State.Running
		obs.oldRenamed = isRenamedOldName(obs.oldName, obs.targetName)
		obs.origName = obs.oldName
		if obs.oldRenamed {
			obs.origName = originalNameFromOld(obs.oldName)
		}
		if obs.targetName == "" {
			obs.targetName = obs.origName
		}
	} else if !cerrdefs.IsNotFound(err) {
		return nil, fmt.Errorf("self-update: inspect target container %s: %w", spec.TargetID, err)
	}

	if obs.targetName != "" {
		res, err := s.cli.ContainerInspect(ctx, obs.targetName, client.ContainerInspectOptions{})
		switch {
		case err == nil:
			cand := res.Container
			if cand.ID != spec.TargetID {
				obs.replacement = &cand
				obs.replacementRunning = cand.State != nil && cand.State.Running
				obs.replacementTxn = containerLabels(&cand)[updateTxnLabel]
				obs.foreign = obs.replacementTxn != WorkerName(spec.TargetID)
			}
		case !cerrdefs.IsNotFound(err):
			return nil, fmt.Errorf("self-update: inspect container %q: %w", obs.targetName, err)
		}
	}

	obs.startedAt = selfUpdateStartedAt(spec, obs)
	return obs, nil
}

// selfUpdateStartedAt returns the best available transaction start time.
func selfUpdateStartedAt(spec SelfUpdateSpec, obs *selfUpdateObservation) time.Time {
	if !spec.Created.IsZero() {
		return spec.Created
	}
	if obs.replacement != nil {
		if t := parseCreatedLabel(containerLabels(obs.replacement)); !t.IsZero() {
			return t
		}
		if t, err := time.Parse(time.RFC3339Nano, obs.replacement.Created); err == nil {
			return t
		}
	}
	if obs.oldRenamed {
		return renameRecordTime(spec.TargetID, obs.oldName)
	}
	return time.Time{}
}

func parseCreatedLabel(labels map[string]string) time.Time {
	v := labels[updateCreatedLabel]
	if v == "" {
		return time.Time{}
	}
	secs, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// renameRecordTime returns the newest persisted rename timestamp for a
// container, optionally restricted to the temporary name.
func renameRecordTime(containerID, tmpName string) time.Time {
	records, err := state.GetAllRenameRecords()
	if err != nil {
		logging.Get().Warn().Err(err).Str("container", containerID).Msg("failed reading rename records")
		return time.Time{}
	}
	var newest time.Time
	for _, rec := range records {
		if rec.ContainerID != containerID {
			continue
		}
		if tmpName != "" && rec.TmpName != tmpName {
			continue
		}
		if rec.Timestamp.After(newest) {
			newest = rec.Timestamp
		}
	}
	return newest
}

// expireSelfUpdate rolls a transaction back once it is too old to keep
// retrying. A transaction whose old container is already gone can only be
// disarmed.
func (s *sdkClient) expireSelfUpdate(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation) (SelfUpdateResult, error) {
	reason := fmt.Errorf("self-update: transaction for %s exceeded maximum age %s", spec.TargetID, selfUpdateMaxAge)
	if obs.old != nil {
		return s.rollbackSelfUpdate(ctx, spec, obs, reason)
	}
	if obs.replacement != nil {
		s.disarmSelfUpdateState(spec.TargetID)
		return SelfUpdateResult{Action: SelfUpdateAlreadyDone, OldID: spec.TargetID, NewID: obs.replacement.ID}, nil
	}
	return SelfUpdateResult{Action: SelfUpdateLost, OldID: spec.TargetID}, reason
}

// resumeWithoutOld handles a transaction where the old container is already
// gone. When the replacement is running the update already committed and only
// the transaction state is disarmed; otherwise the replacement is started and
// verified once before declaring the transaction done.
func (s *sdkClient) resumeWithoutOld(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation) (SelfUpdateResult, error) {
	res := SelfUpdateResult{Action: SelfUpdateAlreadyDone, OldID: spec.TargetID, NewID: obs.replacement.ID}
	if obs.replacementRunning {
		s.disarmSelfUpdateState(spec.TargetID)
		return res, nil
	}
	if _, err := s.cli.ContainerStart(ctx, obs.replacement.ID, client.ContainerStartOptions{}); err != nil {
		return SelfUpdateResult{OldID: spec.TargetID, NewID: obs.replacement.ID},
			fmt.Errorf("self-update: start existing replacement %s: %w", obs.replacement.ID, err)
	}
	if err := s.verifySelfUpdateReplacement(ctx, spec, nil, obs.replacement.ID); err != nil {
		if _, rmErr := s.cli.ContainerRemove(context.WithoutCancel(ctx), obs.replacement.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !cerrdefs.IsNotFound(rmErr) {
			logging.Get().Warn().Err(rmErr).Str("new", obs.replacement.ID).Msg("failed removing unverified replacement")
		}
		s.disarmSelfUpdateState(spec.TargetID)
		return SelfUpdateResult{Action: SelfUpdateLost, OldID: spec.TargetID, NewID: obs.replacement.ID},
			fmt.Errorf("self-update: replacement %s failed verification and there is no old container to roll back to: %w", obs.replacement.ID, err)
	}
	s.disarmSelfUpdateState(spec.TargetID)
	return res, nil
}

// runSelfUpdateWithOld advances the transaction while the old container still
// exists: stop, rename, create, start, verify, commit (or roll back).
func (s *sdkClient) runSelfUpdateWithOld(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation) (SelfUpdateResult, error) {
	if obs.oldRunning {
		if err := s.stopOldContainer(ctx, spec.TargetID, spec.Verify.StopTimeout); err != nil {
			return s.rollbackSelfUpdate(ctx, spec, obs, fmt.Errorf("stop old container: %w", err))
		}
		obs.oldRunning = false
	}
	if !obs.oldRenamed {
		tmpName, err := s.renameSelfUpdateOld(ctx, spec, obs)
		if err != nil {
			return s.rollbackSelfUpdate(ctx, spec, obs, fmt.Errorf("rename old container: %w", err))
		}
		obs.oldRenamed = true
		obs.oldName = tmpName
	}
	if obs.replacement == nil {
		newID, err := s.createSelfUpdateReplacement(ctx, spec, obs)
		if err != nil {
			return s.rollbackSelfUpdate(ctx, spec, obs, err)
		}
		obs.replacement = &containertypes.InspectResponse{ID: newID, State: &containertypes.State{}}
		obs.replacementRunning = false
	}
	if !obs.replacementRunning {
		if _, err := s.cli.ContainerStart(ctx, obs.replacement.ID, client.ContainerStartOptions{}); err != nil {
			return s.rollbackSelfUpdate(ctx, spec, obs, fmt.Errorf("start replacement %s: %w", obs.replacement.ID, err))
		}
		obs.replacementRunning = true
	}
	if err := s.verifySelfUpdateReplacement(ctx, spec, obs.old, obs.replacement.ID); err != nil {
		return s.rollbackSelfUpdate(ctx, spec, obs, err)
	}
	return s.commitSelfUpdate(ctx, spec, obs)
}

// renameSelfUpdateOld renames the old container to the "-old-<unixnano>"
// convention understood by the daemon's recovery pass. The intent is recorded
// before the rename so a crash in between is still recoverable.
func (s *sdkClient) renameSelfUpdateOld(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation) (string, error) {
	origName := obs.origName
	if origName == "" {
		origName = obs.targetName
	}
	tmpName := fmt.Sprintf("%s%s%d", s.sanitizeName(origName), oldContainerInfix, time.Now().UnixNano())
	// Any record for this container belongs to an earlier, unfinished rename
	// attempt whose rename never happened (otherwise the name would match).
	if err := state.RemoveRenameRecordByContainerID(spec.TargetID); err != nil {
		logging.Get().Warn().Err(err).Str("container", spec.TargetID).Msg("failed to clear stale rename record")
	}
	rec := state.RenameRecord{
		ContainerID: spec.TargetID,
		TmpName:     tmpName,
		OrigName:    origName,
		Timestamp:   time.Now(),
	}
	if err := state.AddRenameRecord(rec); err != nil {
		// non-fatal: log and continue
		logging.Get().Warn().Err(err).Str("container", spec.TargetID).Msg("failed to persist rename record")
	}
	logging.Get().Info().Str("old", spec.TargetID).Str("new_name", tmpName).Msg("renaming old container for self-update")
	if _, err := s.cli.ContainerRename(ctx, spec.TargetID, client.ContainerRenameOptions{NewName: tmpName}); err != nil {
		if rmErr := state.RemoveRenameRecordByTmpName(tmpName); rmErr != nil {
			logging.Get().Warn().Err(rmErr).Str("container", spec.TargetID).Msg("failed to remove rename record after rename failure")
		}
		return "", err
	}
	return tmpName, nil
}

// createSelfUpdateReplacement creates the new container under the target name
// from the old container's cloned configuration. Its restart policy is forced
// to "no" until verification succeeds.
func (s *sdkClient) createSelfUpdateReplacement(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation) (string, error) {
	labels := make(map[string]string, len(spec.Verify.Labels)+len(spec.Labels)+2)
	for k, v := range spec.Verify.Labels {
		labels[k] = v
	}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	labels[updateTxnLabel] = WorkerName(spec.TargetID)
	created := spec.Created
	if created.IsZero() {
		created = time.Now()
	}
	labels[updateCreatedLabel] = strconv.FormatInt(created.Unix(), 10)

	newCfg, hostCfg, netCfg := s.prepareNewContainerConfig(*obs.old, spec.Image, labels)
	// Do not let a restart policy race the transaction: the recorded policy is
	// restored on the replacement only after verification.
	hostCfg.RestartPolicy = containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled}
	hostCfg.AutoRemove = false

	resp, err := s.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           newCfg,
		HostConfig:       hostCfg,
		NetworkingConfig: netCfg,
		Name:             obs.targetName,
	})
	if err != nil {
		return "", fmt.Errorf("create replacement %q: %w", obs.targetName, err)
	}
	logging.Get().Info().Str("new", resp.ID).Str("name", obs.targetName).Msg("created self-update replacement")
	return resp.ID, nil
}

// verifySelfUpdateReplacement runs the injected verifier or the built-in
// running/healthcheck/stabilization check. Unlike verifyNewContainer it never
// removes the old container; committing is the engine's job.
func (s *sdkClient) verifySelfUpdateReplacement(ctx context.Context, spec SelfUpdateSpec, old *containertypes.InspectResponse, newID string) error {
	if spec.VerifyFn != nil {
		if err := spec.VerifyFn(ctx, newID); err != nil {
			return fmt.Errorf("self-update: replacement %s failed verification: %w", newID, err)
		}
		return nil
	}
	opts := normalizeVerifyOptions(spec.Verify)
	if old != nil && old.Config != nil {
		opts.VerifyTimeout = extendForHealthcheckStartPeriod(opts, old.Config)
	}
	vctx, cancel := context.WithTimeout(ctx, opts.VerifyTimeout)
	defer cancel()
	deadline, _ := vctx.Deadline()
	ticker := time.NewTicker(opts.VerifyInterval)
	defer ticker.Stop()
	progress := &verifyProgress{}

	for {
		if err := waitForVerifyTick(vctx, ticker); err != nil {
			return fmt.Errorf("self-update: replacement %s was not verified within %s: %w", newID, opts.VerifyTimeout, err)
		}
		res, err := s.cli.ContainerInspect(vctx, newID, client.ContainerInspectOptions{})
		if err != nil {
			return fmt.Errorf("self-update: inspect replacement %s: %w", newID, err)
		}
		insp := res.Container
		if insp.State == nil {
			continue
		}
		if !insp.State.Running {
			switch insp.State.Status {
			case "created", "restarting", "paused":
				continue
			default:
				return fmt.Errorf("self-update: replacement %s is not running (status %q, exit code %d)", newID, insp.State.Status, insp.State.ExitCode)
			}
		}
		if len(opts.HealthcheckCmd) > 0 {
			return s.runSelfUpdateExecCheck(vctx, newID, opts, deadline)
		}
		if err := s.runNetworkHealthcheck(vctx, insp, deadline, opts.VerifyInterval); err != nil {
			return fmt.Errorf("self-update: replacement %s network healthcheck: %w", newID, err)
		}
		if insp.State.Health != nil {
			switch insp.State.Health.Status {
			case "healthy":
				return nil
			case "unhealthy":
				return fmt.Errorf("self-update: replacement %s is unhealthy", newID)
			case "starting":
				continue
			}
		}
		started := parseContainerStartedAt(insp.State.StartedAt)
		if started.IsZero() {
			if progress.runningSince.IsZero() {
				progress.runningSince = time.Now()
			}
			started = progress.runningSince
		}
		if time.Since(started) >= noHealthcheckGrace {
			return nil
		}
	}
}

// runSelfUpdateExecCheck runs an exec-based healthcheck without the rollback
// side effects of runHealthcheckExec.
func (s *sdkClient) runSelfUpdateExecCheck(ctx context.Context, newID string, opts RecreateOptions, deadline time.Time) error {
	execRes, err := s.cli.ExecCreate(ctx, newID, client.ExecCreateOptions{Cmd: opts.HealthcheckCmd})
	if err != nil {
		return fmt.Errorf("self-update: create healthcheck exec: %w", err)
	}
	if _, err := s.cli.ExecStart(ctx, execRes.ID, client.ExecStartOptions{}); err != nil {
		return fmt.Errorf("self-update: start healthcheck exec: %w", err)
	}
	ok, err := s.waitForExecSuccess(ctx, execRes.ID, deadline, opts.VerifyInterval)
	if err != nil {
		return fmt.Errorf("self-update: healthcheck exec: %w", err)
	}
	if !ok {
		return fmt.Errorf("self-update: healthcheck exec did not succeed before the deadline")
	}
	return nil
}

// commitSelfUpdate restores the original restart policy on the verified
// replacement, removes the old container and clears the rename record.
func (s *sdkClient) commitSelfUpdate(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation) (SelfUpdateResult, error) {
	res := SelfUpdateResult{Action: SelfUpdateCommitted, OldID: spec.TargetID, NewID: obs.replacement.ID}
	if err := s.applyRestartPolicy(ctx, obs.replacement.ID, restartPolicyOf(obs.old)); err != nil {
		// Leave everything in place: the next run observes a running,
		// verified replacement and retries the commit.
		return SelfUpdateResult{Action: SelfUpdatePending, OldID: spec.TargetID, NewID: obs.replacement.ID},
			fmt.Errorf("self-update: replacement %s is verified but its restart policy could not be restored: %w", obs.replacement.ID, err)
	}
	if _, err := s.cli.ContainerRemove(ctx, spec.TargetID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		logging.Get().Warn().Err(err).Str("old", spec.TargetID).Msg("self-update committed but removing the old container failed; recovery will clean it up")
		return res, nil
	}
	s.disarmSelfUpdateState(spec.TargetID)
	logging.Get().Info().Str("old", spec.TargetID).Str("new", obs.replacement.ID).Msg("self-update committed")
	return res, nil
}

// rollbackSelfUpdate undoes a failed transaction: remove the replacement,
// restore the old name, restart policy and running state.
func (s *sdkClient) rollbackSelfUpdate(ctx context.Context, spec SelfUpdateSpec, obs *selfUpdateObservation, cause error) (SelfUpdateResult, error) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()

	res := SelfUpdateResult{Action: SelfUpdateRolledBack, OldID: spec.TargetID}
	var problems []string

	if obs.replacement != nil {
		res.NewID = obs.replacement.ID
		if _, err := s.cli.ContainerRemove(rbCtx, obs.replacement.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			logging.Get().Error().Err(err).Str("new", obs.replacement.ID).Msg("failed removing replacement during rollback")
			problems = append(problems, fmt.Sprintf("remove replacement %s: %v", obs.replacement.ID, err))
		}
	}

	if obs.old == nil {
		s.disarmSelfUpdateState(spec.TargetID)
		return res, rollbackError(cause, problems)
	}

	origName := obs.origName
	if origName == "" {
		origName = obs.targetName
	}
	restored := true
	if obs.oldRenamed {
		if _, err := s.cli.ContainerRename(rbCtx, spec.TargetID, client.ContainerRenameOptions{NewName: origName}); err != nil {
			logging.Get().Error().Err(err).Str("old", spec.TargetID).Msg("failed restoring old container name during rollback")
			problems = append(problems, fmt.Sprintf("restore old name %q: %v", origName, err))
			restored = false
		} else {
			s.disarmSelfUpdateState(spec.TargetID)
		}
	} else {
		s.disarmSelfUpdateState(spec.TargetID)
	}
	if err := s.applyRestartPolicy(rbCtx, spec.TargetID, restartPolicyOf(obs.old)); err != nil {
		logging.Get().Error().Err(err).Str("old", spec.TargetID).Msg("failed restoring old restart policy during rollback")
		problems = append(problems, fmt.Sprintf("restore old restart policy: %v", err))
	}
	if !restored {
		metrics.IncRollback()
		problems = append(problems, "old container was not restarted because restoring its name failed")
		return res, rollbackError(cause, problems)
	}
	if _, err := s.cli.ContainerStart(rbCtx, spec.TargetID, client.ContainerStartOptions{}); err != nil {
		logging.Get().Error().Err(err).Str("old", spec.TargetID).Msg("failed starting old container during rollback")
		problems = append(problems, fmt.Sprintf("start old container %s: %v", spec.TargetID, err))
	}
	metrics.IncRollback()
	logging.Get().Info().Str("old", spec.TargetID).Msg("self-update rolled back")
	return res, rollbackError(cause, problems)
}

func rollbackError(cause error, problems []string) error {
	msg := fmt.Sprintf("self-update failed: %v", cause)
	if len(problems) > 0 {
		return fmt.Errorf("%s; rollback incomplete: %s", msg, strings.Join(problems, "; "))
	}
	return fmt.Errorf("%s; rolled back", msg)
}

// applyRestartPolicy updates a container's restart policy, defaulting an
// empty policy to "no".
func (s *sdkClient) applyRestartPolicy(ctx context.Context, containerID string, policy containertypes.RestartPolicy) error {
	if policy.Name == "" {
		policy.Name = containertypes.RestartPolicyDisabled
	}
	if _, err := s.cli.ContainerUpdate(ctx, containerID, client.ContainerUpdateOptions{RestartPolicy: &policy}); err != nil {
		return fmt.Errorf("update restart policy for %s: %w", containerID, err)
	}
	return nil
}

func restartPolicyOf(insp *containertypes.InspectResponse) containertypes.RestartPolicy {
	if insp == nil || insp.HostConfig == nil {
		return containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled}
	}
	return insp.HostConfig.RestartPolicy
}

// disarmSelfUpdateState removes persisted rename records for a container once
// the transaction no longer needs recovery help.
func (s *sdkClient) disarmSelfUpdateState(containerID string) {
	if err := state.RemoveRenameRecordByContainerID(containerID); err != nil {
		logging.Get().Warn().Err(err).Str("container", containerID).Msg("failed to clear self-update state record")
	}
}

func displayName(name string) string {
	return strings.TrimPrefix(name, "/")
}

func containerLabels(insp *containertypes.InspectResponse) map[string]string {
	if insp == nil || insp.Config == nil {
		return nil
	}
	return insp.Config.Labels
}

// isRenamedOldName reports whether name is an "-old-<timestamp>" alias of the
// target name.
func isRenamedOldName(name, targetName string) bool {
	if targetName != "" {
		return name != targetName && strings.HasPrefix(name, targetName+oldContainerInfix)
	}
	return renamedOldSuffix.MatchString(name)
}

func originalNameFromOld(name string) string {
	return renamedOldSuffix.ReplaceAllString(name, "")
}
