package docker

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	containertypes "github.com/moby/moby/api/types/container"

	"github.com/dockhand/dockhand/internal/logging"
)

// getContainerIP returns a deterministic IP for a container. The container's
// primary network is preferred; otherwise the first non-empty IP sorted by
// network name is used. Host/container/none network modes have no container IP
// of their own and return "".
func (s *sdkClient) getContainerIP(st containertypes.InspectResponse) string {
	if st.NetworkSettings == nil {
		return ""
	}
	mode := containerNetworkMode(st)
	if sharedNetworkMode(mode) {
		// host/container/none: there is no container-owned IP to dial.
		return ""
	}
	networks := st.NetworkSettings.Networks
	if len(networks) > 0 {
		primary := mode
		if ep, ok := networks[primary]; ok && ep != nil && ep.IPAddress.IsValid() {
			return ep.IPAddress.String()
		}
		names := make([]string, 0, len(networks))
		for name := range networks {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if ep := networks[name]; ep != nil && ep.IPAddress.IsValid() {
				return ep.IPAddress.String()
			}
		}
	}
	return ""
}

// containerNetworkMode returns the container's network mode (e.g. "bridge",
// "host", "none", "container:<id>").
func containerNetworkMode(st containertypes.InspectResponse) string {
	if st.HostConfig == nil {
		return ""
	}
	return string(st.HostConfig.NetworkMode)
}

// sharedNetworkMode reports whether the container has no network namespace of
// its own, so an HTTP/TCP check against a container IP is meaningless.
func sharedNetworkMode(mode string) bool {
	return mode == "host" || mode == "none" || strings.HasPrefix(mode, "container:")
}

// runNetworkHealthcheck performs HTTP/TCP checks if configured via labels
func (s *sdkClient) runNetworkHealthcheck(ctx context.Context, st containertypes.InspectResponse, deadline time.Time, interval time.Duration) error {
	var httpTarget, tcpTarget string
	if st.Config != nil {
		httpTarget = st.Config.Labels["dockhand.check.http"]
		tcpTarget = st.Config.Labels["dockhand.check.tcp"]
	}
	if httpTarget == "" && tcpTarget == "" {
		return nil
	}

	mode := containerNetworkMode(st)
	if sharedNetworkMode(mode) {
		logging.Get().
			Info().
			Str("network_mode", mode).
			Msg("skipping HTTP/TCP healthcheck: container does not have its own network namespace")
		return nil
	}

	ip := s.getContainerIP(st)
	if httpTarget != "" {
		if ip == "" {
			return fmt.Errorf("http check requested but container has no IP address")
		}
		if err := s.pollNetwork(ctx, "http", httpTarget, ip, deadline, interval); err != nil {
			return err
		}
	}
	if tcpTarget != "" {
		if ip == "" {
			return fmt.Errorf("tcp check requested but container has no IP address")
		}
		return s.pollNetwork(ctx, "tcp", tcpTarget, ip, deadline, interval)
	}
	return nil
}

// pollNetwork loops until the check succeeds or deadline is exceeded
func (s *sdkClient) pollNetwork(ctx context.Context, mode, target, ip string, deadline time.Time, interval time.Duration) error {
	var checkFunc func() error
	var err error
	if mode == "tcp" {
		checkFunc, err = s.buildTCPCheck(ctx, target, ip)
		if err != nil {
			return err
		}
	} else {
		checkFunc, err = s.buildHTTPCheck(ctx, target, ip)
		if err != nil {
			return err
		}
	}

	// Loop until deadline
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkFunc(); err == nil {
			logging.Get().Info().Str("mode", mode).Msg("network healthcheck succeeded")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return fmt.Errorf("%s check timed out", mode)
}

// buildTCPCheck constructs a TCP check function for the given target/ip
func (s *sdkClient) buildTCPCheck(ctx context.Context, target, ip string) (func() error, error) {
	address := target
	if !strings.Contains(target, ":") {
		address = net.JoinHostPort(ip, target)
	} else {
		_, port, err := net.SplitHostPort(target)
		if err != nil {
			return nil, fmt.Errorf("invalid tcp target %q: %w", target, err)
		}
		address = net.JoinHostPort(ip, port)
	}
	check := func() error {
		d := net.Dialer{Timeout: 1 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", address)
		if err != nil {
			return err
		}
		_ = conn.Close()
		return nil
	}
	return check, nil
}

// httpCheckTarget validates an HTTP(S) target and returns the URL to request
// (host preserved for the Host header and TLS SNI) plus the address to dial
// (the container IP with the port implied by the URL scheme when omitted).
func httpCheckTarget(target, ip string) (*url.URL, string, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, "", fmt.Errorf("invalid url %q: %w", target, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, "", fmt.Errorf("invalid url %q: scheme and host are required", target)
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return nil, "", fmt.Errorf("unsupported url scheme %q", u.Scheme)
		}
	}
	return u, net.JoinHostPort(ip, port), nil
}

// buildHTTPCheck constructs an HTTP check that keeps the original host in the
// URL (so the Host header and TLS SNI stay correct) but dials the container IP.
func (s *sdkClient) buildHTTPCheck(ctx context.Context, target, ip string) (func() error, error) {
	u, dialAddr, err := httpCheckTarget(target, ip)
	if err != nil {
		return nil, err
	}
	finalURL := u.String()
	dialer := &net.Dialer{Timeout: 1 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, dialAddr)
		},
	}
	client := &http.Client{Transport: transport, Timeout: 1 * time.Second}

	check := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, finalURL, nil)
		if err != nil {
			return fmt.Errorf("build http request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return nil
		}
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return check, nil
}
