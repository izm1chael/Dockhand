package docker

import (
	"context"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockhand/dockhand/internal/logging"
)

// verifyProgress carries observations from one verification tick to the next.
type verifyProgress struct {
	// runningSince is the first time the new container was seen running when
	// Docker did not report a parseable StartedAt timestamp.
	runningSince time.Time
}

// evaluateNewContainerState inspects the container and returns (done, error).
// done == true indicates verification succeeded (old removed or success returned).
func (s *sdkClient) evaluateNewContainerState(ctx context.Context, newID string, insp containertypes.InspectResponse, origName string, opts RecreateOptions, deadline time.Time, progress *verifyProgress) (bool, error) {
	inspectRes, err := s.cli.ContainerInspect(ctx, newID, client.ContainerInspectOptions{})
	if err != nil {
		return false, s.rollbackOnInspectFailure(ctx, newID, insp, origName, err)
	}
	st := inspectRes.Container
	if st.State == nil {
		return false, nil
	}
	if !st.State.Running {
		progress.runningSince = time.Time{}
		return s.handleNotRunningState(ctx, st, newID, insp, origName)
	}
	return s.handleRunningState(ctx, st, newID, insp, origName, opts, deadline, progress)
}

// handleNotRunningState reacts to a container that is not running anymore.
// Exited/dead containers will never become healthy, so roll back immediately
// instead of waiting for the full verification timeout.
func (s *sdkClient) handleNotRunningState(ctx context.Context, st containertypes.InspectResponse, newID string, insp containertypes.InspectResponse, origName string) (bool, error) {
	switch st.State.Status {
	case "created", "restarting", "paused":
		// Transient states: give the container a chance until the deadline.
		logging.Get().
			Debug().
			Str("new", newID).
			Str("status", string(st.State.Status)).
			Msg("new container not running yet; continuing verification")
		return false, nil
	default:
		// exited/dead/removing (or an empty status on older API responses):
		// it will never become healthy, so roll back immediately instead of
		// waiting for the full verification timeout.
		logging.Get().
			Error().
			Str("new", newID).
			Str("status", string(st.State.Status)).
			Int("exit_code", st.State.ExitCode).
			Msg("new container stopped before becoming healthy; rolling back")
		return false, s.rollbackWithFreshContext(ctx, newID, insp, origName)
	}
}

// handleRunningState processes a running container's state and returns (done, error).
func (s *sdkClient) handleRunningState(ctx context.Context, st containertypes.InspectResponse, newID string, insp containertypes.InspectResponse, origName string, opts RecreateOptions, deadline time.Time, progress *verifyProgress) (bool, error) {
	// explicit exec-based healthcheck
	if len(opts.HealthcheckCmd) > 0 {
		if err := s.runHealthcheckExec(ctx, newID, opts.HealthcheckCmd, deadline, insp, origName, opts.VerifyInterval, opts.RetainOld); err != nil {
			return false, err
		}
		return true, nil
	}

	// Network-based healthcheck (HTTP/TCP) via labels
	if err := s.runNetworkHealthcheck(ctx, st, deadline, opts.VerifyInterval); err != nil {
		logging.Get().Warn().Err(err).Str("new", newID).Msg("network healthcheck failed; rolling back")
		return false, s.rollbackWithFreshContext(ctx, newID, insp, origName)
	}

	// Docker health status
	if st.State.Health != nil {
		switch st.State.Health.Status {
		case "healthy":
			if err := s.removeOldAndSuccess(ctx, insp.ID, opts.RetainOld); err != nil {
				return false, err
			}
			return true, nil
		case "unhealthy":
			logging.Get().
				Error().
				Str("new", newID).
				Msg("new container is unhealthy; rolling back")
			return false, s.rollbackWithFreshContext(ctx, newID, insp, origName)
		case "none", "":
			// No healthcheck configured after all: apply the stabilization window.
			return s.handleNoHealthcheck(ctx, st, insp, progress, opts.RetainOld)
		default:
			// "starting": keep polling until the deadline.
			return false, nil
		}
	}

	return s.handleNoHealthcheck(ctx, st, insp, progress, opts.RetainOld)
}

// handleNoHealthcheck requires the container to stay running for a grace
// period before declaring success. Without a healthcheck, a container that
// crashes shortly after start would otherwise be declared successful on the
// first tick.
func (s *sdkClient) handleNoHealthcheck(ctx context.Context, st containertypes.InspectResponse, insp containertypes.InspectResponse, progress *verifyProgress, retainOld bool) (bool, error) {
	started := parseContainerStartedAt(st.State.StartedAt)
	if started.IsZero() {
		if progress.runningSince.IsZero() {
			progress.runningSince = time.Now()
		}
		started = progress.runningSince
	}
	if elapsed := time.Since(started); elapsed < noHealthcheckGrace {
		logging.Get().
			Debug().
			Str("new", insp.ID).
			Dur("elapsed", elapsed).
			Dur("grace", noHealthcheckGrace).
			Msg("container is running; waiting for stabilization window")
		return false, nil
	}
	if err := s.removeOldAndSuccess(ctx, insp.ID, retainOld); err != nil {
		return false, err
	}
	return true, nil
}

// parseContainerStartedAt parses Docker's RFC3339Nano StartedAt timestamp.
func parseContainerStartedAt(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t
}
