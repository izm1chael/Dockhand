package integration

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// This integration test is skipped by default. To run it locally, set
// RUN_DOCKER_INTEGRATION=1 in your environment. It requires Docker to be
// available on the host where the test runs.
func TestImageContainsCACerts(t *testing.T) {
	if os.Getenv("RUN_DOCKER_INTEGRATION") != "1" {
		t.Skip("skipping integration test; set RUN_DOCKER_INTEGRATION=1 to enable")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	// The Docker build context is the repository root, one level above this
	// package directory (go test runs with the package directory as cwd).
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	const (
		imageTag      = "dockhand:smoke"
		containerName = "dockhand-smoke-test"
	)

	// Build the image
	build := exec.CommandContext(ctx, "docker", "build", "-t", imageTag, repoRoot)
	build.Stdout = os.Stdout
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("docker build failed: %v", err)
	}

	// The final image is distroless and has no shell, so we cannot exec into
	// it. Instead create a container and inspect the exported filesystem.
	remove := exec.CommandContext(ctx, "docker", "rm", "-f", containerName)
	_ = remove.Run() // clean up any leftover container from a previous run
	defer func() { _ = exec.CommandContext(ctx, "docker", "rm", "-f", containerName).Run() }()

	create := exec.CommandContext(ctx, "docker", "create", "--name", containerName, imageTag)
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("docker create failed: %v - output: %s", err, string(out))
	}

	export := exec.CommandContext(ctx, "docker", "export", containerName)
	stdout, err := export.StdoutPipe()
	if err != nil {
		t.Fatalf("docker export stdout: %v", err)
	}
	export.Stderr = os.Stderr
	if err := export.Start(); err != nil {
		t.Fatalf("docker export start: %v", err)
	}

	found, scanErr := containsEntry(stdout, "etc/ssl/certs/ca-certificates.crt")
	if scanErr != nil {
		t.Fatalf("reading exported filesystem: %v", scanErr)
	}
	if err := export.Wait(); err != nil {
		t.Fatalf("docker export failed: %v", err)
	}
	if !found {
		t.Fatalf("expected %s in the image filesystem", "etc/ssl/certs/ca-certificates.crt")
	}
}

// containsEntry reports whether the tar stream contains a regular file at
// the given path. It always consumes the stream to EOF so the writer is never
// blocked on an unread pipe.
func containsEntry(r io.Reader, path string) (bool, error) {
	tr := tar.NewReader(r)
	found := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return false, fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Name == path && hdr.Typeflag == tar.TypeReg {
			found = true
		}
	}
}
