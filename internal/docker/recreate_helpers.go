package docker

import (
	"context"
	"fmt"
	"time"

	"github.com/moby/moby/client"

	"github.com/dockhand/dockhand/internal/logging"
)

// oldContainerStopSeconds is how long Docker gets to gracefully stop the old
// container before killing it.
const oldContainerStopSeconds = 10

// stopOldContainer gracefully stops the container being replaced. A
// non-positive timeout uses the package default.
func (s *sdkClient) stopOldContainer(ctx context.Context, id string, timeout time.Duration) error {
	seconds := oldContainerStopSeconds
	if timeout > 0 {
		seconds = int(timeout.Seconds())
		if seconds < 1 {
			seconds = 1
		}
	}
	logging.Get().Info().Str("container", id).Msg("stopping old container before starting replacement")
	if _, err := s.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &seconds}); err != nil {
		return fmt.Errorf("stop old container %s: %w", id, err)
	}
	return nil
}

// performRecreate handles the heavy lifting of recreating a container: rename old, prepare config, create, start and verify.
func (s *sdkClient) performRecreate(ctx context.Context, ctn Container, newImage string, opts RecreateOptions) error {
	inspectRes, err := s.cli.ContainerInspect(ctx, ctn.ID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container %s: %w", ctn.ID, err)
	}
	insp := inspectRes.Container

	// Rename old container to keep it around while we start the new one
	origName, tmpName, err := s.renameOldContainer(ctx, insp)
	if err != nil {
		return err
	}
	_ = tmpName // suppress unused

	// Prepare config for new container
	newCfg, hostCfg, netCfg := s.prepareNewContainerConfig(insp, newImage, opts.Labels)

	configs := containerConfigs{config: newCfg, host: hostCfg, net: netCfg}
	resp, err := s.createNewContainerWithRollback(ctx, configs, origName, insp)
	if err != nil {
		return err
	}

	swap := swapContext{newID: resp.ID, original: insp, origName: origName}

	// The old container must be stopped before the replacement starts:
	// otherwise host port bindings conflict and both instances would run
	// concurrently against the same volumes.
	if err := s.stopOldContainer(ctx, insp.ID, opts.StopTimeout); err != nil {
		return s.rollbackStartFailure(ctx, swap, err)
	}

	// Start new container
	if err := s.startNewContainer(ctx, swap); err != nil {
		return err
	}

	// Verify new container (this will remove old on success or roll back on failure)
	if err := s.verifyNewContainer(ctx, swap, opts); err != nil {
		return err
	}

	logging.Get().Info().Str("container", ctn.ID).Str("new_image", newImage).Msg("recreate completed")
	return nil
}
