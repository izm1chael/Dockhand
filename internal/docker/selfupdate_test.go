package docker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/dockhand/dockhand/internal/state"
)

// fakeSelfUpdateContainer is one container in the in-memory Docker state used
// by selfUpdateFake.
type fakeSelfUpdateContainer struct {
	ID            string
	Name          string
	Image         string
	Running       bool
	Status        containertypes.ContainerState
	Created       time.Time
	Labels        map[string]string
	RestartPolicy containertypes.RestartPolicy
	Config        *containertypes.Config
	HostConfig    *containertypes.HostConfig
	Health        *containertypes.Health
}

type policyUpdate struct {
	containerID string
	policy      containertypes.RestartPolicy
}

// selfUpdateFake extends fakeDockerAPI with an in-memory container state so
// rename/create/start/stop/remove are visible to subsequent inspects, which is
// what makes resume-after-crash scenarios testable.
type selfUpdateFake struct {
	*fakeDockerAPI
	containers        map[string]*fakeSelfUpdateContainer
	events            []string
	policyUpdates     []policyUpdate
	nextID            int
	createdHostConfig *containertypes.HostConfig
	createdConfig     *containertypes.Config
}

func newSelfUpdateFake() *selfUpdateFake {
	return &selfUpdateFake{
		fakeDockerAPI: &fakeDockerAPI{},
		containers:    map[string]*fakeSelfUpdateContainer{},
	}
}

func (f *selfUpdateFake) add(c *fakeSelfUpdateContainer) *fakeSelfUpdateContainer {
	if c.Created.IsZero() {
		c.Created = time.Now()
	}
	if c.Status == "" {
		if c.Running {
			c.Status = "running"
		} else {
			c.Status = "exited"
		}
	}
	f.containers[c.ID] = c
	return c
}

func (f *selfUpdateFake) find(ref string) *fakeSelfUpdateContainer {
	ref = strings.TrimPrefix(ref, "/")
	if c, ok := f.containers[ref]; ok {
		return c
	}
	for _, c := range f.containers {
		if c.Name == ref {
			return c
		}
	}
	return nil
}

func (f *selfUpdateFake) ContainerInspect(ctx context.Context, containerID string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerInspectResult{}, err
	}
	c := f.find(containerID)
	if c == nil {
		return client.ContainerInspectResult{}, fmt.Errorf("container %s not found: %w", containerID, cerrdefs.ErrNotFound)
	}
	cfg := c.Config
	if cfg == nil {
		cfg = &containertypes.Config{Image: c.Image, Labels: c.Labels}
	}
	host := c.HostConfig
	if host == nil {
		host = &containertypes.HostConfig{RestartPolicy: c.RestartPolicy}
	}
	st := &containertypes.State{Running: c.Running, Status: c.Status, Health: c.Health}
	if c.Running {
		// A running container is assumed to have been up long enough for the
		// stabilization window, unless a test overrides the health status.
		st.StartedAt = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	}
	return client.ContainerInspectResult{Container: containertypes.InspectResponse{
		ID:              c.ID,
		Name:            "/" + c.Name,
		Created:         c.Created.Format(time.RFC3339Nano),
		State:           st,
		Config:          cfg,
		HostConfig:      host,
		NetworkSettings: &containertypes.NetworkSettings{Networks: map[string]*network.EndpointSettings{}},
	}}, nil
}

func (f *selfUpdateFake) ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerCreateResult{}, err
	}
	if f.createErr != nil {
		return client.ContainerCreateResult{}, f.createErr
	}
	f.nextID++
	id := "new-id"
	if f.nextID > 1 {
		id = fmt.Sprintf("new-id-%d", f.nextID)
	}
	f.createdName = options.Name
	f.createdID = id
	if options.HostConfig != nil {
		hc := *options.HostConfig
		f.createdHostConfig = &hc
	} else {
		f.createdHostConfig = nil
	}
	if options.Config != nil {
		cfg := *options.Config
		f.createdConfig = &cfg
	} else {
		f.createdConfig = nil
	}
	c := &fakeSelfUpdateContainer{
		ID:            id,
		Name:          strings.TrimPrefix(options.Name, "/"),
		Running:       false,
		Status:        "created",
		Created:       time.Now(),
		Config:        options.Config,
		HostConfig:    options.HostConfig,
		RestartPolicy: options.HostConfig.RestartPolicy,
	}
	if options.Config != nil {
		c.Labels = options.Config.Labels
		c.Image = options.Config.Image
	}
	f.containers[id] = c
	f.events = append(f.events, "create:"+id)
	return client.ContainerCreateResult{ID: id}, nil
}

