package docker

import (
	"context"
	"time"

	"github.com/moby/moby/client"
)

// RollbackRetainedLabel marks a container kept as a rollback point by the
// rollback retention policy. Docker labels are immutable after creation, so
// Dockhand normally identifies retained containers through its rollback
// journal and state records; the label is honored whenever it is present
// (for example on containers labeled by an operator).
const RollbackRetainedLabel = "dockhand.rollback.retained"

// ImageInfo describes one local image for cleanup decisions.
type ImageInfo struct {
	// ID is the content-addressable image ID.
	ID string
	// RepoTags are the repository tags pointing at the image (may be empty
	// for dangling images).
	RepoTags []string
	// CreatedAt is when the image was built.
	CreatedAt time.Time
	// Containers is Docker's count of containers using the image, including
	// stopped ones. A negative value means the daemon did not compute it.
	Containers int64
}

// ImageLister is an optional capability a docker.Client may implement to
// enumerate local images. Image cleanup falls back to the historical
// "remove the replaced image" behavior when it is missing.
type ImageLister interface {
	ListImages(ctx context.Context) ([]ImageInfo, error)
}

// ListImages implements ImageLister on the SDK-backed client.
func (s *sdkClient) ListImages(ctx context.Context) ([]ImageInfo, error) {
	list, err := s.cli.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]ImageInfo, 0, len(list.Items))
	for _, img := range list.Items {
		out = append(out, ImageInfo{
			ID:         img.ID,
			RepoTags:   img.RepoTags,
			CreatedAt:  time.Unix(img.Created, 0),
			Containers: img.Containers,
		})
	}
	return out, nil
}

// StartContainer starts a stopped container. It is an optional capability
// used by rollback.
func (s *sdkClient) StartContainer(ctx context.Context, containerID string) error {
	_, err := s.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{})
	return err
}

// RemoveContainer force-removes a container. It is an optional capability
// used by rollback and retention pruning.
func (s *sdkClient) RemoveContainer(ctx context.Context, containerID string) error {
	_, err := s.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true})
	return err
}
