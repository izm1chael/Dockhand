package docker

import (
	"context"
	"fmt"
	"io"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/state"
	containertypes "github.com/moby/moby/api/types/container"
	imageapi "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const (
	testOldID    = "old-id"
	testNewImage = "new-image"
)

// isolateState points Dockhand's persistent rename records at a per-test
// temporary directory so tests never write into the repository.
func isolateState(t *testing.T) {
	t.Helper()
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
}

// fakeDockerAPI implements the subset of Docker client methods used by sdkClient.
type fakeDockerAPI struct {
	renamed         map[string]string
	createdName     string
	createdID       string
	started         []string
	stopped         []string
	restartPolicies []string
	events          []string
	removed         []string
	removedImages   []string
	images          []imageapi.Summary
	execInspects    map[string]client.ExecInspectResult
	list            []containertypes.Summary
	// inspectNames allows tests to specify the Name returned for a container ID.
	inspectNames map[string]string
	// inspectStates overrides the default (running) state per container ID.
	inspectStates map[string]*containertypes.State
	// inspectConfigs/inspectHostConfigs/inspectNetworkSettings/inspectMounts
	// override the defaults returned by ContainerInspect.
	inspectConfigs         map[string]*containertypes.Config
	inspectHostConfigs     map[string]*containertypes.HostConfig
	inspectNetworkSettings map[string]*containertypes.NetworkSettings
	inspectMounts          map[string][]containertypes.MountPoint
	// inspectFunc fully overrides ContainerInspect when set.
	inspectFunc func(containerID string) (containertypes.InspectResponse, error)
	// inspectCount records how often each container was inspected.
	inspectCount map[string]int

	imagePullBody string
	imagePullErr  error
	imageInspect  imageapi.InspectResponse
	// pulledRefs and pullAuths record every ImagePull call for auth tests.
	pulledRefs []string
	pullAuths  []string

	createErr     error
	startErr      map[string]error
	stopErr       map[string]error
	removeErr     map[string]error
	renameErr     map[string]error
	execCreateErr error
	execStartErr  error
}

// fakePullResponse implements client.ImagePullResponse for tests.
type fakePullResponse struct {
	io.Reader
}

func (fakePullResponse) Close() error { return nil }

func (fakePullResponse) JSONMessages(context.Context) iter.Seq2[jsonstream.Message, error] {
	return nil
}

func (fakePullResponse) Wait(context.Context) error { return nil }

func (f *fakeDockerAPI) ImagePull(ctx context.Context, refStr string, options client.ImagePullOptions) (client.ImagePullResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.pulledRefs = append(f.pulledRefs, refStr)
	f.pullAuths = append(f.pullAuths, options.RegistryAuth)
	if f.imagePullErr != nil {
		return nil, f.imagePullErr
	}
	return fakePullResponse{Reader: strings.NewReader(f.imagePullBody)}, nil
}

func (f *fakeDockerAPI) ImageInspect(ctx context.Context, image string, inspectOpts ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ImageInspectResult{}, err
	}
	if f.imageInspect.ID != "" || len(f.imageInspect.RepoDigests) > 0 {
		return client.ImageInspectResult{InspectResponse: f.imageInspect}, nil
	}
	return client.ImageInspectResult{InspectResponse: imageapi.InspectResponse{ID: "sha256:new"}}, nil
}

func (f *fakeDockerAPI) ContainerInspect(ctx context.Context, containerID string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerInspectResult{}, err
	}
	if f.inspectCount == nil {
		f.inspectCount = map[string]int{}
	}
	f.inspectCount[containerID]++
	if f.inspectFunc != nil {
		insp, err := f.inspectFunc(containerID)
		return client.ContainerInspectResult{Container: insp}, err
	}
	st := &containertypes.State{Running: true}
	if v, ok := f.inspectStates[containerID]; ok && v != nil {
		st = v
	}
	name := "/new"
	if f.inspectNames != nil {
		if v, ok := f.inspectNames[containerID]; ok {
			name = "/" + v
		}
	}
	if containerID == testOldID && name == "/new" {
		name = "/orig"
	}
	cfg := &containertypes.Config{}
	if v, ok := f.inspectConfigs[containerID]; ok && v != nil {
		cfg = v
	}
	hc := &containertypes.HostConfig{}
	if v, ok := f.inspectHostConfigs[containerID]; ok && v != nil {
		hc = v
	}
	ns := &containertypes.NetworkSettings{Networks: map[string]*network.EndpointSettings{}}
	if v, ok := f.inspectNetworkSettings[containerID]; ok && v != nil {
		ns = v
	}
	return client.ContainerInspectResult{
		Container: containertypes.InspectResponse{
			ID:              containerID,
			Name:            name,
			Image:           "new-image",
			HostConfig:      hc,
			State:           st,
			Config:          cfg,
			NetworkSettings: ns,
			Mounts:          f.inspectMounts[containerID],
		},
	}, nil
}

