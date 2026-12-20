package config

import "github.com/dockhand/dockhand/internal/registryauth"

// RegistryCredentials returns the effective registry credentials: the
// per-registry entries parsed from DOCKHAND_REGISTRY_AUTH_<HOST> (stored in
// RegistryAuth) with RegistryUser/RegistryPass as the global fallback.
func (c *Config) RegistryCredentials() registryauth.Config {
	return registryauth.Config{
		Credentials: c.RegistryAuth,
		Legacy: registryauth.Credential{
			Username: c.RegistryUser,
			Password: c.RegistryPass,
		},
	}
}
