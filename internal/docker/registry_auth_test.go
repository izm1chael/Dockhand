package docker

import (
	"context"
	"testing"

	"github.com/dockhand/dockhand/internal/registryauth"
	"github.com/moby/moby/client"
)

func TestRegistryHost(t *testing.T) {
	tests := []struct {
		image string
		want  string
	}{
		{"nginx:latest", "index.docker.io"},
		{"library/nginx", "index.docker.io"},
		{"docker.io/library/nginx:1.25", "index.docker.io"},
		{"registry-1.docker.io/library/nginx", "registry-1.docker.io"},
		{"ghcr.io/org/app:v1", "ghcr.io"},
		{"localhost:5000/app", "localhost:5000"},
		{"registry.example.com:5000/ns/app@sha256:abc", "registry.example.com:5000"},
		{"not a valid reference", "docker.io"},
	}
	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			if got := registryHost(tt.image); got != tt.want {
				t.Fatalf("registryHost(%q) = %q, want %q", tt.image, got, tt.want)
			}
		})
	}
}

func TestPullImageSelectsRegistryCredential(t *testing.T) {
	ghcr := registryauth.Credential{Username: "gh", Password: "ghtoken"}
	hub := registryauth.Credential{Username: "hub", Password: "hubpass"}
	legacy := registryauth.Credential{Username: "legacy", Password: "legacypass"}
	auth := registryauth.Config{
		Credentials: map[string]registryauth.Credential{
			"ghcr.io":   ghcr,
			"docker.io": hub,
		},
		Legacy: legacy,
	}

	tests := []struct {
		name  string
		image string
		want  registryauth.Credential
	}{
		{"explicit host", "ghcr.io/org/app:1.0", ghcr},
		{"docker hub alias", "nginx:latest", hub},
		{"docker hub explicit", "docker.io/library/nginx", hub},
		{"legacy fallback", "quay.io/org/app:1.0", legacy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeDockerAPI{}
			s := &sdkClient{cli: fake, registryAuth: auth}
			if _, _, err := s.PullImage(context.Background(), tt.image); err != nil {
				t.Fatalf("PullImage(%q): %v", tt.image, err)
			}
			if len(fake.pullAuths) != 1 {
				t.Fatalf("expected one pull, got %d", len(fake.pullAuths))
			}
			if got, want := fake.pullAuths[0], registryauth.AuthHeader(tt.want); got != want {
				t.Fatalf("pull auth for %q = %q, want %q", tt.image, got, want)
			}
		})
	}
}

func TestPullImageNoCredentialsSendsEmptyAuth(t *testing.T) {
	fake := &fakeDockerAPI{}
	s := &sdkClient{cli: fake}
	if _, _, err := s.PullImage(context.Background(), "ghcr.io/org/app:1.0"); err != nil {
		t.Fatalf("PullImage: %v", err)
	}
	if len(fake.pullAuths) != 1 || fake.pullAuths[0] != "" {
		t.Fatalf("expected empty registry auth, got %#v", fake.pullAuths)
	}
}

func TestNewClientForHostNormalizesHost(t *testing.T) {
	cli, err := NewClientForHost("/var/run/docker.sock", "", "", true)
	if err != nil {
		t.Fatalf("NewClientForHost: %v", err)
	}
	s := cli.(*sdkClient)
	sdk := s.cli.(*client.Client)
	if got, want := sdk.DaemonHost(), "unix:///var/run/docker.sock"; got != want {
		t.Fatalf("DaemonHost() = %q, want %q", got, want)
	}

	if _, err := NewClientForHost("not-an-endpoint", "", "", true); err == nil {
		t.Fatal("expected an invalid host to be rejected")
	}
}

func TestNewClientForHostEmptyHostUsesEnv(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:2375")
	cli, err := NewClientForHost("", "", "", true)
	if err != nil {
		t.Fatalf("NewClientForHost: %v", err)
	}
	s := cli.(*sdkClient)
	sdk := s.cli.(*client.Client)
	if got, want := sdk.DaemonHost(), "tcp://127.0.0.1:2375"; got != want {
		t.Fatalf("DaemonHost() = %q, want %q", got, want)
	}
}
