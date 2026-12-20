package config

import (
	"fmt"

	"github.com/dockhand/dockhand/internal/endpoint"
)

// EffectiveDockerHosts returns the daemon endpoints Dockhand should manage.
//
// When DockerHosts is empty the default endpoint chosen by
// endpoint.DefaultHost(env) is used, so DOCKER_HOST, PODMAN_HOST and rootless
// sockets are honoured. An empty entry in a configured list also means "use
// the default endpoint", matching the historical behavior of an empty host
// string. Every entry is normalized through endpoint.Normalize; order and
// duplicates are preserved.
func (c *Config) EffectiveDockerHosts(env map[string]string) ([]endpoint.Endpoint, error) {
	if len(c.DockerHosts) == 0 {
		return []endpoint.Endpoint{endpoint.DefaultHost(env)}, nil
	}
	hosts := make([]endpoint.Endpoint, 0, len(c.DockerHosts))
	for i, raw := range c.DockerHosts {
		var (
			e   endpoint.Endpoint
			err error
		)
		if raw == "" {
			e = endpoint.DefaultHost(env)
		} else {
			e, err = endpoint.Normalize(raw)
		}
		if err != nil {
			return nil, fmt.Errorf("docker_hosts[%d]: %w", i, err)
		}
		hosts = append(hosts, e)
	}
	return hosts, nil
}

// EffectiveHostSocketPath returns the host path of the daemon socket that the
// self-update worker bind-mounts. A HostSocketPath that differs from
// DefaultHostSocketPath is treated as explicitly configured and wins.
// Otherwise the socket path of the first local Unix endpoint is used,
// falling back to HostSocketPath or DefaultHostSocketPath.
func (c *Config) EffectiveHostSocketPath(hosts []endpoint.Endpoint) string {
	if c.HostSocketPath != "" && c.HostSocketPath != DefaultHostSocketPath {
		return c.HostSocketPath
	}
	for _, e := range hosts {
		if p, ok := endpoint.SocketPath(e); ok {
			return p
		}
	}
	if c.HostSocketPath != "" {
		return c.HostSocketPath
	}
	return DefaultHostSocketPath
}