func (f *selfUpdateFake) ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerStartResult{}, err
	}
	if err := f.startErr[containerID]; err != nil {
		return client.ContainerStartResult{}, err
	}
	c := f.find(containerID)
	if c == nil {
		return client.ContainerStartResult{}, fmt.Errorf("container %s not found: %w", containerID, cerrdefs.ErrNotFound)
	}
	c.Running = true
	c.Status = "running"
	f.started = append(f.started, containerID)
	f.events = append(f.events, "start:"+containerID)
	return client.ContainerStartResult{}, nil
}

func (f *selfUpdateFake) ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerStopResult{}, err
	}
	if err := f.stopErr[containerID]; err != nil {
		return client.ContainerStopResult{}, err
	}
	c := f.find(containerID)
	if c == nil {
		return client.ContainerStopResult{}, fmt.Errorf("container %s not found: %w", containerID, cerrdefs.ErrNotFound)
	}
	c.Running = false
	c.Status = "exited"
	f.stopped = append(f.stopped, containerID)
	f.events = append(f.events, "stop:"+containerID)
	return client.ContainerStopResult{}, nil
}

func (f *selfUpdateFake) ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerRemoveResult{}, err
	}
	f.removed = append(f.removed, containerID)
	if err := f.removeErr[containerID]; err != nil {
		return client.ContainerRemoveResult{}, err
	}
	if c := f.find(containerID); c != nil {
		delete(f.containers, c.ID)
	}
	f.events = append(f.events, "remove:"+containerID)
	return client.ContainerRemoveResult{}, nil
}

func (f *selfUpdateFake) ContainerRename(ctx context.Context, containerID string, options client.ContainerRenameOptions) (client.ContainerRenameResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerRenameResult{}, err
	}
	if err := f.renameErr[containerID]; err != nil {
		return client.ContainerRenameResult{}, err
	}
	c := f.find(containerID)
	if c == nil {
		return client.ContainerRenameResult{}, fmt.Errorf("container %s not found: %w", containerID, cerrdefs.ErrNotFound)
	}
	c.Name = options.NewName
	if f.renamed == nil {
		f.renamed = map[string]string{}
	}
	f.renamed[containerID] = options.NewName
	f.events = append(f.events, "rename:"+containerID+":"+options.NewName)
	return client.ContainerRenameResult{}, nil
}

func (f *selfUpdateFake) ContainerUpdate(ctx context.Context, containerID string, options client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerUpdateResult{}, err
	}
	if options.RestartPolicy != nil {
		f.restartPolicies = append(f.restartPolicies, containerID+":"+string(options.RestartPolicy.Name))
		f.policyUpdates = append(f.policyUpdates, policyUpdate{containerID: containerID, policy: *options.RestartPolicy})
		f.events = append(f.events, "update:"+containerID+":"+string(options.RestartPolicy.Name))
		if c := f.find(containerID); c != nil {
			c.RestartPolicy = *options.RestartPolicy
			if c.HostConfig != nil {
				c.HostConfig.RestartPolicy = *options.RestartPolicy
			}
		}
	}
	return client.ContainerUpdateResult{}, nil
}

// selfUpdateSpec builds a spec whose verifier records the verify event and
// returns verifyErr.
func selfUpdateSpec(f *selfUpdateFake, verifyErr error) SelfUpdateSpec {
	return SelfUpdateSpec{
		TargetID:   "old-id",
		TargetName: "dockhand",
		Image:      "dockhand:new",
		Verify:     RecreateOptions{VerifyTimeout: time.Second, VerifyInterval: time.Millisecond},
		VerifyFn: func(_ context.Context, newID string) error {
			f.events = append(f.events, "verify:"+newID)
			return verifyErr
		},
	}
}

