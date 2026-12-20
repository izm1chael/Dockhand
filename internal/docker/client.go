// Package docker provides helpers and an SDK-backed client for interacting
// with Docker from the Dockhand daemon.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/distribution/reference"
	"github.com/dockhand/dockhand/internal/endpoint"
	"github.com/dockhand/dockhand/internal/registryauth"
	"github.com/dockhand/dockhand/internal/state"
	"github.com/google/go-containerregistry/pkg/name"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
)

const (
	maxNameLen              = 64
	rollbackTimeout         = 2 * time.Minute
	execPollInterval        = 500 * time.Millisecond
	defaultExecTimeout      = 30 * time.Second
	defaultVerifyTimeout    = 2 * time.Minute
	defaultVerifyInterval   = 500 * time.Millisecond
	noHealthcheckGrace      = 2 * time.Second
	healthcheckVerifyMargin = 5 * time.Second
	// small named constants to satisfy linter rules for repeated literals
	emptyString = ""
	zeroInt     = 0
)

// Variables (not constants) so tests can shorten the wait without waiting
// minutes for the retry budget to run out.
var (
	waitForStopRetries  = 120
	waitForStopInterval = 1 * time.Second
)

var disallowedNameChars = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

// WorkerOptions groups optional parameters for spawning a worker container.
type WorkerOptions struct {
	Name   string
	Binds  []string
	Labels map[string]string
	Env    []string
	// RestartPolicy is applied to the worker container (for example
	// "unless-stopped" for a durable worker). Empty keeps Docker's default.
	RestartPolicy string
	// AutoRemove removes the worker when it exits. The zero value preserves
	// the historical ephemeral-worker behavior for callers that do not set
	// RestartPolicy: a durable worker sets RestartPolicy and AutoRemove
	// explicitly.
	AutoRemove bool
}

type containerConfigs struct {
	config *containertypes.Config
	host   *containertypes.HostConfig
	net    *network.NetworkingConfig
}

type swapContext struct {
	newID    string
	original containertypes.InspectResponse
	origName string
}

// sanitizeName returns a Docker-safe container name by removing disallowed
// characters, normalizing to lowercase, and ensuring the name starts with an
// alphanumeric character. It enforces a maximum length of maxNameLen and
// falls back to "container" when the result would be empty.
func (s *sdkClient) sanitizeName(name string) string {
	if s.sanitizeNames {
		name = strings.ToLower(name)
	}
	clean := disallowedNameChars.ReplaceAllString(name, emptyString)
	if clean == emptyString {
		return "container"
	}
	clean = trimToMax(clean)
	first := rune(clean[zeroInt])
	if unicode.IsLetter(first) || unicode.IsDigit(first) {
		return clean
	}
	return trimToMax("c" + clean)
}

func trimToMax(name string) string {
	if len(name) > maxNameLen {
		return name[:maxNameLen]
	}
	return name
}

// RecreateOptions controls behavior for container recreate/replace flows.
// It configures verification timeouts, intervals, optional healthchecks,
// and hook timeouts used during the recreate process.
type RecreateOptions struct {
	VerifyTimeout  time.Duration
	VerifyInterval time.Duration
	HealthcheckCmd []string
	HookTimeout    time.Duration
	// StopTimeout is the grace period used when stopping the old container.
	// Zero uses the package default.
	StopTimeout time.Duration
	// Labels are merged into the replacement container's labels.
	Labels map[string]string
	// RetainOld keeps the old container stopped under its temporary "-old-"
	// name instead of removing it after a successful update. The caller is
	// responsible for recording and pruning the retained container.
	RetainOld bool
}

// Client is the interface used by the daemon for Docker operations.
type Client interface {
	ListRunningContainers(
		ctx context.Context,
	) ([]Container, error)
	ListAllContainers(
		ctx context.Context,
	) ([]Container, error)
	// PullImage returns the image ID and repo digest (when available).
	// The digest is used for pinning.
	PullImage(
		ctx context.Context,
		image string,
	) (string, string, error)
	RecreateContainer(
		ctx context.Context,
		c Container,
		newImage string,
		opts RecreateOptions,
	) error
	RemoveImage(ctx context.Context, imageID string) error
	RenameContainer(
		ctx context.Context,
		containerID, newName string,
	) error

	// SpawnWorker starts a temporary container (worker) from the provided
	// image. The command, binds, and labels are supplied, and it returns the
	// worker ID.
	SpawnWorker(
		ctx context.Context,
		image string,
		cmd []string,
		opts WorkerOptions,
	) (string, error)

	// ReplaceContainer waits for the target container to stop, removes it, and
	// recreates it using the provided image while preserving configuration
	// where possible.
	ReplaceContainer(
		ctx context.Context,
		targetID, newImage string,
	) error
}

