package docker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// withShortWaitForStop shrinks the waitForStop retry budget for tests.
func withShortWaitForStop(t *testing.T) {
	t.Helper()
	oldRetries, oldInterval := waitForStopRetries, waitForStopInterval
	waitForStopRetries, waitForStopInterval = 1, time.Millisecond
	t.Cleanup(func() {
		waitForStopRetries, waitForStopInterval = oldRetries, oldInterval
	})
}

// inspectForReplace returns a running container on the first check, a stopped
// one on the second (so waitForStop returns), then running again (so
// ReplaceContainer sees wasRunning == true).
func inspectForReplace() func(string) (containertypes.InspectResponse, error) {
	calls := 0
	return func(id string) (containertypes.InspectResponse, error) {
		calls++
		st := &containertypes.State{Running: true}
		if calls == 2 {
			st = &containertypes.State{Running: false}
		}
		return containertypes.InspectResponse{
			ID:              id,
			Name:            "/orig",
			HostConfig:      &containertypes.HostConfig{},
			State:           st,
			Config:          &containertypes.Config{},
			NetworkSettings: &containertypes.NetworkSettings{Networks: map[string]*network.EndpointSettings{}},
		}, nil
	}
}

func TestWaitForStopReturnsErrorWhenStillRunning(t *testing.T) {
	withShortWaitForStop(t)
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	err := s.waitForStop(context.Background(), "c1")
	if err == nil {
		t.Fatalf("expected error when container is still running after retries")
	}
	if !strings.Contains(err.Error(), "still running") {
		t.Fatalf("expected still-running error, got: %v", err)
	}
}

func TestWaitForStopReturnsNilWhenContainerGone(t *testing.T) {
	fake := &fakeDockerAPI{inspectFunc: func(string) (containertypes.InspectResponse, error) {
		return containertypes.InspectResponse{}, fmt.Errorf("not found")
	}}
	s := &sdkClient{cli: fake}
	if err := s.waitForStop(context.Background(), "c1"); err != nil {
		t.Fatalf("expected missing container to be treated as stopped, got: %v", err)
	}
}

func TestReplaceContainerRestoresOldOnCreateFailure(t *testing.T) {
	isolateState(t)
	withShortWaitForStop(t)
	fake := &fakeDockerAPI{
		createErr:   fmt.Errorf("create failed"),
		inspectFunc: inspectForReplace(),
	}
	s := &sdkClient{cli: fake}
	err := s.ReplaceContainer(context.Background(), testOldID, testNewImage)
	if err == nil {
		t.Fatalf("expected replace to fail when create fails")
	}
	if fake.renamed[testOldID] != "orig" {
		t.Fatalf("expected old container name restored, renamed=%v", fake.renamed)
	}
	if !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restarted, started=%v", fake.started)
	}
}

func TestReplaceContainerRenamesOldWithOldSuffix(t *testing.T) {
	isolateState(t)
	withShortWaitForStop(t)
	fake := &fakeDockerAPI{inspectFunc: inspectForReplace()}
	s := &sdkClient{cli: fake}
	if err := s.ReplaceContainer(context.Background(), testOldID, testNewImage); err != nil {
		t.Fatalf("ReplaceContainer: %v", err)
	}
	renamed := fake.renamed[testOldID]
	if !strings.HasPrefix(renamed, "orig-old-") {
		t.Fatalf("expected old container renamed with -old- suffix, got %q", renamed)
	}
}

func TestReplaceContainerRestoresOldOnStartFailure(t *testing.T) {
	isolateState(t)
	withShortWaitForStop(t)
	fake := &fakeDockerAPI{
		startErr:    map[string]error{"new-id": fmt.Errorf("start failed")},
		inspectFunc: inspectForReplace(),
	}
	s := &sdkClient{cli: fake}
	err := s.ReplaceContainer(context.Background(), testOldID, testNewImage)
	if err == nil {
		t.Fatalf("expected replace to fail when starting the replacement fails")
	}
	if !contains(fake.removed, "new-id") {
		t.Fatalf("expected failed replacement to be removed, removed=%v", fake.removed)
	}
	if fake.renamed[testOldID] != "orig" {
		t.Fatalf("expected old container name restored, renamed=%v", fake.renamed)
	}
	if !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restarted, started=%v", fake.started)
	}
}
