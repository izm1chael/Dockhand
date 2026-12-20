package endpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		raw     string
		want    Endpoint
		wantErr string
	}{
		// Accepted forms.
		{
			name: "unix url",
			raw:  "unix:///var/run/docker.sock",
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},
		{
			name: "bare absolute path",
			raw:  "/var/run/docker.sock",
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},
		{
			name: "unix two slash shorthand",
			raw:  "unix://var/run/docker.sock",
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},
		{
			name: "unix path is cleaned",
			raw:  "unix:///var/run/../run/docker.sock/",
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},
		{
			name: "rootless docker",
			raw:  "unix:///run/user/1000/docker.sock",
			want: Endpoint{Scheme: SchemeUnix, Address: "/run/user/1000/docker.sock", IsLocal: true},
		},
		{
			name: "rootless podman",
			raw:  "unix:///run/user/1000/podman/podman.sock",
			want: Endpoint{Scheme: SchemeUnix, Address: "/run/user/1000/podman/podman.sock", IsLocal: true},
		},
		{
			name: "tcp",
			raw:  "tcp://host:2375",
			want: Endpoint{Scheme: SchemeTCP, Address: "host:2375"},
		},
		{
			name: "tcp loopback ip",
			raw:  "tcp://127.0.0.1:2375",
			want: Endpoint{Scheme: SchemeTCP, Address: "127.0.0.1:2375", IsLocal: true},
		},
		{
			name: "tcp loopback ipv6",
			raw:  "tcp://[::1]:2375",
			want: Endpoint{Scheme: SchemeTCP, Address: "[::1]:2375", IsLocal: true},
		},
		{
			name: "tcp localhost",
			raw:  "tcp://localhost:2375",
			want: Endpoint{Scheme: SchemeTCP, Address: "localhost:2375", IsLocal: true},
		},
		{
			name: "tcp trailing slash",
			raw:  "tcp://host:2375/",
			want: Endpoint{Scheme: SchemeTCP, Address: "host:2375"},
		},
		{
			name: "http",
			raw:  "http://localhost:2375",
			want: Endpoint{Scheme: SchemeHTTP, Address: "localhost:2375", IsLocal: true},
		},
		{
			name: "https remote",
			raw:  "https://registry.example.com",
			want: Endpoint{Scheme: SchemeHTTPS, Address: "registry.example.com"},
		},
		{
			name: "ssh",
			raw:  "ssh://user@example.com",
			want: Endpoint{Scheme: SchemeSSH, Address: "user@example.com"},
		},
		{
			name: "ssh with port",
			raw:  "ssh://user@example.com:2222",
			want: Endpoint{Scheme: SchemeSSH, Address: "user@example.com:2222"},
		},
		{
			name: "npipe",
			raw:  "npipe:////./pipe/docker_engine",
			want: Endpoint{Scheme: SchemeNpipe, Address: "//./pipe/docker_engine", IsLocal: true},
		},
		{
			name: "npipe two slash shorthand",
			raw:  "npipe://./pipe/docker_engine",
			want: Endpoint{Scheme: SchemeNpipe, Address: "//./pipe/docker_engine", IsLocal: true},
		},
		{
			name: "whitespace is trimmed",
			raw:  "  unix:///var/run/docker.sock \n",
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},

		// Rejected forms.
		{name: "empty", raw: "", wantErr: "empty endpoint"},
		{name: "blank", raw: "   ", wantErr: "empty endpoint"},
		{name: "relative bare path", raw: "var/run/docker.sock", wantErr: "missing scheme"},
		{name: "bare name", raw: "docker.sock", wantErr: "missing scheme"},
		{name: "unix without path", raw: "unix://", wantErr: "requires a socket path"},
		{name: "unix opaque path", raw: "unix:relative.sock", wantErr: "missing scheme"},
		{name: "npipe without path", raw: "npipe://", wantErr: "requires a pipe path"},
		{name: "tcp without host", raw: "tcp://", wantErr: "requires a host"},
		{name: "tcp empty host with port", raw: "tcp://:2375", wantErr: "requires a host"},
		{name: "http without host", raw: "http://", wantErr: "requires a host"},
		{name: "https without host", raw: "https://", wantErr: "requires a host"},
		{name: "ssh without host", raw: "ssh://", wantErr: "requires a host"},
		{name: "ssh user without host", raw: "ssh://user@", wantErr: "requires a host"},
		{name: "unsupported scheme", raw: "ftp://host", wantErr: "unsupported scheme"},
		{name: "unknown scheme", raw: "foo://bar", wantErr: "unsupported scheme"},
		{name: "non numeric port", raw: "tcp://host:notaport", wantErr: "invalid port"},
		{name: "port out of range", raw: "tcp://host:99999", wantErr: "invalid port"},
		{name: "tcp with path", raw: "tcp://host:2375/some/path", wantErr: "must not have a path"},
		{name: "http with query", raw: "http://host:2375?x=1", wantErr: "query or fragment"},
		{name: "unix with fragment", raw: "unix:///var/run/docker.sock#frag", wantErr: "query or fragment"},
		{name: "tcp with user info", raw: "tcp://user:pass@host:2375", wantErr: "user info"},
		{name: "malformed ipv6", raw: "http://[::1", wantErr: "missing ']'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Normalize(tt.raw)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("Normalize(%q) = %#v, want error containing %q", tt.raw, got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Normalize(%q) error = %q, want it to contain %q", tt.raw, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("Normalize(%q) = %#v, want %#v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestDetectionHelpers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		endpoint     Endpoint
		wantPodman   bool
		wantRootless bool
		wantSocket   bool
	}{
		{
			name:       "docker socket",
			endpoint:   Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
			wantSocket: true,
		},
		{
			name:         "rootless docker",
			endpoint:     Endpoint{Scheme: SchemeUnix, Address: "/run/user/1000/docker.sock", IsLocal: true},
			wantRootless: true,
			wantSocket:   true,
		},
		{
			name:         "rootless podman",
			endpoint:     Endpoint{Scheme: SchemeUnix, Address: "/run/user/1000/podman/podman.sock", IsLocal: true},
			wantPodman:   true,
			wantRootless: true,
			wantSocket:   true,
		},
		{
			name:       "podman case insensitive",
			endpoint:   Endpoint{Scheme: SchemeUnix, Address: "/tmp/Podman/podman.sock", IsLocal: true},
			wantPodman: true,
			wantSocket: true,
		},
		{
			name:     "tcp named podman is not a podman socket",
			endpoint: Endpoint{Scheme: SchemeTCP, Address: "podman.example.com:2375"},
		},
		{
			name:     "npipe is not inspected",
			endpoint: Endpoint{Scheme: SchemeNpipe, Address: "//./pipe/podman_engine", IsLocal: true},
		},
		{
			name:     "ssh is never rootless",
			endpoint: Endpoint{Scheme: SchemeSSH, Address: "user@host"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsPodman(tt.endpoint); got != tt.wantPodman {
				t.Errorf("IsPodman(%#v) = %v, want %v", tt.endpoint, got, tt.wantPodman)
			}
			if got := IsRootless(tt.endpoint); got != tt.wantRootless {
				t.Errorf("IsRootless(%#v) = %v, want %v", tt.endpoint, got, tt.wantRootless)
			}
			socket, ok := SocketPath(tt.endpoint)
			if ok != tt.wantSocket {
				t.Errorf("SocketPath(%#v) ok = %v, want %v", tt.endpoint, ok, tt.wantSocket)
			}
			if ok && socket != tt.endpoint.Address {
				t.Errorf("SocketPath(%#v) = %q, want %q", tt.endpoint, socket, tt.endpoint.Address)
			}
			if !ok && socket != "" {
				t.Errorf("SocketPath(%#v) = %q, want empty", tt.endpoint, socket)
			}
		})
	}
}