func assertEvents(t *testing.T, got []string, wantPrefixes ...string) {
	t.Helper()
	if len(got) != len(wantPrefixes) {
		t.Fatalf("events = %v, want %d events %v", got, len(wantPrefixes), wantPrefixes)
	}
	for i, want := range wantPrefixes {
		if !strings.HasPrefix(got[i], want) {
			t.Fatalf("event %d = %q, want prefix %q (all events: %v)", i, got[i], want, got)
		}
	}
}

func assertNoEventPrefix(t *testing.T, events []string, prefix string) {
	t.Helper()
	for _, e := range events {
		if strings.HasPrefix(e, prefix) {
			t.Fatalf("unexpected event %q with prefix %q (all events: %v)", e, prefix, events)
		}
	}
}

func TestWorkerName(t *testing.T) {
	if got := WorkerName("0123456789abcdef0123"); got != "dockhand-updater-0123456789ab" {
		t.Fatalf("WorkerName = %q", got)
	}
	if got := WorkerName("short"); got != "dockhand-updater-short" {
		t.Fatalf("WorkerName(short) = %q", got)
	}
}

func TestRunSelfUpdateHappyPath(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand", Running: true,
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped},
	})
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err != nil {
		t.Fatalf("RunSelfUpdate: %v", err)
	}
	if res.Action != SelfUpdateCommitted || res.OldID != "old-id" || res.NewID != "new-id" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if f.createdHostConfig == nil {
		t.Fatal("expected a replacement to be created")
	}
	if got := f.createdHostConfig.RestartPolicy.Name; got != containertypes.RestartPolicyDisabled {
		t.Fatalf("replacement must be created with restart policy no, got %q", got)
	}
	if f.createdHostConfig.AutoRemove {
		t.Fatal("replacement must not be auto-removed")
	}
	assertEvents(t, f.events,
		"stop:old-id",
		"rename:old-id:dockhand-old-",
		"create:new-id",
		"start:new-id",
		"verify:new-id",
		"update:new-id:unless-stopped",
		"remove:old-id",
	)
	if f.find("old-id") != nil {
		t.Fatal("old container should be removed after commit")
	}
	if c := f.find("new-id"); c == nil || !c.Running || c.Name != "dockhand" {
		t.Fatalf("expected running replacement named dockhand, got %+v", c)
	}
	assertNoRenameRecords(t)
}

func TestRunSelfUpdateDefaultVerifier(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{ID: "old-id", Name: "dockhand", Running: true})
	s := &sdkClient{cli: f}
	spec := SelfUpdateSpec{
		TargetID: "old-id", TargetName: "dockhand", Image: "dockhand:new",
		Verify: RecreateOptions{VerifyTimeout: time.Second, VerifyInterval: time.Millisecond},
	}
	res, err := s.RunSelfUpdate(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunSelfUpdate with built-in verifier: %v", err)
	}
	if res.Action != SelfUpdateCommitted {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunSelfUpdateResumeAfterRenameWithoutReplacement(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand-old-123", Running: false, Status: "exited",
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped},
	})
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err != nil {
		t.Fatalf("RunSelfUpdate: %v", err)
	}
	if res.Action != SelfUpdateCommitted {
		t.Fatalf("unexpected result: %+v", res)
	}
	assertNoEventPrefix(t, f.events, "stop:")
	assertNoEventPrefix(t, f.events, "rename:")
	if f.createdName != "dockhand" {
		t.Fatalf("expected replacement under target name, got %q", f.createdName)
	}
}

func TestRunSelfUpdateResumeAfterCreateBeforeStart(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{ID: "old-id", Name: "dockhand-old-123", Running: false, Status: "exited"})
	f.add(&fakeSelfUpdateContainer{
		ID: "new-id", Name: "dockhand", Running: false, Status: "created",
		Labels:        map[string]string{updateTxnLabel: WorkerName("old-id")},
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled},
	})
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err != nil {
		t.Fatalf("RunSelfUpdate: %v", err)
	}
	if res.Action != SelfUpdateCommitted {
		t.Fatalf("unexpected result: %+v", res)
	}
	assertNoEventPrefix(t, f.events, "create:")
	if !contains(f.started, "new-id") {
		t.Fatalf("expected existing replacement to be started, started=%v", f.started)
	}
	if f.find("old-id") != nil {
		t.Fatal("old container should be removed after commit")
	}
}