// sdkClient is the production implementation using the official Docker SDK
type dockerAPI interface {
	ImagePull(
		ctx context.Context,
		refStr string,
		options client.ImagePullOptions,
	) (client.ImagePullResponse, error)
	ImageInspect(
		ctx context.Context,
		image string,
		inspectOpts ...client.ImageInspectOption,
	) (client.ImageInspectResult, error)
	ContainerInspect(
		ctx context.Context,
		containerID string,
		options client.ContainerInspectOptions,
	) (client.ContainerInspectResult, error)
	ContainerRename(
		ctx context.Context,
		containerID string,
		options client.ContainerRenameOptions,
	) (client.ContainerRenameResult, error)
	ContainerCreate(
		ctx context.Context,
		options client.ContainerCreateOptions,
	) (client.ContainerCreateResult, error)
	ContainerStart(
		ctx context.Context,
		containerID string,
		options client.ContainerStartOptions,
	) (client.ContainerStartResult, error)
	ContainerStop(
		ctx context.Context,
		containerID string,
		options client.ContainerStopOptions,
	) (client.ContainerStopResult, error)
	ContainerRemove(
		ctx context.Context,
		containerID string,
		options client.ContainerRemoveOptions,
	) (client.ContainerRemoveResult, error)
	ContainerUpdate(
		ctx context.Context,
		containerID string,
		options client.ContainerUpdateOptions,
	) (client.ContainerUpdateResult, error)
	ExecCreate(
		ctx context.Context,
		container string,
		options client.ExecCreateOptions,
	) (client.ExecCreateResult, error)
	ExecStart(
		ctx context.Context,
		execID string,
		options client.ExecStartOptions,
	) (client.ExecStartResult, error)
	ExecInspect(
		ctx context.Context,
		execID string,
		options client.ExecInspectOptions,
	) (client.ExecInspectResult, error)
	ContainerList(
		ctx context.Context,
		options client.ContainerListOptions,
	) (client.ContainerListResult, error)
	ImageRemove(
		ctx context.Context,
		image string,
		options client.ImageRemoveOptions,
	) (client.ImageRemoveResult, error)
	ImageList(
		ctx context.Context,
		options client.ImageListOptions,
	) (client.ImageListResult, error)
}

type sdkClient struct {
	cli           dockerAPI
	registryAuth  registryauth.Config
	sanitizeNames bool
}

// SpawnWorker starts a temporary worker container using the specified image
// and command, mounting the provided binds and applying labels. It returns the
// created container ID.
func (s *sdkClient) SpawnWorker(
	ctx context.Context,
	image string,
	cmd []string,
	opts WorkerOptions,
) (string, error) {
	cfg := &containertypes.Config{
		Image:  image,
		Cmd:    cmd,
		Labels: opts.Labels,
		Env:    opts.Env,
	}
	// A zero WorkerOptions must keep the legacy ephemeral behavior. Setting a
	// restart policy marks a durable worker, which then controls AutoRemove.
	autoRemove := opts.AutoRemove
	restartPolicy := containertypes.RestartPolicy{}
	if opts.RestartPolicy == "" {
		autoRemove = true
	} else {
		restartPolicy.Name = containertypes.RestartPolicyMode(opts.RestartPolicy)
	}
	hostCfg := &containertypes.HostConfig{
		Binds:         opts.Binds,
		AutoRemove:    autoRemove,
		RestartPolicy: restartPolicy,
	}
	resp, err := s.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     cfg,
		HostConfig: hostCfg,
		Name:       opts.Name,
	})
	if err != nil {
		return emptyString, fmt.Errorf("create worker: %w", err)
	}
	startOpts := client.ContainerStartOptions{}
	if _, err := s.cli.ContainerStart(ctx, resp.ID, startOpts); err != nil {
		// Do not leak a created-but-never-started worker container.
		_, _ = s.cli.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		return emptyString, fmt.Errorf("start worker: %w", err)
	}
	return resp.ID, nil
}