func TestDefaultHost(t *testing.T) {
	t.Parallel()
	// XDG_RUNTIME_DIR containing only a podman socket.
	xdgPodman := t.TempDir()
	podmanSock := filepath.Join(xdgPodman, "podman", "podman.sock")
	if err := os.MkdirAll(filepath.Dir(podmanSock), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(podmanSock, nil, 0o600); err != nil {
		t.Fatalf("write socket placeholder: %v", err)
	}

	tests := []struct {
		name string
		env  func(t *testing.T) map[string]string
		want Endpoint
	}{
		{
			name: "nil env uses default socket",
			env:  func(*testing.T) map[string]string { return nil },
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},
		{
			name: "empty env uses default socket",
			env:  func(*testing.T) map[string]string { return map[string]string{} },
			want: Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true},
		},
		{
			name: "DOCKER_HOST wins over PODMAN_HOST",
			env: func(*testing.T) map[string]string {
				return map[string]string{
					"DOCKER_HOST": "tcp://127.0.0.1:2375",
					"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock",
				}
			},
			want: Endpoint{Scheme: SchemeTCP, Address: "127.0.0.1:2375", IsLocal: true},
		},
		{
			name: "DOCKER_HOST accepts bare path",
			env: func(*testing.T) map[string]string {
				return map[string]string{"DOCKER_HOST": "/custom/docker.sock"}
			},
			want: Endpoint{Scheme: SchemeUnix, Address: "/custom/docker.sock", IsLocal: true},
		},
		{
			name: "invalid DOCKER_HOST falls through to PODMAN_HOST",
			env: func(*testing.T) map[string]string {
				return map[string]string{
					"DOCKER_HOST": "not-an-endpoint",
					"PODMAN_HOST": "unix:///run/user/1000/podman/podman.sock",
				}
			},
			want: Endpoint{Scheme: SchemeUnix, Address: "/run/user/1000/podman/podman.sock", IsLocal: true},
		},
		{
			name: "XDG podman socket",
			env: func(*testing.T) map[string]string {
				return map[string]string{"XDG_RUNTIME_DIR": xdgPodman}
			},
			want: Endpoint{Scheme: SchemeUnix, Address: podmanSock, IsLocal: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := tt.env(t)
			if got := DefaultHost(env); got != tt.want {
				t.Errorf("DefaultHost(%v) = %#v, want %#v", env, got, tt.want)
			}
		})
	}
}

