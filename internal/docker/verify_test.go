package docker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func TestNormalizeVerifyOptionsDefaults(t *testing.T) {
	got := normalizeVerifyOptions(RecreateOptions{})
	if got.VerifyTimeout != defaultVerifyTimeout {
		t.Fatalf("expected default verify timeout %v, got %v", defaultVerifyTimeout, got.VerifyTimeout)
	}
	if got.VerifyInterval != defaultVerifyInterval {
		t.Fatalf("expected default verify interval %v, got %v", defaultVerifyInterval, got.VerifyInterval)
	}
	// Explicit values must be preserved.
	in := RecreateOptions{VerifyTimeout: time.Second, VerifyInterval: time.Millisecond}
	out := normalizeVerifyOptions(in)
	if out.VerifyTimeout != in.VerifyTimeout || out.VerifyInterval != in.VerifyInterval {
		t.Fatalf("expected explicit options preserved, got %+v", out)
	}
}

func TestVerifyTimeoutExtendedForHealthcheckStartPeriod(t *testing.T) {
	opts := normalizeVerifyOptions(RecreateOptions{VerifyTimeout: 10 * time.Second})
	cfg := &containertypes.Config{Healthcheck: &containertypes.HealthConfig{StartPeriod: 60 * time.Second}}
	got := extendForHealthcheckStartPeriod(opts, cfg)
	if got <= 60*time.Second {
		t.Fatalf("expected timeout beyond start period, got %v", got)
	}
	// No healthcheck / no start period: unchanged.
	if got := extendForHealthcheckStartPeriod(opts, &containertypes.Config{}); got != opts.VerifyTimeout {
		t.Fatalf("expected unchanged timeout without healthcheck, got %v", got)
	}
	if got := extendForHealthcheckStartPeriod(opts, nil); got != opts.VerifyTimeout {
		t.Fatalf("expected unchanged timeout without config, got %v", got)
	}
	// An already-long timeout is not shortened.
	long := opts
	long.VerifyTimeout = 5 * time.Minute
	if got := extendForHealthcheckStartPeriod(long, cfg); got != long.VerifyTimeout {
		t.Fatalf("expected long timeout preserved, got %v", got)
	}
}

func TestVerifyTimeoutRollsBackWithFreshContext(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectStates: map[string]*containertypes.State{
			"new-id": {Running: true, Health: &containertypes.Health{Status: "starting"}},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 200 * time.Millisecond, VerifyInterval: 50 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected verification timeout error")
	}
	if !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback error, got: %v", err)
	}
	// The rollback must run on a fresh context: rename/start would fail on the
	// expired verification context.
	if fake.renamed[testOldID] != "orig" {
		t.Fatalf("expected old container renamed back after timeout, renamed=%v", fake.renamed)
	}
	if !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restarted after timeout rollback, started=%v", fake.started)
	}
	if !contains(fake.removed, "new-id") {
		t.Fatalf("expected new container removed after timeout rollback, removed=%v", fake.removed)
	}
}

func TestVerifyExitedContainerRollsBackImmediately(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectStates: map[string]*containertypes.State{
			"new-id": {Running: false, Status: "exited", ExitCode: 1},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 2 * time.Second, VerifyInterval: 50 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected error for exited container")
	}
	if got := fake.inspectCount["new-id"]; got != 1 {
		t.Fatalf("expected exited container to roll back on first check, inspected %d times", got)
	}
	if fake.renamed[testOldID] != "orig" || !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restored, renamed=%v started=%v", fake.renamed, fake.started)
	}
}

func TestVerifyDeadContainerRollsBackImmediately(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectStates: map[string]*containertypes.State{
			"new-id": {Running: false, Status: "dead"},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 2 * time.Second, VerifyInterval: 50 * time.Millisecond}
	if err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts); err == nil {
		t.Fatalf("expected error for dead container")
	}
	if got := fake.inspectCount["new-id"]; got != 1 {
		t.Fatalf("expected dead container to roll back on first check, inspected %d times", got)
	}
}

func TestVerifyUnhealthyContainerRollsBackImmediately(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectStates: map[string]*containertypes.State{
			"new-id": {Running: true, Health: &containertypes.Health{Status: "unhealthy"}},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 2 * time.Second, VerifyInterval: 50 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected error for unhealthy container")
	}
	if got := fake.inspectCount["new-id"]; got != 1 {
		t.Fatalf("expected unhealthy container to roll back on first check, inspected %d times", got)
	}
}