// StopContainer gracefully stops a container. It is an optional capability
// used by the daemon's recovery path and the self-update worker.
func (s *sdkClient) StopContainer(ctx context.Context, containerID string) error {
	timeout := oldContainerStopSeconds
	_, err := s.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout})
	return err
}

// UpdateRestartPolicy changes a container's restart policy (e.g. to "no"
// while the self-update worker replaces it). It is an optional capability.
func (s *sdkClient) UpdateRestartPolicy(ctx context.Context, containerID, policy string) error {
	_, err := s.cli.ContainerUpdate(ctx, containerID, client.ContainerUpdateOptions{
		RestartPolicy: &containertypes.RestartPolicy{Name: containertypes.RestartPolicyMode(policy)},
	})
	if err != nil {
		return fmt.Errorf("update restart policy for %s: %w", containerID, err)
	}
	return nil
}

// ReplaceContainer waits for the target container to stop, recreates it using
// the provided image while preserving configuration where possible, and keeps
// the old container until the replacement is running so failures can be rolled
// back.
func (s *sdkClient) ReplaceContainer(
	ctx context.Context,
	targetID, newImage string,
) error {
	if newImage == "" {
		return fmt.Errorf("replace container %s: new image is empty", targetID)
	}
	if err := s.waitForStop(ctx, targetID); err != nil {
		return err
	}
	inspectRes, err := s.cli.ContainerInspect(ctx, targetID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect target for replace: %w", err)
	}
	insp := inspectRes.Container
	origName := strings.TrimPrefix(insp.Name, "/")
	tmpName := fmt.Sprintf("%s%s%d", s.sanitizeName(origName), oldContainerInfix, time.Now().UnixNano())
	wasRunning := insp.State != nil && insp.State.Running

	// Keep the old container around (renamed) until the replacement runs.
	if _, err := s.cli.ContainerRename(ctx, targetID, client.ContainerRenameOptions{NewName: tmpName}); err != nil {
		return fmt.Errorf("rename old container for replace: %w", err)
	}
	restoreOld := func() {
		if _, err := s.cli.ContainerRename(ctx, targetID, client.ContainerRenameOptions{NewName: origName}); err != nil {
			logging.Get().Warn().Err(err).Str("container", targetID).Msg("failed to restore old container name after replace failure")
		}
		if wasRunning {
			if _, err := s.cli.ContainerStart(ctx, targetID, client.ContainerStartOptions{}); err != nil {
				logging.Get().Warn().Err(err).Str("container", targetID).Msg("failed to restart old container after replace failure")
			}
		}
	}

	// Stop the old instance so the replacement can take over ports/volumes.
	if wasRunning {
		timeout := oldContainerStopSeconds
		if _, err := s.cli.ContainerStop(ctx, targetID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
			restoreOld()
			return fmt.Errorf("stop old container for replace: %w", err)
		}
	}

	newCfg, hostCfg, netCfg := s.prepareNewContainerConfig(insp, newImage, nil)
	resp, err := s.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           newCfg,
		HostConfig:       hostCfg,
		NetworkingConfig: netCfg,
		Name:             origName,
	})
	if err != nil {
		restoreOld()
		return fmt.Errorf("create replaced container: %w", err)
	}
	if _, err := s.cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		_, _ = s.cli.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		restoreOld()
		return fmt.Errorf("start replaced container: %w", err)
	}

	// The replacement is running; the old container can go.
	if _, err := s.cli.ContainerRemove(ctx, targetID, client.ContainerRemoveOptions{Force: true}); err != nil {
		logging.Get().Warn().Err(err).Str("old", targetID).Msg("failed to remove old container after successful replace")
	}
	logging.Get().Info().Str("new", resp.ID).Str("orig_name", origName).Msg("replacement started")
	return nil
}

// waitForStop polls the container until it is no longer running or context
// cancels.
// waitForStop and createAndStartReplacement moved to replace_helpers.go

// NewClient returns an SDK-backed Docker client
func NewClient() (Client, error) {
	return NewClientWithAuth(emptyString, emptyString)
}

// legacyRegistryAuth builds registry credentials with a single global
// fallback credential and no per-registry entries.
func legacyRegistryAuth(user, pass string) registryauth.Config {
	if user == emptyString && pass == emptyString {
		return registryauth.Config{}
	}
	return registryauth.Config{
		Legacy: registryauth.Credential{Username: user, Password: pass},
	}
}

