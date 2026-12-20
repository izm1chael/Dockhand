package docker

import (
	"context"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/state"
	imageapi "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

func TestListImages(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	fake := &fakeDockerAPI{images: []imageapi.Summary{
		{ID: "sha256:a", RepoTags: []string{"nginx:latest"}, Created: created.Unix(), Containers: 2},
		{ID: "sha256:b", RepoTags: []string{"<none>:<none>"}, Created: created.Add(-time.Hour).Unix(), Containers: -1},
	}}
	s := &sdkClient{cli: fake}

	images, err := s.ListImages(context.Background())
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	if len(images) != 2 {
		t.Fatalf("got %d images, want 2: %+v", len(images), images)
	}
	if images[0].ID != "sha256:a" || !images[0].CreatedAt.Equal(created) || images[0].Containers != 2 {
		t.Fatalf("image 0 mismatch: %+v", images[0])
	}
	if len(images[0].RepoTags) != 1 || images[0].RepoTags[0] != "nginx:latest" {
		t.Fatalf("image 0 tags mismatch: %+v", images[0])
	}
	if images[1].Containers != -1 {
		t.Fatalf("image 1 containers = %d, want -1", images[1].Containers)
	}
}

func TestRecreateRetainsOldContainer(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{execInspects: map[string]client.ExecInspectResult{"exec1": {ExitCode: 0, Running: false}}}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{
		VerifyTimeout:  5 * time.Second,
		VerifyInterval: 100 * time.Millisecond,
		HealthcheckCmd: []string{"/bin/true"},
		RetainOld:      true,
	}
	if err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts); err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if contains(fake.removed, testOldID) {
		t.Fatalf("old container was removed despite RetainOld: %v", fake.removed)
	}
	if !contains(fake.started, "new-id") {
		t.Fatalf("replacement was not started: %v", fake.started)
	}
	rec, found, err := state.GetRenameRecordByContainerID(testOldID)
	if err != nil {
		t.Fatalf("GetRenameRecordByContainerID: %v", err)
	}
	if !found || !rec.Retained {
		t.Fatalf("expected retained rename record for the old container, got %+v (found=%v)", rec, found)
	}
}

func TestStartAndRemoveContainer(t *testing.T) {
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	ctx := context.Background()
	if err := s.StartContainer(ctx, "cid"); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if !contains(fake.started, "cid") {
		t.Fatalf("container not started: %v", fake.started)
	}
	if err := s.RemoveContainer(ctx, "cid"); err != nil {
		t.Fatalf("RemoveContainer: %v", err)
	}
	if !contains(fake.removed, "cid") {
		t.Fatalf("container not removed: %v", fake.removed)
	}
}
