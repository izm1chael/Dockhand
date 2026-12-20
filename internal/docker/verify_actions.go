package docker

import (
	"context"
	"fmt"
	"strings"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
	"github.com/dockhand/dockhand/internal/state"
)

// rollbackWithFreshContext runs a rollback on a context that is independent of
// the (possibly expired) verification context.
func (s *sdkClient) rollbackWithFreshContext(ctx context.Context, newID string, insp containertypes.InspectResponse, origName string) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	return s.rollbackRestore(rollbackCtx, newID, insp, origName)
}

// rollbackOnInspectFailure handles inspect failures by cleaning up and returning an error
func (s *sdkClient) rollbackOnInspectFailure(ctx context.Context, newID string, insp containertypes.InspectResponse, origName string, inspectErr error) error {
	logging.Get().Error().Err(inspectErr).Str("new", newID).Msg("inspect new container failed; rolling back")
	rbErr := s.rollbackWithFreshContext(ctx, newID, insp, origName)
	if rbErr != nil {
		return fmt.Errorf("inspect new container: %w (rollback: %v)", inspectErr, rbErr)
	}
	return fmt.Errorf("inspect new container: %w", inspectErr)
}

// runHealthcheckExec runs an exec-based healthcheck inside the new container and performs rollback on failure
func (s *sdkClient) runHealthcheckExec(ctx context.Context, newID string, cmd []string, deadline time.Time, insp containertypes.InspectResponse, origName string, interval time.Duration, retainOld bool) error {
	execResp, err := s.cli.ExecCreate(ctx, newID, client.ExecCreateOptions{Cmd: cmd})
	if err != nil {
		logging.Get().Error().Err(err).Msg("exec create failed; rolling back")
		return s.rollbackWithFreshContext(ctx, newID, insp, origName)
	}
	logging.Get().Info().Str("exec", execResp.ID).Msg("starting exec")
	if _, err := s.cli.ExecStart(ctx, execResp.ID, client.ExecStartOptions{}); err != nil {
		logging.Get().Error().Err(err).Msg("exec start failed; rolling back")
		return s.rollbackWithFreshContext(ctx, newID, insp, origName)
	}

	ok, err := s.waitForExecSuccess(ctx, execResp.ID, deadline, interval)
	if err != nil {
		logging.Get().Error().Err(err).Str("new", newID).Msg("exec healthcheck error; rolling back")
		return s.rollbackWithFreshContext(ctx, newID, insp, origName)
	}
	if ok {
		logging.Get().Info().Str("new", newID).Msg("healthcheck exec succeeded")
		// removeOldAndSuccess also clears the persisted rename record.
		return s.removeOldAndSuccess(ctx, insp.ID, retainOld)
	}
	logging.Get().Warn().Str("new", newID).Msg("healthcheck did not succeed within timeout; rolling back")
	return s.rollbackWithFreshContext(ctx, newID, insp, origName)
}

// waitForExecSuccess polls exec inspect until success, failure or deadline.
func (s *sdkClient) waitForExecSuccess(ctx context.Context, execID string, deadline time.Time, interval time.Duration) (bool, error) {
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false, fmt.Errorf("healthcheck canceled: %w", ctx.Err())
		}
		execInspect, err := s.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			logging.Get().Error().Err(err).Msg("exec inspect error")
			return false, err
		}
		// Running must be checked first: ExitCode is zero until the process exits.
		if execInspect.Running {
			select {
			case <-ctx.Done():
				return false, fmt.Errorf("healthcheck canceled: %w", ctx.Err())
			case <-time.After(interval):
			}
			continue
		}
		if execInspect.ExitCode == 0 {
			return true, nil
		}
		logging.Get().Warn().Int("exit_code", execInspect.ExitCode).Msg("healthcheck exec failed")
		return false, nil
	}
	return false, nil
}

// removeOldAndSuccess removes the old container and returns success. Removal
// failures are retried once; a persistent failure is logged at error level and
// recorded in metrics, but does not fail the update because the replacement is
// already healthy.
//
// When retain is set the old container is kept instead: it is already stopped
// and renamed to its "-old-" name, so it only has to be marked as a retained
// rollback point (recovery then leaves it alone). The rename record is kept so
// a rollback can find the original name even if the journal is lost.
func (s *sdkClient) removeOldAndSuccess(ctx context.Context, oldID string, retain bool) error {
	if retain {
		if err := state.SetRenameRecordRetainedByContainerID(oldID, true); err != nil {
			logging.Get().Warn().Err(err).Str("old", oldID).Msg("failed to mark old container as retained; keeping it anyway")
		}
		logging.Get().Info().Str("old", oldID).Msg("retaining old container as rollback point")
		return nil
	}
	removeOpts := client.ContainerRemoveOptions{Force: true}
	_, err := s.cli.ContainerRemove(ctx, oldID, removeOpts)
	if err != nil {
		logging.Get().Error().Err(err).Str("old", oldID).Msg("failed removing old container; retrying once")
		_, err = s.cli.ContainerRemove(ctx, oldID, removeOpts)
	}
	if err != nil {
		logging.Get().Error().Err(err).Str("old", oldID).Msg("failed removing old container after retry; cleanup incomplete")
		metrics.IncCleanupFailed()
		return nil
	}
	// Clean up persistent rename record if present
	if err := state.RemoveRenameRecordByContainerID(oldID); err != nil {
		// non-fatal: log and continue
		logging.Get().Warn().Err(err).Str("container", oldID).Msg("failed to remove rename record after successful cleanup")
	}
	return nil
}

// rollbackRestore performs rollback by removing the new container and
// restoring the old one. Every step is checked: if the old container cannot be
// renamed back it is NOT started (it would keep running under the temporary
// name), and the returned error reports that the rollback was incomplete.
func (s *sdkClient) rollbackRestore(ctx context.Context, newID string, insp containertypes.InspectResponse, origName string) error {
	logging.Get().Warn().Str("new", newID).Msg("verification failed; removing new and restoring old")
	var problems []string

	if _, err := s.cli.ContainerRemove(ctx, newID, client.ContainerRemoveOptions{Force: true}); err != nil {
		logging.Get().Error().Err(err).Str("new", newID).Msg("failed removing new container during rollback")
		problems = append(problems, fmt.Sprintf("remove new container %s: %v", newID, err))
	}

	renamed := false
	if _, err := s.cli.ContainerRename(ctx, insp.ID, client.ContainerRenameOptions{NewName: origName}); err != nil {
		logging.Get().Error().Err(err).Str("old", insp.ID).Msg("failed to restore old name during rollback")
		problems = append(problems, fmt.Sprintf("restore old name %q: %v", origName, err))
	} else {
		renamed = true
		if err := state.RemoveRenameRecordByContainerID(insp.ID); err != nil {
			logging.Get().Warn().Err(err).Str("container", insp.ID).Msg("failed to remove rename record during rollback")
		}
	}

	if renamed {
		if _, err := s.cli.ContainerStart(ctx, insp.ID, client.ContainerStartOptions{}); err != nil {
			logging.Get().Error().Err(err).Str("old", insp.ID).Msg("failed starting old container during rollback")
			problems = append(problems, fmt.Sprintf("restart old container %s: %v", insp.ID, err))
		}
	} else {
		problems = append(problems, "old container was not restarted because restoring its name failed")
	}

	metrics.IncRollback()
	if len(problems) > 0 {
		return fmt.Errorf("new container failed verification and rollback was incomplete: %s", strings.Join(problems, "; "))
	}
	return fmt.Errorf("new container failed verification; rolled back to old container")
}