func (f *fakeDockerAPI) ContainerRename(ctx context.Context, containerID string, options client.ContainerRenameOptions) (client.ContainerRenameResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerRenameResult{}, err
	}
	if err := f.renameErr[containerID]; err != nil {
		return client.ContainerRenameResult{}, err
	}
	if f.renamed == nil {
		f.renamed = map[string]string{}
	}
	f.renamed[containerID] = options.NewName
	return client.ContainerRenameResult{}, nil
}

func (f *fakeDockerAPI) ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerCreateResult{}, err
	}
	if f.createErr != nil {
		return client.ContainerCreateResult{}, f.createErr
	}
	f.createdName = options.Name
	f.createdID = "new-id"
	return client.ContainerCreateResult{ID: f.createdID}, nil
}

func (f *fakeDockerAPI) ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerStartResult{}, err
	}
	if err := f.startErr[containerID]; err != nil {
		return client.ContainerStartResult{}, err
	}
	f.started = append(f.started, containerID)
	f.events = append(f.events, "start:"+containerID)
	return client.ContainerStartResult{}, nil
}

func (f *fakeDockerAPI) ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerStopResult{}, err
	}
	if err := f.stopErr[containerID]; err != nil {
		return client.ContainerStopResult{}, err
	}
	f.stopped = append(f.stopped, containerID)
	f.events = append(f.events, "stop:"+containerID)
	return client.ContainerStopResult{}, nil
}

func (f *fakeDockerAPI) ContainerUpdate(ctx context.Context, containerID string, options client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	if options.RestartPolicy != nil {
		f.restartPolicies = append(f.restartPolicies, containerID+":"+string(options.RestartPolicy.Name))
	}
	return client.ContainerUpdateResult{}, nil
}

func (f *fakeDockerAPI) ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerRemoveResult{}, err
	}
	f.removed = append(f.removed, containerID)
	if err := f.removeErr[containerID]; err != nil {
		return client.ContainerRemoveResult{}, err
	}
	return client.ContainerRemoveResult{}, nil
}

func (f *fakeDockerAPI) ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ContainerListResult{}, err
	}
	return client.ContainerListResult{Items: f.list}, nil
}

func (f *fakeDockerAPI) ImageRemove(ctx context.Context, image string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ImageRemoveResult{}, err
	}
	f.removedImages = append(f.removedImages, image)
	return client.ImageRemoveResult{}, nil
}

func (f *fakeDockerAPI) ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ImageListResult{}, err
	}
	return client.ImageListResult{Items: f.images}, nil
}

func (f *fakeDockerAPI) ExecCreate(ctx context.Context, container string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ExecCreateResult{}, err
	}
	if f.execCreateErr != nil {
		return client.ExecCreateResult{}, f.execCreateErr
	}
	return client.ExecCreateResult{ID: "exec1"}, nil
}

func (f *fakeDockerAPI) ExecStart(ctx context.Context, execID string, options client.ExecStartOptions) (client.ExecStartResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ExecStartResult{}, err
	}
	return client.ExecStartResult{}, f.execStartErr
}