// NewClientWithAuthWithSanitize returns a client configured with simple
// registry auth and a sanitize-names option.
func NewClientWithAuthWithSanitize(
	user, pass string,
	sanitize bool,
) (Client, error) {
	c, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	return &sdkClient{
		cli:           c,
		registryAuth:  legacyRegistryAuth(user, pass),
		sanitizeNames: sanitize,
	}, nil
}

// NewClientWithAuth returns a client configured with simple registry auth
// (username/password) and uses a default sanitize behavior (true).
func NewClientWithAuth(user, pass string) (Client, error) {
	return NewClientWithAuthWithSanitize(user, pass, true)
}

// NewClientForHost returns a client configured for a specific host endpoint.
// host may be empty to indicate default behavior (FromEnv); non-empty hosts
// are normalized before being handed to the Docker SDK.
func NewClientForHost(host, user, pass string, sanitize bool) (Client, error) {
	return NewClientForHostWithRegistryAuth(host, legacyRegistryAuth(user, pass), sanitize)
}

// NewClientForHostWithRegistryAuth is like NewClientForHost but takes
// per-registry credentials. PullImage selects the credential matching the
// registry host of the image being pulled.
func NewClientForHostWithRegistryAuth(
	host string,
	auth registryauth.Config,
	sanitize bool,
) (Client, error) {
	var opts []client.Opt
	if host != emptyString {
		normalized, err := normalizeHost(host)
		if err != nil {
			return nil, err
		}
		opts = append(opts, client.WithHost(normalized))
	} else {
		opts = append(opts, client.FromEnv)
	}

	c, err := client.New(opts...)
	if err != nil {
		return nil, err
	}
	return &sdkClient{cli: c, registryAuth: auth, sanitizeNames: sanitize}, nil
}

// normalizeHost normalizes a daemon endpoint URL so equivalent spellings
// (bare socket paths, upper-case schemes, ...) reach the SDK identically.
func normalizeHost(host string) (string, error) {
	e, err := endpoint.Normalize(host)
	if err != nil {
		return "", err
	}
	return e.Scheme + "://" + e.Address, nil
}

func (s *sdkClient) ListRunningContainers(
	ctx context.Context,
) ([]Container, error) {
	listOpts := client.ContainerListOptions{All: false}
	list, err := s.cli.ContainerList(ctx, listOpts)
	if err != nil {
		return nil, err
	}
	out := make([]Container, zeroInt, len(list.Items))
	for _, c := range list.Items {
		out = append(out, Container{
			ID:      c.ID,
			Image:   c.Image,
			ImageID: c.ImageID,
			Labels:  c.Labels,
			Names:   c.Names,
		})
	}
	return out, nil
}

func (s *sdkClient) ListAllContainers(
	ctx context.Context,
) ([]Container, error) {
	listOpts := client.ContainerListOptions{All: true}
	list, err := s.cli.ContainerList(ctx, listOpts)
	if err != nil {
		return nil, err
	}
	out := make([]Container, zeroInt, len(list.Items))
	for _, c := range list.Items {
		out = append(out, Container{
			ID:      c.ID,
			Image:   c.Image,
			ImageID: c.ImageID,
			Labels:  c.Labels,
			Names:   c.Names,
		})
	}
	return out, nil
}

func (s *sdkClient) RenameContainer(
	ctx context.Context,
	containerID, newName string,
) error {
	_, err := s.cli.ContainerRename(ctx, containerID, client.ContainerRenameOptions{NewName: newName})
	return err
}

func (s *sdkClient) PullImage(
	ctx context.Context,
	img string,
) (imageID string, repoDigest string, err error) {
	host := registryHost(img)
	cred, _ := s.registryAuth.Lookup(host)
	logging.Get().
		Info().
		Str("image", img).
		Str("registry", host).
		Bool("authenticated", cred != (registryauth.Credential{})).
		Msg("pulling image")
	pullOpts := client.ImagePullOptions{RegistryAuth: registryauth.AuthHeader(cred)}
	rc, err := s.cli.ImagePull(ctx, img, pullOpts)
	if err != nil {
		return emptyString, emptyString, imageError("image pull", img, err)
	}
	defer func() { _ = rc.Close() }()
	// Registry errors (missing manifest, auth failure, rate limit...) are
	// delivered inside the pull stream with HTTP 200, so they must be decoded.
	if err := consumePullStream(rc); err != nil {
		return emptyString, emptyString, imageError("image pull", img, err)
	}
	inspected, err := s.cli.ImageInspect(ctx, img)
	if err != nil {
		return emptyString, emptyString, imageError("inspect image", img, err)
	}
	repoDigest = firstRepoDigest(img, inspected.RepoDigests)
	logPulledImage(img, inspected.ID, repoDigest)
	return inspected.ID, repoDigest, nil
}