func TestDefaultHostXDGPreference(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, rel := range []string{"podman/podman.sock", "docker.sock"} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	got := DefaultHost(map[string]string{"XDG_RUNTIME_DIR": dir})
	want := Endpoint{Scheme: SchemeUnix, Address: filepath.Join(dir, "podman", "podman.sock"), IsLocal: true}
	if got != want {
		t.Errorf("DefaultHost() = %#v, want podman socket %#v", got, want)
	}

	// With only the docker socket present, that one is used.
	dockerOnly := t.TempDir()
	p := filepath.Join(dockerOnly, "docker.sock")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got = DefaultHost(map[string]string{"XDG_RUNTIME_DIR": dockerOnly})
	want = Endpoint{Scheme: SchemeUnix, Address: p, IsLocal: true}
	if got != want {
		t.Errorf("DefaultHost() = %#v, want docker socket %#v", got, want)
	}

	// A directory is not a socket.
	dirOnly := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirOnly, "docker.sock"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	got = DefaultHost(map[string]string{"XDG_RUNTIME_DIR": dirOnly})
	want = Endpoint{Scheme: SchemeUnix, Address: "/var/run/docker.sock", IsLocal: true}
	if got != want {
		t.Errorf("DefaultHost() = %#v, want default %#v", got, want)
	}
}
