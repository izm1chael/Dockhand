package daemon

import (
	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/registryauth"
	"github.com/dockhand/dockhand/internal/semver"
)

// registryKeychain adapts Dockhand's registry credentials to the keychain
// interface used by the semver resolver, so tag listing authenticates per
// registry exactly like image pulls do.
type registryKeychain struct {
	credentials registryauth.Config
}

// Resolve returns the credential configured for the registry of resource, or
// anonymous access when none is configured.
func (k registryKeychain) Resolve(resource authn.Resource) (authn.Authenticator, error) {
	cred, ok := k.credentials.Lookup(resource.RegistryStr())
	if !ok {
		return authn.Anonymous, nil
	}
	return &authn.Basic{Username: cred.Username, Password: cred.Password}, nil
}

// newResolver builds the semver resolver for cfg. Per-registry credentials and
// the legacy global pair are both supplied through the keychain; without any
// credentials the default Docker keychain is kept.
func newResolver(cfg *config.Config) *semver.Resolver {
	credentials := cfg.RegistryCredentials()
	if len(credentials.Credentials) == 0 && credentials.Legacy == (registryauth.Credential{}) {
		return semver.NewResolver()
	}
	return semver.NewResolverWithKeychain(registryKeychain{credentials: credentials})
}