// registryHost returns the registry host an image reference belongs to.
// go-containerregistry normalizes Docker Hub names (for example "nginx" to
// index.docker.io) and keeps ports; a small parser covers references it
// rejects.
func registryHost(image string) string {
	if ref, err := name.ParseReference(image); err == nil {
		return ref.Context().RegistryStr()
	}
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		return strings.ToLower(parts[0])
	}
	return "docker.io"
}

// consumePullStream reads the Docker image-pull progress stream and returns
// the first error reported by the registry.
func consumePullStream(r io.Reader) error {
	dec := json.NewDecoder(r)
	for {
		var msg struct {
			Error       string `json:"error"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read pull output: %w", err)
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
		if msg.ErrorDetail != nil && msg.ErrorDetail.Message != "" {
			return errors.New(msg.ErrorDetail.Message)
		}
	}
}

func logPulledImage(img, id, digest string) {
	logging.Get().
		Info().
		Str("image", img).
		Str("id", id).
		Str("digest", digest).
		Msg("pulled image")
}

// firstRepoDigest returns the repo digest that belongs to the repository being
// pulled. RepoDigests may contain entries for several repositories (e.g. when
// an image was tagged/pushed under multiple names), so blindly taking the
// first entry can pin the update to an unrelated repository.
func firstRepoDigest(image string, digests []string) string {
	if len(digests) == zeroInt {
		return emptyString
	}
	want, err := reference.ParseNormalizedNamed(repoOfReference(image))
	if err != nil {
		return digests[zeroInt]
	}
	wantRepo := reference.TrimNamed(want).String()
	for _, d := range digests {
		named, err := reference.ParseNormalizedNamed(repoOfReference(d))
		if err != nil {
			continue
		}
		if reference.TrimNamed(named).String() == wantRepo {
			return d
		}
	}
	return digests[zeroInt]
}

// repoOfReference strips an optional tag/digest so the value can be parsed as a
// named reference.
func repoOfReference(ref string) string {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	return ref
}

func imageError(action, img string, err error) error {
	logging.Get().
		Error().
		Err(err).
		Str("image", img).
		Msg(action + " failed")
	return fmt.Errorf("%s %s: %w", action, img, err)
}

func (s *sdkClient) RecreateContainer(
	ctx context.Context,
	ctn Container,
	newImage string,
	opts RecreateOptions,
) error {
	logging.Get().
		Info().
		Str("container", ctn.ID).
		Str("image", newImage).
		Msg("recreating container")

	// Pre-update hook
	if err := s.runPreUpdateHook(ctx, ctn, opts.HookTimeout); err != nil {
		return err
	}
	// perform the recreate workflow in a helper to keep this method small
	return s.performRecreate(ctx, ctn, newImage, opts)
}

// Exec helpers moved to exec_helpers.go

// NOTE: image pulling is performed by the daemon prior to invoking
// RecreateContainer. The previous helper that called PullImage was removed to
// avoid redundant registry calls; container creation will fail and be handled
// by existing error paths if the image is missing.

// renameOldContainer renames the existing container to a temporary sanitized
// name
func (s *sdkClient) renameOldContainer(
	ctx context.Context,
	insp containertypes.InspectResponse,
) (origName string, tmpName string, err error) {
	origName = strings.TrimPrefix(insp.Name, "/")
	tmpName = fmt.Sprintf(
		"%s-old-%d",
		s.sanitizeName(origName),
		time.Now().UnixNano(),
	)
	// Record the intent BEFORE renaming: if we crash between the two, recovery
	// would otherwise never find the renamed container.
	rec := state.RenameRecord{
		ContainerID: insp.ID,
		TmpName:     tmpName,
		OrigName:    origName,
		Timestamp:   time.Now(),
	}
	if err := state.AddRenameRecord(rec); err != nil {
		// non-fatal: log and continue
		logging.Get().
			Warn().
			Err(err).
			Str("container", insp.ID).
			Msg("failed to persist rename record")
	}
	logging.Get().
		Info().
		Str("old", insp.ID).
		Str("new_name", tmpName).
		Msg("renaming old container")
	if _, err := s.cli.ContainerRename(
		ctx,
		insp.ID,
		client.ContainerRenameOptions{NewName: tmpName},
	); err != nil {
		// The rename did not happen; drop the intent record again.
		if rmErr := state.RemoveRenameRecordByTmpName(tmpName); rmErr != nil {
			logging.Get().Warn().Err(rmErr).Str("container", insp.ID).Msg("failed to remove rename record after rename failure")
		}
		return emptyString, emptyString, fmt.Errorf(
			"rename old container: %w",
			err,
		)
	}
	return origName, tmpName, nil
}

// prepareNewContainerConfig prepares container and networking configs for a
// recreate operation
func (*sdkClient) prepareNewContainerConfig(
	insp containertypes.InspectResponse,
	newImage string,
	extraLabels map[string]string,
) (
	*containertypes.Config,
	*containertypes.HostConfig,
	*network.NetworkingConfig,
) {
	var newCfg *containertypes.Config
	if insp.Config != nil {
		cp := *insp.Config
		// Copy the Volumes map: it is about to be modified below and must not
		// mutate the original container's config (needed for rollback).
		if insp.Config.Volumes != nil {
			vols := make(map[string]struct{}, len(insp.Config.Volumes))
			for k := range insp.Config.Volumes {
				vols[k] = struct{}{}
			}
			cp.Volumes = vols
		}
		newCfg = &cp
	} else {
		newCfg = &containertypes.Config{}
	}
	newCfg.Image = newImage
	// Hostname defaults to the old container's short ID; carrying it over is
	// wrong for the replacement.
	newCfg.Hostname = ""
	if len(extraLabels) > 0 {
		labels := make(map[string]string, len(newCfg.Labels)+len(extraLabels))
		for k, v := range newCfg.Labels {
			labels[k] = v
		}
		for k, v := range extraLabels {
			labels[k] = v
		}
		newCfg.Labels = labels
	}

	// Networking configuration (reuse endpoint settings if available), but
	// drop identity fields that would conflict with the still-existing old
	// container (static IPs, MAC addresses).
	var netCfg *network.NetworkingConfig
	if insp.NetworkSettings != nil &&
		insp.NetworkSettings.Networks != nil {
		endpoints := make(map[string]*network.EndpointSettings, len(insp.NetworkSettings.Networks))
		for netName, ep := range insp.NetworkSettings.Networks {
			if ep == nil {
				endpoints[netName] = nil
				continue
			}
			cp := *ep
			cp.IPAMConfig = nil
			cp.MacAddress = nil
			endpoints[netName] = &cp
		}
		netCfg = &network.NetworkingConfig{EndpointsConfig: endpoints}
	}

	// Use same host config if present. Clone the slices we may modify so the
	// original container's config stays intact for rollback.
	hostCfg := cloneHostConfig(insp.HostConfig)
	reattachAnonymousVolumes(newCfg, hostCfg, insp.Mounts)
	return newCfg, hostCfg, netCfg
}

// cloneHostConfig shallow-copies a HostConfig and deep-copies the Binds and
// Mounts slices that replacement preparation may append to.
func cloneHostConfig(hc *containertypes.HostConfig) *containertypes.HostConfig {
	if hc == nil {
		return &containertypes.HostConfig{}
	}
	cp := *hc
	cp.Binds = append([]string(nil), hc.Binds...)
	cp.Mounts = append([]mount.Mount(nil), hc.Mounts...)
	return &cp
}

// reattachAnonymousVolumes points the replacement container at the anonymous
// volumes of the old container instead of letting Docker create fresh, empty
// ones for the same image-declared destinations. Without this the replacement
// starts empty while the old data stays behind in the old anonymous volumes.
func reattachAnonymousVolumes(cfg *containertypes.Config, hostCfg *containertypes.HostConfig, mounts []containertypes.MountPoint) {
	if cfg == nil || hostCfg == nil || len(mounts) == zeroInt || len(cfg.Volumes) == zeroInt {
		return
	}
	// Destinations that are already explicitly mounted (bind or named volume)
	// are not anonymous and must be left alone.
	explicit := make(map[string]struct{}, len(hostCfg.Binds)+len(hostCfg.Mounts))
	for _, bind := range hostCfg.Binds {
		if dest := bindDestination(bind); dest != emptyString {
			explicit[dest] = struct{}{}
		}
	}
	for _, m := range hostCfg.Mounts {
		if m.Target != emptyString {
			explicit[m.Target] = struct{}{}
		}
	}
	for _, m := range mounts {
		if m.Type != mount.TypeVolume || m.Name == emptyString || m.Destination == emptyString {
			continue
		}
		if _, ok := explicit[m.Destination]; ok {
			continue
		}
		if _, declared := cfg.Volumes[m.Destination]; !declared {
			continue
		}
		hostCfg.Mounts = append(hostCfg.Mounts, mount.Mount{
			Type:     mount.TypeVolume,
			Source:   m.Name,
			Target:   m.Destination,
			ReadOnly: !m.RW,
		})
		// The destination is now covered by an explicit mount; do not let
		// Docker create a second, new anonymous volume for it.
		delete(cfg.Volumes, m.Destination)
	}
}

// bindDestination extracts the container path from a bind string such as
// "/host/path:/container/path:ro" or "volume-name:/container/path".
func bindDestination(bind string) string {
	parts := strings.Split(bind, ":")
	switch len(parts) {
	case zeroInt:
		return emptyString
	case 1:
		return parts[zeroInt]
	default:
		return parts[1]
	}
}

// createNewContainerWithRollback creates a new container and attempts to
// restore the old container name and state on failure
func (s *sdkClient) createNewContainerWithRollback(
	ctx context.Context,
	cfgs containerConfigs,
	origName string,
	insp containertypes.InspectResponse,
) (client.ContainerCreateResult, error) {
	resp, err := s.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           cfgs.config,
		HostConfig:       cfgs.host,
		NetworkingConfig: cfgs.net,
		Name:             origName,
	})
	if err != nil {
		// try to restore old name before returning
		_, renameErr := s.cli.ContainerRename(
			ctx,
			insp.ID,
			client.ContainerRenameOptions{NewName: origName},
		)
		if renameErr == nil {
			// Clean up persistent state record since the rename was reverted
			if rmErr := state.RemoveRenameRecordByContainerID(
				insp.ID,
			); rmErr != nil {
				logging.Get().
					Warn().
					Err(rmErr).
					Str("container", insp.ID).
					Msg("failed to remove rename record after create failure")
			}
		} else {
			logging.Get().
				Error().
				Err(renameErr).
				Str("container", insp.ID).
				Msg("failed to restore old name; record kept")
		}
		logging.Get().
			Error().
			Err(err).
			Msg("create new container failed; restored old name")
		metrics.IncRollback()
		return client.ContainerCreateResult{},
			fmt.Errorf("create new container: %w", err)
	}
	return resp, nil
}

// startNewContainer starts the newly created container and rolls back on
// failure
func (s *sdkClient) startNewContainer(
	ctx context.Context,
	swap swapContext,
) error {
	logging.Get().
		Info().
		Str("new_id", swap.newID).
		Msg("starting new container")
	startOpts := client.ContainerStartOptions{}
	if _, err := s.cli.ContainerStart(ctx, swap.newID, startOpts); err != nil {
		return s.rollbackStartFailure(ctx, swap, err)
	}
	return nil
}

func (s *sdkClient) rollbackStartFailure(
	ctx context.Context,
	swap swapContext,
	startErr error,
) error {
	logging.Get().
		Error().
		Err(startErr).
		Str("new_id", swap.newID).
		Msg("start new container failed; rolling back")
	removeOpts := client.ContainerRemoveOptions{Force: true}
	if _, err := s.cli.ContainerRemove(
		ctx,
		swap.newID,
		removeOpts,
	); err != nil {
		logging.Get().
			Warn().
			Err(err).
			Str("new", swap.newID).
			Msg("failed removing new container during rollback")
	}
	if _, err := s.cli.ContainerRename(
		ctx,
		swap.original.ID,
		client.ContainerRenameOptions{NewName: swap.origName},
	); err != nil {
		logging.Get().
			Warn().
			Err(err).
			Str("old", swap.original.ID).
			Msg("failed renaming old container back during rollback")
	} else if err := state.RemoveRenameRecordByContainerID(
		swap.original.ID,
	); err != nil {
		logging.Get().
			Warn().
			Err(err).
			Str("container", swap.original.ID).
			Msg("failed to remove rename record after rollback")
	}
	startOpts := client.ContainerStartOptions{}
	if _, err := s.cli.ContainerStart(
		ctx,
		swap.original.ID,
		startOpts,
	); err != nil {
		logging.Get().
			Warn().
			Err(err).
			Str("old", swap.original.ID).
			Msg("failed starting old container during rollback")
	}
	metrics.IncRollback()
	return fmt.Errorf("start new container %s: %w", swap.newID, startErr)
}

// normalizeVerifyOptions fills in defaults for zero/negative verification
// settings.
func normalizeVerifyOptions(opts RecreateOptions) RecreateOptions {
	if opts.VerifyTimeout <= 0 {
		opts.VerifyTimeout = defaultVerifyTimeout
	}
	if opts.VerifyInterval <= 0 {
		opts.VerifyInterval = defaultVerifyInterval
	}
	return opts
}

// extendForHealthcheckStartPeriod raises the verification timeout when the
// container's Docker healthcheck has a start period: Docker cannot report
// "healthy" before it elapses, so a shorter timeout would roll back a container
// that is still legitimately starting.
func extendForHealthcheckStartPeriod(opts RecreateOptions, cfg *containertypes.Config) time.Duration {
	timeout := opts.VerifyTimeout
	if cfg == nil || cfg.Healthcheck == nil || cfg.Healthcheck.StartPeriod <= 0 {
		return timeout
	}
	needed := cfg.Healthcheck.StartPeriod + opts.VerifyInterval + healthcheckVerifyMargin
	if timeout < needed {
		return needed
	}
	return timeout
}

// verifyNewContainer ensures the new container is running and healthy. It
// removes the old container on success or rolls back on failure.
func (s *sdkClient) verifyNewContainer(
	ctx context.Context,
	swap swapContext,
	opts RecreateOptions,
) error {
	opts = normalizeVerifyOptions(opts)
	if swap.original.Config != nil {
		opts.VerifyTimeout = extendForHealthcheckStartPeriod(opts, swap.original.Config)
	}
	ctx, cancel := context.WithTimeout(ctx, opts.VerifyTimeout)
	defer cancel()

	ticker := time.NewTicker(opts.VerifyInterval)
	defer ticker.Stop()

	deadline, _ := ctx.Deadline()
	progress := &verifyProgress{}

	for {
		if err := waitForVerifyTick(ctx, ticker); err != nil {
			return s.handleVerifyTermination(ctx, swap)
		}
		done, err := s.evaluateNewContainerState(
			ctx,
			swap.newID,
			swap.original,
			swap.origName,
			opts,
			deadline,
			progress,
		)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func waitForVerifyTick(
	ctx context.Context,
	ticker *time.Ticker,
) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ticker.C:
		return nil
	}
}

func (s *sdkClient) handleVerifyTermination(
	ctx context.Context,
	swap swapContext,
) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		logging.Get().
			Warn().
			Str("new", swap.newID).
			Msg("verification timed out; rolling back")
	} else {
		// Cancellation (e.g. shutdown) also needs to leave the system consistent.
		logging.Get().
			Warn().
			Str("new", swap.newID).
			Msg("verification canceled; rolling back")
	}
	// ctx is already expired here, so every Docker call made with it would
	// fail immediately. Roll back on a fresh, bounded context.
	return s.rollbackWithFreshContext(ctx, swap.newID, swap.original, swap.origName)
}

// evaluateNewContainerState inspects the container and returns (done, error).
// done == true indicates verification succeeded (old removed or success
// returned).
// evaluateNewContainerState moved to verify_helpers.go

// verify-related helpers moved to verify_actions.go
func (s *sdkClient) RemoveImage(ctx context.Context, imageID string) error {
	logging.Get().
		Info().
		Str("image", imageID).
		Msg("removing image")
	removeOpts := client.ImageRemoveOptions{Force: false, PruneChildren: false}
	_, err := s.cli.ImageRemove(ctx, imageID, removeOpts)
	if err != nil {
		logging.Get().
			Error().
			Err(err).
			Str("image", imageID).
			Msg("failed removing image")
		return fmt.Errorf("remove image %s: %w", imageID, err)
	}
	logging.Get().
		Info().
		Str("image", imageID).
		Msg("removed image")
	return nil
}
