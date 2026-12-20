package daemon

import (
	"context"
	"strings"

	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
	"github.com/dockhand/dockhand/internal/retention"
)

// imageCleanupPolicy returns the configured image cleanup policy. An invalid
// value is treated as "none" so a reload with a typo never removes images.
func (d *Daemon) imageCleanupPolicy() retention.ImagePolicy {
	policy, err := d.Config().ImageCleanupPolicy()
	if err != nil {
		logging.Get().Error().Err(err).Msg("invalid image cleanup policy; no images will be removed")
		return retention.ImagePolicy{Mode: retention.ImageModeNone}
	}
	return policy
}

// cleanupImages applies the image cleanup policy after a successful update.
// oldImage is the image the replaced container ran, newImageID the image the
// replacement runs and targetImage the reference that was pulled. It never
// removes an image used by any container (running or stopped), the new image,
// or the daemon's own image.
func (d *Daemon) cleanupImages(ctx context.Context, cli docker.Client, oldImage, newImageID, targetImage string) {
	if oldImage == "" || oldImage == newImageID {
		return
	}
	policy := d.imageCleanupPolicy()
	if policy.Mode == retention.ImageModeNone {
		return
	}

	containers, err := cli.ListAllContainers(ctx)
	if err != nil {
		logging.Get().Warn().Err(err).Msg("cannot list containers for image cleanup; skipping")
		return
	}
	inUse := make(map[string]bool, len(containers))
	protect := map[string]bool{newImageID: true}
	self := strings.ToLower(d.processHostname())
	for _, c := range containers {
		if c.ImageID != "" {
			inUse[c.ImageID] = true
		}
		// The daemon's own container is protected even when the image is not
		// reported as in use (for example on a different host).
		if self != "" && strings.HasPrefix(strings.ToLower(c.ID), self) && c.ImageID != "" {
			protect[c.ImageID] = true
		}
	}

	lister, canList := cli.(docker.ImageLister)
	if !canList {
		// Legacy fallback for clients without image metadata: keep the
		// historical behavior of removing exactly the replaced image. With
		// rollback retention enabled the image may still be needed by the
		// retained container, so an in-use image is spared.
		if policy.Mode != retention.ImageModeOld {
			logging.Get().Warn().Str("mode", string(policy.Mode)).Msg("docker client cannot list images; image cleanup policy needs an image-capable client")
			return
		}
		if protect[oldImage] {
			return
		}
		if _, keepOld := d.rollbackPolicy(); keepOld && inUse[oldImage] {
			return
		}
		d.removeImage(ctx, cli, oldImage)
		return
	}

	images, err := lister.ListImages(ctx)
	if err != nil {
		logging.Get().Warn().Err(err).Msg("failed to list images for cleanup; skipping")
		return
	}
	now := d.now()
	repo := imageRepository(targetImage)
	candidates := make([]retention.ImageCandidate, 0, len(images))
	seen := make(map[string]bool, len(images))
	for _, img := range images {
		if img.ID == "" || seen[img.ID] {
			continue
		}
		include := img.ID == oldImage
		if policy.Mode != retention.ImageModeOld {
			include = include || imageInRepository(img.RepoTags, repo)
		}
		if !include {
			continue
		}
		seen[img.ID] = true
		candidates = append(candidates, retention.ImageCandidate{
			ID:        img.ID,
			CreatedAt: img.CreatedAt,
			InUse:     inUse[img.ID] || protect[img.ID] || img.Containers > 0,
		})
	}
	// The replaced image is always considered, even when the image list no
	// longer contains it (it then simply fails to remove).
	if !seen[oldImage] {
		candidates = append(candidates, retention.ImageCandidate{
			ID:    oldImage,
			InUse: inUse[oldImage] || protect[oldImage],
		})
	}

	for _, id := range retention.ImagesToRemove(policy, candidates, now) {
		// Re-check right before removal: a container may have appeared
		// between listing and removing.
		if inUse[id] || protect[id] {
			continue
		}
		d.removeImage(ctx, cli, id)
	}
}

// imageInRepository reports whether any tag points into repo.
func imageInRepository(tags []string, repo string) bool {
	for _, tag := range tags {
		if imageRepository(tag) == repo {
			return true
		}
	}
	return false
}

// removeImage removes one image and reports failures without failing the
// update.
func (d *Daemon) removeImage(ctx context.Context, cli docker.Client, imageID string) {
	if err := cli.RemoveImage(ctx, imageID); err != nil {
		logging.Get().Error().Err(err).Str("image", imageID).Msg("failed to remove image")
		d.notify(ctx, "warning", "Cleanup failed", imageID+": "+err.Error())
		metrics.IncCleanupFailed()
	}
}