func TestRunSelfUpdateResumeAfterStartBeforeCommit(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand-old-123", Running: false, Status: "exited",
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyAlways},
	})
	f.add(&fakeSelfUpdateContainer{
		ID: "new-id", Name: "dockhand", Running: true,
		Labels:        map[string]string{updateTxnLabel: WorkerName("old-id")},
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled},
	})
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err != nil {
		t.Fatalf("RunSelfUpdate: %v", err)
	}
	if res.Action != SelfUpdateCommitted {
		t.Fatalf("unexpected result: %+v", res)
	}
	assertNoEventPrefix(t, f.events, "create:")
	assertNoEventPrefix(t, f.events, "start:")
	if !contains(f.restartPolicies, "new-id:always") {
		t.Fatalf("expected restart policy to be restored on commit, got %v", f.restartPolicies)
	}
	if f.find("old-id") != nil {
		t.Fatal("old container should be removed after commit")
	}
}

func TestRunSelfUpdateStartFailureRollsBack(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand", Running: true,
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped},
	})
	f.startErr = map[string]error{"new-id": fmt.Errorf("start boom")}
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err == nil {
		t.Fatal("expected start failure")
	}
	if res.Action != SelfUpdateRolledBack {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(err.Error(), "start boom") {
		t.Fatalf("expected start error, got %v", err)
	}
	old := f.find("old-id")
	if old == nil || old.Name != "dockhand" || !old.Running {
		t.Fatalf("expected old container restored and running, got %+v", old)
	}
	if f.find("new-id") != nil {
		t.Fatal("failed replacement should be removed")
	}
	if !contains(f.restartPolicies, "old-id:unless-stopped") {
		t.Fatalf("expected old restart policy restored, got %v", f.restartPolicies)
	}
	assertNoRenameRecords(t)
}

func TestRunSelfUpdateVerifyFailureRollsBack(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand", Running: true,
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyAlways},
	})
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, fmt.Errorf("unhealthy")))
	if err == nil {
		t.Fatal("expected verification failure")
	}
	if res.Action != SelfUpdateRolledBack {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(err.Error(), "unhealthy") {
		t.Fatalf("expected verification error, got %v", err)
	}
	old := f.find("old-id")
	if old == nil || old.Name != "dockhand" || !old.Running {
		t.Fatalf("expected old container restored and running, got %+v", old)
	}
	if f.find("new-id") != nil {
		t.Fatal("unverified replacement should be removed")
	}
	assertNoRenameRecords(t)
}

func TestRunSelfUpdateBothMissingIsLost(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err == nil {
		t.Fatal("expected an error when both containers are missing")
	}
	if res.Action != SelfUpdateLost {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunSelfUpdateAlreadyCommittedDisarmsOnly(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "new-id", Name: "dockhand", Running: true,
		Labels: map[string]string{updateTxnLabel: WorkerName("old-id")},
	})
	if err := state.AddRenameRecord(state.RenameRecord{
		ContainerID: "old-id", TmpName: "dockhand-old-123", OrigName: "dockhand", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("AddRenameRecord: %v", err)
	}
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err != nil {
		t.Fatalf("RunSelfUpdate: %v", err)
	}
	if res.Action != SelfUpdateAlreadyDone {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(f.events) != 0 {
		t.Fatalf("already committed transaction must only disarm state, got events %v", f.events)
	}
	assertNoRenameRecords(t)
}

func TestRunSelfUpdateForeignTransactionUntouched(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{ID: "old-id", Name: "dockhand-old-123", Running: false, Status: "exited"})
	f.add(&fakeSelfUpdateContainer{
		ID: "new-id", Name: "dockhand", Running: true,
		Labels: map[string]string{updateTxnLabel: "dockhand-updater-someoneelse"},
	})
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err == nil {
		t.Fatal("expected a foreign replacement to be refused")
	}
	if !strings.Contains(err.Error(), "refusing to touch") {
		t.Fatalf("expected refusal error, got %v", err)
	}
	if res.Action != "" {
		t.Fatalf("foreign replacement must not produce an action, got %+v", res)
	}
	if len(f.events) != 0 {
		t.Fatalf("foreign transaction must not be touched, got events %v", f.events)
	}
	if c := f.find("old-id"); c == nil || c.Name != "dockhand-old-123" {
		t.Fatalf("old container must be left untouched, got %+v", c)
	}
	if f.find("new-id") == nil {
		t.Fatal("foreign container must not be removed")
	}
}

func TestRunSelfUpdateRestoresRestartPolicy(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand", Running: true,
		RestartPolicy: containertypes.RestartPolicy{
			Name:              containertypes.RestartPolicyOnFailure,
			MaximumRetryCount: 3,
		},
	})
	s := &sdkClient{cli: f}

	if _, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil)); err != nil {
		t.Fatalf("RunSelfUpdate: %v", err)
	}
	if got := f.createdHostConfig.RestartPolicy.Name; got != containertypes.RestartPolicyDisabled {
		t.Fatalf("replacement created with policy %q, want no", got)
	}
	if len(f.policyUpdates) != 1 {
		t.Fatalf("expected exactly one policy update, got %+v", f.policyUpdates)
	}
	got := f.policyUpdates[0]
	if got.containerID != "new-id" || got.policy.Name != containertypes.RestartPolicyOnFailure || got.policy.MaximumRetryCount != 3 {
		t.Fatalf("unexpected policy restore: %+v", got)
	}
}

