package config_test

import (
	"strings"
	"testing"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/endpoint"
)

func TestEffectiveDockerHosts(t *testing.T) {
	podman := endpoint.Endpoint{Scheme: endpoint.SchemeUnix, Address: "/run/user/1000/podman/podman.sock", IsLocal: true}
	tests := []struct {
		name    string
		hosts   []string
		env     map[string]string
		want    []endpoint.Endpoint
		wantErr string
	}{
		{
			name: "default docker socket",
			env:  map[string]string{},
			want: []endpoint.Endpoint{{Scheme: endpoint.SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true}},
		},
		{
			name: "DOCKER_HOST wins over PODMAN_HOST",
			env: map[string]string{
				"DOCKER_HOST": "tcp://127.0.0.1:2375",
				"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock",
			},
			want: []endpoint.Endpoint{{Scheme: endpoint.SchemeTCP, Address: "127.0.0.1:2375", IsLocal: true}},
		},
		{
			name: "podman rootless fallback",
			env:  map[string]string{"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock"},
			want: []endpoint.Endpoint{podman},
		},
		{
			name:  "configured hosts are normalized",
			hosts: []string{"/var/run/docker.sock", "unix:///run/user/1000/docker.sock", "tcp://127.0.0.1:2375"},
			want: []endpoint.Endpoint{
				{Scheme: endpoint.SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
				{Scheme: endpoint.SchemeUnix, Address: "/run/user/1000/docker.sock", IsLocal: true},
				{Scheme: endpoint.SchemeTCP, Address: "127.0.0.1:2375", IsLocal: true},
			},
		},
		{
			name:  "empty entry uses default endpoint",
			hosts: []string{""},
			env:   map[string]string{"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock"},
			want:  []endpoint.Endpoint{podman},
		},
		{
			name:    "invalid configured host",
			hosts:   []string{"unix:///ok.sock", "not-an-endpoint"},
			wantErr: "docker_hosts[1]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.DockerHosts = tt.hosts
			got, err := cfg.EffectiveDockerHosts(tt.env)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("EffectiveDockerHosts error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("EffectiveDockerHosts: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d hosts %#v, want %d %#v", len(got), got, len(tt.want), tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("host %d = %#v, want %#v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestEffectiveDockerHostsDetectsPodmanRootless(t *testing.T) {
	cfg := config.DefaultConfig()
	hosts, err := cfg.EffectiveDockerHosts(map[string]string{
		"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock",
	})
	if err != nil {
		t.Fatalf("EffectiveDockerHosts: %v", err)
	}
	if len(hosts) != 1 {
		t.Fatalf("got %d hosts, want 1", len(hosts))
	}
	if !endpoint.IsPodman(hosts[0]) || !endpoint.IsRootless(hosts[0]) {
		t.Fatalf("expected podman rootless endpoint, got %#v", hosts[0])
	}
}

func TestEffectiveHostSocketPath(t *testing.T) {
	podman := endpoint.Endpoint{Scheme: endpoint.SchemeUnix, Address: "/run/user/1000/podman/podman.sock", IsLocal: true}
	tcp := endpoint.Endpoint{Scheme: endpoint.SchemeTCP, Address: "127.0.0.1:2375", IsLocal: true}

	cfg := config.DefaultConfig()
	if got := cfg.EffectiveHostSocketPath([]endpoint.Endpoint{podman}); got != podman.Address {
		t.Fatalf("derived socket path = %q, want %q", got, podman.Address)
	}
	if got := cfg.EffectiveHostSocketPath([]endpoint.Endpoint{tcp}); got != config.DefaultHostSocketPath {
		t.Fatalf("socket path for TCP-only hosts = %q, want %q", got, config.DefaultHostSocketPath)
	}

	cfg.HostSocketPath = "/custom/docker.sock"
	if got := cfg.EffectiveHostSocketPath([]endpoint.Endpoint{podman}); got != "/custom/docker.sock" {
		t.Fatalf("explicit socket path overridden: %q", got)
	}

	cfg = config.DefaultConfig()
	cfg.HostSocketPath = ""
	if got := cfg.EffectiveHostSocketPath(nil); got != config.DefaultHostSocketPath {
		t.Fatalf("fallback socket path = %q, want %q", got, config.DefaultHostSocketPath)
	}
}
