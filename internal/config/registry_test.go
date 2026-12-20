package config_test

import (
	"testing"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/registryauth"
)

func TestRegistryCredentialsPerRegistryWinsOverLegacy(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.RegistryUser = "legacy"
	cfg.RegistryPass = "legacypass"
	cfg.RegistryAuth = map[string]registryauth.Credential{
		"ghcr.io": {Username: "bob", Password: "token"},
	}

	auth := cfg.RegistryCredentials()
	if got, ok := auth.Lookup("ghcr.io"); !ok || got.Username != "bob" || got.Password != "token" {
		t.Fatalf("Lookup(ghcr.io) = %#v, %v; want per-registry credential", got, ok)
	}
	if got, ok := auth.Lookup("docker.io"); !ok || got.Username != "legacy" || got.Password != "legacypass" {
		t.Fatalf("Lookup(docker.io) = %#v, %v; want legacy fallback", got, ok)
	}
}

func TestRegistryCredentialsDockerHubAliases(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.RegistryAuth = map[string]registryauth.Credential{
		"docker.io": {Username: "hub", Password: "hubpass"},
	}
	auth := cfg.RegistryCredentials()
	for _, host := range []string{"docker.io", "index.docker.io", "registry-1.docker.io"} {
		if got, ok := auth.Lookup(host); !ok || got.Username != "hub" {
			t.Errorf("Lookup(%q) = %#v, %v; want docker.io credential", host, got, ok)
		}
	}
}

func TestRegistryCredentialsNoAuth(t *testing.T) {
	auth := config.DefaultConfig().RegistryCredentials()
	if _, ok := auth.Lookup("ghcr.io"); ok {
		t.Fatal("expected no credentials for a fresh config")
	}
}
