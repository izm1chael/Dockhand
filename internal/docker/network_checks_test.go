package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

func TestGetContainerIPPrefersPrimaryNetwork(t *testing.T) {
	s := &sdkClient{}
	st := containertypes.InspectResponse{
		HostConfig: &containertypes.HostConfig{NetworkMode: "frontend"},
		NetworkSettings: &containertypes.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"backend":  {IPAddress: netip.MustParseAddr("10.0.1.5")},
				"frontend": {IPAddress: netip.MustParseAddr("10.0.0.5")},
			},
		},
	}
	if got := s.getContainerIP(st); got != "10.0.0.5" {
		t.Fatalf("expected primary network IP 10.0.0.5, got %q", got)
	}
}

func TestGetContainerIPDeterministicFallback(t *testing.T) {
	s := &sdkClient{}
	st := containertypes.InspectResponse{
		HostConfig: &containertypes.HostConfig{NetworkMode: "bridge"},
		NetworkSettings: &containertypes.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"zzz": {IPAddress: netip.MustParseAddr("10.0.0.2")},
				"aaa": {IPAddress: netip.MustParseAddr("10.0.0.1")},
				"mid": {},
			},
		},
	}
	for i := 0; i < 10; i++ {
		if got := s.getContainerIP(st); got != "10.0.0.1" {
			t.Fatalf("expected deterministic first IP 10.0.0.1, got %q on iteration %d", got, i)
		}
	}
}

func TestGetContainerIPHostAndContainerModes(t *testing.T) {
	s := &sdkClient{}
	networks := map[string]*network.EndpointSettings{"bridge": {IPAddress: netip.MustParseAddr("10.0.0.5")}}
	for _, mode := range []string{"host", "container:abc", "none"} {
		st := containertypes.InspectResponse{
			HostConfig:      &containertypes.HostConfig{NetworkMode: containertypes.NetworkMode(mode)},
			NetworkSettings: &containertypes.NetworkSettings{Networks: networks},
		}
		if got := s.getContainerIP(st); got != "" {
			t.Fatalf("expected no container IP for network mode %q, got %q", mode, got)
		}
	}
}

func TestRunNetworkHealthcheckSkipsSharedNetworkModes(t *testing.T) {
	s := &sdkClient{}
	for _, mode := range []string{"host", "container:abc", "none"} {
		st := containertypes.InspectResponse{
			HostConfig:      &containertypes.HostConfig{NetworkMode: containertypes.NetworkMode(mode)},
			Config:          &containertypes.Config{Labels: map[string]string{"dockhand.check.http": "http://localhost:8080"}},
			NetworkSettings: &containertypes.NetworkSettings{},
		}
		err := s.runNetworkHealthcheck(context.Background(), st, time.Now().Add(time.Second), 10*time.Millisecond)
		if err != nil {
			t.Fatalf("expected shared network mode %q to skip the check, got %v", mode, err)
		}
	}
}

func TestHTTPCheckTarget(t *testing.T) {
	cases := []struct {
		name     string
		target   string
		ip       string
		wantHost string
		wantDial string
		wantErr  bool
	}{
		{name: "https default port", target: "https://example.com/path", ip: "10.0.0.5", wantHost: "example.com", wantDial: "10.0.0.5:443"},
		{name: "http default port", target: "http://example.com", ip: "10.0.0.5", wantHost: "example.com", wantDial: "10.0.0.5:80"},
		{name: "explicit port", target: "https://example.com:8443/x", ip: "10.0.0.5", wantHost: "example.com:8443", wantDial: "10.0.0.5:8443"},
		{name: "ipv6 container ip", target: "https://example.com", ip: "fd00::1", wantHost: "example.com", wantDial: "[fd00::1]:443"},
		{name: "no scheme", target: "example.com", ip: "10.0.0.5", wantErr: true},
		{name: "unsupported scheme", target: "ftp://example.com", ip: "10.0.0.5", wantErr: true},
		{name: "malformed url", target: "http://[::1", ip: "10.0.0.5", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, dial, err := httpCheckTarget(tc.target, tc.ip)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tc.target)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if u.Host != tc.wantHost {
				t.Fatalf("expected request host %q to be preserved, got %q", tc.wantHost, u.Host)
			}
			if dial != tc.wantDial {
				t.Fatalf("expected dial address %q, got %q", tc.wantDial, dial)
			}
		})
	}
}

func TestHTTPCheckKeepsOriginalHostHeader(t *testing.T) {
	var gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	target := "http://virtual.example:" + u.Port() + "/health"
	s := &sdkClient{}
	check, err := s.buildHTTPCheck(context.Background(), target, "127.0.0.1")
	if err != nil {
		t.Fatalf("buildHTTPCheck: %v", err)
	}
	if err := check(); err != nil {
		t.Fatalf("expected check to succeed against local server, got %v", err)
	}
	wantHost := "virtual.example:" + u.Port()
	if gotHost != wantHost {
		t.Fatalf("expected Host header %q, got %q", wantHost, gotHost)
	}
}

func TestPollNetworkSleepIsContextAware(t *testing.T) {
	s := &sdkClient{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.pollNetwork(ctx, "tcp", "1", "127.0.0.1", time.Now().Add(5*time.Second), 10*time.Second)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected pollNetwork to return an error after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatalf("pollNetwork did not return after cancellation; interval sleep is not context-aware")
	}
}