func (f *fakeDockerAPI) ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ExecInspectResult{}, err
	}
	if v, ok := f.execInspects[execID]; ok {
		return v, nil
	}
	return client.ExecInspectResult{ExitCode: 1}, nil
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func TestRecreateWithExecHealthcheckSuccess(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{execInspects: map[string]client.ExecInspectResult{"exec1": {ExitCode: 0, Running: false}}}
	s := &sdkClient{cli: fake}
	ctx := context.Background()
	opts := RecreateOptions{VerifyTimeout: 5 * time.Second, VerifyInterval: 100 * time.Millisecond, HealthcheckCmd: []string{"/bin/true"}}
	err := s.RecreateContainer(ctx, Container{ID: testOldID}, testNewImage, opts)
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	// ensure old container was removed
	if !contains(fake.removed, testOldID) {
		t.Fatalf("expected old container to be removed, removed=%v", fake.removed)
	}
	// the old container must be stopped before the new one starts
	stopIdx, startIdx := -1, -1
	for i, e := range fake.events {
		switch e {
		case "stop:" + testOldID:
			stopIdx = i
		case "start:new-id":
			startIdx = i
		}
	}
	if stopIdx == -1 || startIdx == -1 || stopIdx > startIdx {
		t.Fatalf("expected old container to be stopped before new one starts, events=%v", fake.events)
	}
}

func TestExecHealthcheckSuccessCleansRenameRecord(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{execInspects: map[string]client.ExecInspectResult{"exec1": {ExitCode: 0, Running: false}}}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 5 * time.Second, VerifyInterval: 100 * time.Millisecond, HealthcheckCmd: []string{"/bin/true"}}
	if err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts); err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	records, err := state.GetAllRenameRecords()
	if err != nil {
		t.Fatalf("failed reading state: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("expected rename record to be cleaned on exec-healthcheck success, got %v", records)
	}
}

func TestRenameRecordRemovedOnCreateFailure(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{createErr: fmt.Errorf("create failed")}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 1 * time.Second, VerifyInterval: 100 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected error when create fails")
	}
	// state should be clean (no zombie records)
	m, err := state.GetAllRenameRecords()
	if err != nil {
		t.Fatalf("failed reading state: %v", err)
	}
	if len(m) != 0 {
		t.Fatalf("expected no rename records after create failure, got %v", m)
	}
}

func TestRemoveOldFailureDoesNotCauseRecreateFailure(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{
		execInspects: map[string]client.ExecInspectResult{"exec1": {ExitCode: 0, Running: false}},
		removeErr:    map[string]error{testOldID: fmt.Errorf("remove failed")},
	}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 2 * time.Second, VerifyInterval: 100 * time.Millisecond, HealthcheckCmd: []string{"/bin/true"}}
	if err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts); err != nil {
		t.Fatalf("expected success even if old remove fails, got %v", err)
	}
	attempts := 0
	for _, id := range fake.removed {
		if id == testOldID {
			attempts++
		}
	}
	if attempts != 2 {
		t.Fatalf("expected removal to be retried once (2 attempts), got %d: %v", attempts, fake.removed)
	}
}

func TestRecreateWithExecHealthcheckFailureRollsBack(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{execInspects: map[string]client.ExecInspectResult{"exec1": {ExitCode: 1, Running: false}}}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 1 * time.Second, VerifyInterval: 100 * time.Millisecond, HealthcheckCmd: []string{"/bin/false"}}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected error on failed healthcheck")
	}
	if !contains(fake.removed, "new-id") {
		t.Fatalf("expected new container to be removed on rollback, removed=%v", fake.removed)
	}
	if fake.renamed[testOldID] != "orig" {
		t.Fatalf("expected old container name restored, renamed=%v", fake.renamed)
	}
	if !contains(fake.started, testOldID) {
		t.Fatalf("expected old container restarted on rollback, started=%v", fake.started)
	}
}

func TestPreUpdateHookTimeout(t *testing.T) {
	isolateState(t)
	// Exec never completes (always running) -> should timeout and cause RecreateContainer to fail
	fake := &fakeDockerAPI{execInspects: map[string]client.ExecInspectResult{"exec1": {ExitCode: 1, Running: true}}}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 1 * time.Second, VerifyInterval: 100 * time.Millisecond, HookTimeout: 100 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID, Labels: map[string]string{"dockhand.pre-update": "sleep 10"}}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected error due to pre-update hook timeout")
	}
	if !strings.Contains(err.Error(), "pre-update exec timed out") {
		t.Fatalf("expected timeout error, got: %v", err)
	}
}