func TestRunSelfUpdateExpiredTransactionRollsBack(t *testing.T) {
	isolateState(t)
	f := newSelfUpdateFake()
	f.add(&fakeSelfUpdateContainer{
		ID: "old-id", Name: "dockhand-old-123", Running: false, Status: "exited",
		RestartPolicy: containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped},
	})
	if err := state.AddRenameRecord(state.RenameRecord{
		ContainerID: "old-id", TmpName: "dockhand-old-123", OrigName: "dockhand",
		Timestamp: time.Now().Add(-time.Hour),
	}); err != nil {
		t.Fatalf("AddRenameRecord: %v", err)
	}
	s := &sdkClient{cli: f}

	res, err := s.RunSelfUpdate(context.Background(), selfUpdateSpec(f, nil))
	if err == nil {
		t.Fatal("expected an expired transaction to fail")
	}
	if res.Action != SelfUpdateRolledBack {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(err.Error(), "maximum age") {
		t.Fatalf("expected maximum-age error, got %v", err)
	}
	assertNoEventPrefix(t, f.events, "create:")
	if c := f.find("old-id"); c == nil || c.Name != "dockhand" || !c.Running {
		t.Fatalf("expected old container restored and running, got %+v", c)
	}
}

func TestSpawnWorkerLegacyOptionsKeepAutoRemove(t *testing.T) {
	f := newSelfUpdateFake()
	s := &sdkClient{cli: f}
	if _, err := s.SpawnWorker(context.Background(), "img", []string{"run"}, WorkerOptions{Name: "worker"}); err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	if f.createdHostConfig == nil || !f.createdHostConfig.AutoRemove {
		t.Fatalf("legacy zero options must keep auto-remove, got %+v", f.createdHostConfig)
	}
	if got := f.createdHostConfig.RestartPolicy.Name; got != "" {
		t.Fatalf("legacy zero options must not set a restart policy, got %q", got)
	}
}

func TestSpawnWorkerDurableOptions(t *testing.T) {
	f := newSelfUpdateFake()
	s := &sdkClient{cli: f}
	opts := WorkerOptions{Name: "worker", RestartPolicy: "unless-stopped", AutoRemove: false}
	if _, err := s.SpawnWorker(context.Background(), "img", []string{"run"}, opts); err != nil {
		t.Fatalf("SpawnWorker: %v", err)
	}
	if f.createdHostConfig == nil {
		t.Fatal("expected a worker to be created")
	}
	if f.createdHostConfig.AutoRemove {
		t.Fatal("durable worker must not auto-remove")
	}
	if got := f.createdHostConfig.RestartPolicy.Name; got != containertypes.RestartPolicyUnlessStopped {
		t.Fatalf("durable worker restart policy = %q, want unless-stopped", got)
	}
}

func assertNoRenameRecords(t *testing.T) {
	t.Helper()
	records, err := state.GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("expected no rename records, got %v", records)
	}
}
