package daemon

import (
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"

	"github.com/dockhand/dockhand/internal/registryauth"
)

func resolveRegistry(t *testing.T, k registryKeychain, registry string) (authn.Authenticator, bool) {
	t.Helper()
	repo, err := name.NewRepository(registry + "/team/app")
	if err != nil {
		t.Fatalf("NewRepository(%q): %v", registry, err)
	}
	auth, err := k.Resolve(repo)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", registry, err)
	}
	return auth, true
}

func TestRegistryKeychainResolve(t *testing.T) {
	k := registryKeychain{credentials: registryauth.Config{
		Credentials: map[string]registryauth.Credential{
			"ghcr.io": {Username: "alice", Password: "token"},
		},
		Legacy: registryauth.Credential{Username: "legacy", Password: "secret"},
	}}

	auth, _ := resolveRegistry(t, k, "ghcr.io")
	basic, ok := auth.(*authn.Basic)
	if !ok || basic.Username != "alice" || basic.Password != "token" {
		t.Fatalf("ghcr.io resolved to %#v, want the per-registry credential", auth)
	}

	auth, _ = resolveRegistry(t, k, "quay.io")
	basic, ok = auth.(*authn.Basic)
	if !ok || basic.Username != "legacy" || basic.Password != "secret" {
		t.Fatalf("quay.io resolved to %#v, want the legacy credential", auth)
	}

	noFallback := registryKeychain{credentials: registryauth.Config{}}
	auth, _ = resolveRegistry(t, noFallback, "quay.io")
	if auth != authn.Anonymous {
		t.Fatalf("expected anonymous access without credentials, got %#v", auth)
	}
}

func TestRegistryKeychainDockerHubAliases(t *testing.T) {
	k := registryKeychain{credentials: registryauth.Config{
		Credentials: map[string]registryauth.Credential{
			"registry-1.docker.io": {Username: "docker", Password: "hub"},
		},
	}}
	auth, _ := resolveRegistry(t, k, "index.docker.io")
	basic, ok := auth.(*authn.Basic)
	if !ok || basic.Username != "docker" || basic.Password != "hub" {
		t.Fatalf("docker hub alias resolved to %#v, want the registry-1 credential", auth)
	}
}
