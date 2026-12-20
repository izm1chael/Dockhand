package docker

import (
	"context"
	"fmt"
	"time"

	"github.com/moby/moby/client"
)

// waitForStop polls the container until it is no longer running or context
// cancels. If the container is still running after all retries it returns an
// error: proceeding would race the old container for ports, names and volumes.
func (s *sdkClient) waitForStop(ctx context.Context, targetID string) error {
	for i := 0; i < waitForStopRetries; i++ {
		if ctx.Err() != nil {
			return fmt.Errorf("context canceled while waiting for target to stop: %w", ctx.Err())
		}
		st, err := s.cli.ContainerInspect(ctx, targetID, client.ContainerInspectOptions{})
		if err != nil {
			// If inspect fails (container missing), assume stopped and continue
			return nil
		}
		if st.Container.State == nil || !st.Container.State.Running {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("context canceled while waiting for target to stop: %w", ctx.Err())
		case <-time.After(waitForStopInterval):
		}
	}
	// One last look: the container may have stopped while the last interval ran.
	st, err := s.cli.ContainerInspect(ctx, targetID, client.ContainerInspectOptions{})
	if err != nil {
		return nil
	}
	if st.Container.State == nil || !st.Container.State.Running {
		return nil
	}
	return fmt.Errorf("container %s is still running after %d checks; aborting instead of replacing it", targetID, waitForStopRetries)
}