func TestPreUpdateHookExecStartErrorAbortsUpdate(t *testing.T) {
	isolateState(t)
	fake := &fakeDockerAPI{execStartErr: fmt.Errorf("exec start boom")}
	s := &sdkClient{cli: fake}
	opts := RecreateOptions{VerifyTimeout: 1 * time.Second, VerifyInterval: 100 * time.Millisecond}
	err := s.RecreateContainer(context.Background(), Container{ID: testOldID, Labels: map[string]string{"dockhand.pre-update": "true"}}, testNewImage, opts)
	if err == nil {
		t.Fatalf("expected error when pre-update exec start fails")
	}
	if !strings.Contains(err.Error(), "pre-update exec start") {
		t.Fatalf("expected pre-update exec start error, got: %v", err)
	}
	if len(fake.renamed) != 0 || fake.createdID != "" {
		t.Fatalf("expected update to abort before rename/create, renamed=%v created=%q", fake.renamed, fake.createdID)
	}
}

func TestListRunningContainers(t *testing.T) {
	fake := &fakeDockerAPI{
		list: []containertypes.Summary{
			{ID: "c1", Image: "image1:latest", ImageID: "sha256:abc", Labels: map[string]string{"test": "true"}, Names: []string{"/container1"}},
			{ID: "c2", Image: "image2:v1.0", ImageID: "sha256:def", Labels: map[string]string{}, Names: []string{"/container2"}},
		},
	}
	s := &sdkClient{cli: fake}
	containers, err := s.ListRunningContainers(context.Background())
	if err != nil {
		t.Fatalf("ListRunningContainers failed: %v", err)
	}
	if len(containers) != 2 {
		t.Fatalf("expected 2 containers, got %d", len(containers))
	}
	if containers[0].ID != "c1" || containers[0].Image != "image1:latest" {
		t.Errorf("container 0 mismatch: got %+v", containers[0])
	}
	if containers[1].ID != "c2" || containers[1].Image != "image2:v1.0" {
		t.Errorf("container 1 mismatch: got %+v", containers[1])
	}
}

func TestPullImage(t *testing.T) {
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	imageID, repoDigest, err := s.PullImage(context.Background(), "test:latest")
	if err != nil {
		t.Fatalf("PullImage failed: %v", err)
	}
	if imageID != "sha256:new" {
		t.Errorf("expected image ID sha256:new, got %s", imageID)
	}
	if repoDigest != "" {
		t.Errorf("expected empty repo digest with no RepoDigests, got %q", repoDigest)
	}
}

func TestPullImageStreamError(t *testing.T) {
	fake := &fakeDockerAPI{imagePullBody: `{"error":"manifest unknown"}`}
	s := &sdkClient{cli: fake}
	_, _, err := s.PullImage(context.Background(), "test:latest")
	if err == nil {
		t.Fatalf("expected PullImage to fail on pull-stream error")
	}
	if !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("expected manifest unknown error, got: %v", err)
	}
}

func TestPullImageUsesMatchingRepoDigest(t *testing.T) {
	fake := &fakeDockerAPI{
		imageInspect: imageapi.InspectResponse{
			ID: "sha256:new",
			RepoDigests: []string{
				"registry.example.com/other@sha256:aaa",
				"nginx@sha256:bbb",
			},
		},
	}
	s := &sdkClient{cli: fake}
	_, repoDigest, err := s.PullImage(context.Background(), "nginx:latest")
	if err != nil {
		t.Fatalf("PullImage failed: %v", err)
	}
	if repoDigest != "nginx@sha256:bbb" {
		t.Fatalf("expected digest for nginx, got %q", repoDigest)
	}
}

