package daemon

import (
	"context"
	"testing"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
)

func pinnedContainer(image, imageID string, labels map[string]string) docker.Container {
	if labels == nil {
		labels = map[string]string{}
	}
	return docker.Container{
		ID:      "pinned",
		Image:   image,
		ImageID: imageID,
		Labels:  labels,
		Names:   []string{"/pinned"},
	}
}

func TestDigestPinnedContainerIsStillManaged(t *testing.T) {
	var pulled []string
	fc := &fakeClient{
		pulledID:   testNewImage,
		containers: []docker.Container{pinnedContainer("nginx@sha256:aaa", testOldImage, nil)},
	}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		pulled = append(pulled, image)
		return testNewImage, "nginx@sha256:bbb", nil
	}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.ManageLatestOnly = true
	cfg.PinDigests = true
	d := New(cfg, []Host{{Name: "test", Client: fc}})

	d.RunOnce()

	if len(pulled) != 1 || pulled[0] != "nginx:latest" {
		t.Fatalf("expected the digest pin to resolve back to nginx:latest, got %v", pulled)
	}
	if fc.recreated != 1 {
		t.Fatalf("expected the pinned container to be updated, got %d recreates", fc.recreated)
	}
}

func TestDigestPinnedContainerUsesRecordedSourceTag(t *testing.T) {
	var pulled []string
	fc := &fakeClient{
		pulledID: testNewImage,
		containers: []docker.Container{
			pinnedContainer("nginx@sha256:aaa", testOldImage, map[string]string{sourceImageLabel: "nginx:1.25"}),
		},
	}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		pulled = append(pulled, image)
		return testNewImage, "nginx@sha256:bbb", nil
	}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.ManageLatestOnly = false
	cfg.PinDigests = true
	d := New(cfg, []Host{{Name: "test", Client: fc}})

	d.RunOnce()

	if len(pulled) != 1 || pulled[0] != "nginx:1.25" {
		t.Fatalf("expected the recorded source tag to be used, got %v", pulled)
	}
	if fc.recreated != 1 {
		t.Fatalf("expected the pinned container to be updated, got %d recreates", fc.recreated)
	}
}

func TestDigestPinnedContainerUnchangedIsNotRecreated(t *testing.T) {
	fc := &fakeClient{
		pulledID:   testOldImage,
		containers: []docker.Container{pinnedContainer("nginx@sha256:aaa", testOldImage, nil)},
	}
	fc.PullImageFunc = func(ctx context.Context, image string) (string, string, error) {
		return testOldImage, "nginx@sha256:aaa", nil
	}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.ManageLatestOnly = true
	cfg.PinDigests = true
	d := New(cfg, []Host{{Name: "test", Client: fc}})

	d.RunOnce()

	if fc.recreated != 0 {
		t.Fatalf("expected no recreate when the pinned digest is unchanged, got %d", fc.recreated)
	}
}

func TestImageRepository(t *testing.T) {
	tests := map[string]string{
		"nginx@sha256:abc":                        "nginx",
		"nginx:latest":                            "nginx",
		"localhost:5000/ns/app@sha256:abc":        "localhost:5000/ns/app",
		"ghcr.io/org/app:1.2":                     "ghcr.io/org/app",
		"registry.example.com:443/team/app:1.2.3": "registry.example.com:443/team/app",
	}
	for in, want := range tests {
		if got := imageRepository(in); got != want {
			t.Errorf("imageRepository(%q) = %q, want %q", in, got, want)
		}
	}
}
