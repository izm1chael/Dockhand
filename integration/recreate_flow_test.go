package integration

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/docker"
)

// These integration tests exercise the real recreate -> verify -> rollback
// flow against a Docker daemon. They are skipped by default. To run them:
//
//	RUN_DOCKER_INTEGRATION=1 go test ./integration -run TestRecreateContainer -v -timeout 15m
//
// They only need the alpine image (pulled on demand) and a working Docker CLI.

const (
	alpineImage    = "alpine"
	verifyInterval = 100 * time.Millisecond
)

// requireDockerIntegration skips the test unless RUN_DOCKER_INTEGRATION=1 and
// points Dockhand's persistent state at a per-test temp directory so rename
// records never leak into the working tree.
func requireDockerIntegration(t *testing.T) {
	t.Helper()
	if os.Getenv("RUN_DOCKER_INTEGRATION") != "1" {
		t.Skip("skipping integration test; set RUN_DOCKER_INTEGRATION=1 to enable")
	}
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())
}

// dockerCmd runs the docker CLI and returns trimmed combined output.
func dockerCmd(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// mustDocker runs the docker CLI and fails the test on error.
func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := dockerCmd(t.Context(), args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// ensureAlpineImage makes sure the alpine image is present locally, pulling it
// only when it is missing.
func ensureAlpineImage(t *testing.T) {
	t.Helper()
	if _, err := dockerCmd(t.Context(), "image", "inspect", alpineImage); err == nil {
		return
	}
	if out, err := dockerCmd(t.Context(), "pull", alpineImage); err != nil {
		t.Fatalf("docker pull %s: %v\n%s", alpineImage, err, out)
	}
}

// uniqueContainerName returns a name that is unique across runs and registers
// a cleanup that removes every container whose name starts with it (the
// original, any renamed "-old-" leftovers and helper containers).
func uniqueContainerName(t *testing.T, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("dockhand-it-%s-%d-%d", prefix, os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() { removeContainersWithPrefix(t, name) })
	return name
}

// removeContainersWithPrefix force-removes all containers whose name starts
// with prefix. It uses its own context because t.Context is already canceled
// when cleanup functions run.
func removeContainersWithPrefix(t *testing.T, prefix string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := dockerCmd(ctx, "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return
	}
	for _, name := range strings.Split(out, "\n") {
		if strings.HasPrefix(name, prefix) {
			_, _ = dockerCmd(ctx, "rm", "-f", name)
		}
	}
}

// startContainer runs a detached container with the given docker run arguments.
func startContainer(t *testing.T, name string, runArgs ...string) {
	t.Helper()
	args := append([]string{"run", "-d", "--name", name}, runArgs...)
	mustDocker(t, args...)
}

// containerID returns the full ID of the named container.
func containerID(t *testing.T, name string) string {
	t.Helper()
	return mustDocker(t, "inspect", "-f", "{{.Id}}", name)
}

// newDockerClient returns the exported SDK-backed client.
func newDockerClient(t *testing.T) docker.Client {
	t.Helper()
	cli, err := docker.NewClient()
	if err != nil {
		t.Fatalf("create Docker client: %v", err)
	}
	return cli
}

// assertSingleRunningContainer verifies that exactly one container exists
// under the given name (no renamed leftovers) and that it is running.
func assertSingleRunningContainer(t *testing.T, name string) {
	t.Helper()
	out := mustDocker(t, "ps", "-a", "--format", "{{.Names}}")
	var matching []string
	for _, n := range strings.Split(out, "\n") {
		if n == name || strings.HasPrefix(n, name+"-") {
			matching = append(matching, n)
		}
	}
	if len(matching) != 1 || matching[0] != name {
		t.Fatalf("expected exactly one container named %q, found %v", name, matching)
	}
	if running := mustDocker(t, "inspect", "-f", "{{.State.Running}}", name); running != "true" {
		t.Fatalf("expected container %q to be running, got %q", name, running)
	}
}

// freeHostPort asks the kernel for a free TCP port on the loopback interface.
func freeHostPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find free host port: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// TestRecreateContainerKeepsPublishedPort recreates a container that publishes
// a host port. The old container has to be stopped before the replacement
// starts, otherwise Docker refuses to allocate the already-bound port.
func TestRecreateContainerKeepsPublishedPort(t *testing.T) {
	requireDockerIntegration(t)
	ensureAlpineImage(t)

	name := uniqueContainerName(t, "recreate-port")
	port := freeHostPort(t)
	startContainer(t, name,
		"-p", fmt.Sprintf("127.0.0.1:%d:80", port),
		alpineImage, "sleep", "300",
	)
	oldID := containerID(t, name)

	cli := newDockerClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	err := cli.RecreateContainer(ctx, docker.Container{ID: oldID}, alpineImage, docker.RecreateOptions{
		VerifyTimeout:  30 * time.Second,
		VerifyInterval: verifyInterval,
	})
	if err != nil {
		t.Fatalf("RecreateContainer with published port: %v", err)
	}

	assertSingleRunningContainer(t, name)

	want := fmt.Sprintf("127.0.0.1:%d", port)
	if got := mustDocker(t, "port", name, "80/tcp"); got != want {
		t.Fatalf("published port after recreate = %q, want %q", got, want)
	}

	// The host port must still belong to the recreated container: a probe
	// container publishing the same port has to be rejected.
	out, err := dockerCmd(t.Context(), "run", "-d", "--rm", "--name", name+"-portprobe",
		"-p", fmt.Sprintf("127.0.0.1:%d:80", port), alpineImage, "sleep", "1")
	if err == nil {
		t.Fatalf("host port %d was released by the recreate (probe started: %s)", port, out)
	}
}

// TestRecreateContainerRollsBackOnUnhealthyReplacement recreates a container
// whose inherited Docker healthcheck always fails. Verification must fail and
// roll back to the original container instead of leaving the unhealthy
// replacement behind.
func TestRecreateContainerRollsBackOnUnhealthyReplacement(t *testing.T) {
	requireDockerIntegration(t)
	ensureAlpineImage(t)

	name := uniqueContainerName(t, "recreate-rollback")
	startContainer(t, name,
		"--health-cmd", "exit 1",
		"--health-interval", "1s",
		"--health-retries", "1",
		alpineImage, "sleep", "300",
	)
	oldID := containerID(t, name)

	cli := newDockerClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	err := cli.RecreateContainer(ctx, docker.Container{ID: oldID}, alpineImage, docker.RecreateOptions{
		VerifyTimeout:  30 * time.Second,
		VerifyInterval: verifyInterval,
	})
	if err == nil {
		t.Fatalf("expected RecreateContainer to fail when the replacement is unhealthy")
	}
	t.Logf("RecreateContainer returned the expected error: %v", err)

	// The original container must be back under its name and running, and no
	// replacement (or renamed leftover) may remain.
	assertSingleRunningContainer(t, name)
	if got := containerID(t, name); got != oldID {
		t.Fatalf("expected original container %s restored as %q, got %s", oldID, name, got)
	}
}

// TestRecreateContainerSucceedsWithoutHealthcheck covers the plain path: no
// healthcheck configured, so verification relies on the stabilization window
// before declaring success.
func TestRecreateContainerSucceedsWithoutHealthcheck(t *testing.T) {
	requireDockerIntegration(t)
	ensureAlpineImage(t)

	name := uniqueContainerName(t, "recreate-nohealth")
	startContainer(t, name, alpineImage, "sleep", "300")
	oldID := containerID(t, name)

	cli := newDockerClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	started := time.Now()
	err := cli.RecreateContainer(ctx, docker.Container{ID: oldID}, alpineImage, docker.RecreateOptions{
		VerifyTimeout:  30 * time.Second,
		VerifyInterval: verifyInterval,
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("RecreateContainer without a healthcheck: %v", err)
	}
	// Success must come after the stabilization window, not on the first tick.
	if elapsed < 2*time.Second {
		t.Fatalf("expected recreate to wait for the stabilization window, returned after %v", elapsed)
	}
	t.Logf("recreate without healthcheck succeeded after %v", elapsed)

	assertSingleRunningContainer(t, name)
}