func TestFirstRepoDigest(t *testing.T) {
	cases := []struct {
		name    string
		image   string
		digests []string
		want    string
	}{
		{
			name:    "matching repository",
			image:   "nginx:latest",
			digests: []string{"other/repo@sha256:aaa", "docker.io/library/nginx@sha256:bbb"},
			want:    "docker.io/library/nginx@sha256:bbb",
		},
		{
			name:    "registry with port",
			image:   "registry.example.com:5000/team/app:v1",
			digests: []string{"other@sha256:aaa", "registry.example.com:5000/team/app@sha256:ccc"},
			want:    "registry.example.com:5000/team/app@sha256:ccc",
		},
		{
			name:    "no match falls back to first",
			image:   "nginx:latest",
			digests: []string{"other@sha256:aaa", "another@sha256:bbb"},
			want:    "other@sha256:aaa",
		},
		{
			name:    "empty digests",
			image:   "nginx",
			digests: nil,
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstRepoDigest(tc.image, tc.digests); got != tc.want {
				t.Fatalf("firstRepoDigest(%q, %v) = %q, want %q", tc.image, tc.digests, got, tc.want)
			}
		})
	}
}

func TestRemoveImage(t *testing.T) {
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	err := s.RemoveImage(context.Background(), "sha256:old")
	if err != nil {
		t.Fatalf("RemoveImage failed: %v", err)
	}
	if len(fake.removedImages) != 1 || fake.removedImages[0] != "sha256:old" {
		t.Errorf("expected image sha256:old to be removed, got %v", fake.removedImages)
	}
}

func TestPrepareNewContainerConfigReattachesAnonymousVolumes(t *testing.T) {
	insp := containertypes.InspectResponse{
		Config: &containertypes.Config{
			Volumes: map[string]struct{}{"/data": {}, "/named": {}},
		},
		HostConfig: &containertypes.HostConfig{
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "namedvol", Target: "/named"}},
		},
		Mounts: []containertypes.MountPoint{
			{Type: mount.TypeVolume, Name: "anon123", Destination: "/data", RW: true},
			{Type: mount.TypeVolume, Name: "namedvol", Destination: "/named", RW: true},
			{Type: mount.TypeBind, Source: "/host", Destination: "/bind"},
		},
	}
	s := &sdkClient{}
	cfg, hc, _ := s.prepareNewContainerConfig(insp, "new-image", map[string]string{"dockhand.source_image": "app:1.2.3"})

	foundAnon := false
	namedCount := 0
	for _, m := range hc.Mounts {
		switch m.Target {
		case "/data":
			foundAnon = m.Type == mount.TypeVolume && m.Source == "anon123"
		case "/named":
			namedCount++
		}
	}
	if !foundAnon {
		t.Fatalf("expected old anonymous volume to be reattached at /data, mounts=%+v", hc.Mounts)
	}
	if namedCount != 1 {
		t.Fatalf("expected named mount to be preserved exactly once, mounts=%+v", hc.Mounts)
	}
	if _, ok := cfg.Volumes["/data"]; ok {
		t.Fatalf("expected reattached anonymous volume removed from Config.Volumes, got %v", cfg.Volumes)
	}
	if _, ok := cfg.Volumes["/named"]; !ok {
		t.Fatalf("expected named volume declaration to remain, got %v", cfg.Volumes)
	}
	// The original container config must not be mutated (needed for rollback).
	if _, ok := insp.Config.Volumes["/data"]; !ok {
		t.Fatalf("original Config.Volumes was mutated: %v", insp.Config.Volumes)
	}
	if len(insp.HostConfig.Mounts) != 1 {
		t.Fatalf("original HostConfig.Mounts was mutated: %+v", insp.HostConfig.Mounts)
	}
}

func TestUpdateRestartPolicy(t *testing.T) {
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	if err := s.UpdateRestartPolicy(context.Background(), "cid", "no"); err != nil {
		t.Fatalf("UpdateRestartPolicy failed: %v", err)
	}
	if len(fake.restartPolicies) != 1 || fake.restartPolicies[0] != "cid:no" {
		t.Fatalf("unexpected restart policy calls: %v", fake.restartPolicies)
	}
}

func TestNewClientWithAuth(t *testing.T) {
	// This test just verifies the client can be created with auth
	// We can't test the actual Docker connection without a running daemon
	// But we can verify the code path compiles and doesn't panic
	_, err := NewClientWithAuth("testuser", "testpass")
	// In a test environment without Docker, this may fail, which is expected
	// We're just verifying the code compiles
	_ = err
}

func TestNewClient(t *testing.T) {
	// Similar to above - just verify the code path works
	_, err := NewClient()
	_ = err
}