func TestNoHealthcheckRequiresStabilization(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectStates: map[string]*containertypes.State{
			"new-id": {Running: true, StartedAt: time.Now().Format(time.RFC3339Nano)},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 300 * time.Millisecond, VerifyInterval: 50 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected no-healthcheck container to be rolled back when it cannot stabilize before the timeout")
	}
	if contains(fake.removed, testOldID) {
		t.Fatalf("old container must not be removed before the stabilization window elapsed, removed=%v", fake.removed)
	}
	if got := fake.inspectCount["new-id"]; got < 2 {
		t.Fatalf("expected repeated checks during stabilization, inspected %d times", got)
	}
}

func TestNoHealthcheckSucceedsAfterStabilization(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectStates: map[string]*containertypes.State{
			"new-id": {Running: true, StartedAt: time.Now().Add(-time.Minute).Format(time.RFC3339Nano)},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 2 * time.Second, VerifyInterval: 50 * time.Millisecond}
	if err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts); err != nil {
		t.Fatalf("expected stabilized container to succeed, got: %v", err)
	}
	if !contains(fake.removed, testOldID) {
		t.Fatalf("expected old container removed after stabilization, removed=%v", fake.removed)
	}
}

func TestExecHealthcheckRunningWithZeroExitIsNotSuccess(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		execInspects: map[string]client.ExecInspectResult{
			"exec1": {Running: true, ExitCode: 0},
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 300 * time.Millisecond, VerifyInterval: 50 * time.Millisecond, HealthcheckCmd: []string{"/bin/true"}}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected running exec with ExitCode 0 to NOT be treated as success")
	}
	if !contains(fake.removed, "new-id") {
		t.Fatalf("expected new container removed after rollback, removed=%v", fake.removed)
	}
}

func TestInspectFailureRollsBackOldContainer(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		inspectFunc: func(id string) (containertypes.InspectResponse, error) {
			if id == "new-id" {
				return containertypes.InspectResponse{}, fmt.Errorf("inspect boom")
			}
			return containertypes.InspectResponse{
				ID:         id,
				Name:       "/orig",
				HostConfig: &containertypes.HostConfig{},
				State:      &containertypes.State{Running: true},
				Config:     &containertypes.Config{},
			}, nil
		},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: time.Second, VerifyInterval: 20 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil || !strings.Contains(err.Error(), "inspect new container") {
		t.Fatalf("expected inspect error, got: %v", err)
	}
	if fake.renamed[testOldID] != "orig" || !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restored, renamed=%v started=%v", fake.renamed, fake.started)
	}
}

func TestRollbackRestoreDoesNotStartOldWhenRenameFails(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{renameErr: map[string]error{testOldID: fmt.Errorf("rename failed")}}
	s := &sdkClient{cli: fake}
	insp := containertypes.InspectResponse{ID: testOldID}
	err := s.rollbackRestore(context.Background(), "new-id", insp, "orig")
	if err == nil {
		t.Fatalf("expected rollback error")
	}
	if !strings.Contains(err.Error(), "rollback was incomplete") {
		t.Fatalf("expected incomplete-rollback error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "restore old name") {
		t.Fatalf("expected rename failure in error, got: %v", err)
	}
	if contains(fake.started, testOldID) {
		t.Fatalf("old container must not be started when rename back failed, started=%v", fake.started)
	}
	if !contains(fake.removed, "new-id") {
		t.Fatalf("expected new container removal to still be attempted, removed=%v", fake.removed)
	}
}

func TestRollbackRestoreReportsIncompleteOnRemoveFailure(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{removeErr: map[string]error{"new-id": fmt.Errorf("remove failed")}}
	s := &sdkClient{cli: fake}
	insp := containertypes.InspectResponse{ID: testOldID}
	err := s.rollbackRestore(context.Background(), "new-id", insp, "orig")
	if err == nil {
		t.Fatalf("expected rollback error")
	}
	if !strings.Contains(err.Error(), "rollback was incomplete") || !strings.Contains(err.Error(), "remove new container") {
		t.Fatalf("expected removal failure in incomplete-rollback error, got: %v", err)
	}
	// The old container can still be restored even if new removal failed.
	if !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restarted despite new removal failure, started=%v", fake.started)
	}
}

func TestRollbackRestoreSuccess(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	insp := containertypes.InspectResponse{ID: testOldID}
	err := s.rollbackRestore(context.Background(), "new-id", insp, "orig")
	if err == nil {
		t.Fatalf("expected verification failure error")
	}
	if !strings.Contains(err.Error(), "rolled back to old container") {
		t.Fatalf("expected successful-rollback error, got: %v", err)
	}
	if fake.renamed[testOldID] != "orig" || !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restored, renamed=%v started=%v", fake.renamed, fake.started)
	}
}
