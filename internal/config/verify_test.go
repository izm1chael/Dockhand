package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultImageVerifySettings(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.VerifySignatures {
		t.Fatal("image signature verification must default to off")
	}
	if cfg.VerifyTimeout != 60*time.Second {
		t.Fatalf("expected a 60s default verify timeout, got %v", cfg.VerifyTimeout)
	}
}

func TestApplyEnvOverridesImageVerify(t *testing.T) {
	t.Setenv("DOCKHAND_VERIFY_SIGNATURES", "true")
	t.Setenv("DOCKHAND_COSIGN_IDENTITY", "alice@example.com")
	t.Setenv("DOCKHAND_COSIGN_ISSUER", "https://issuer.example")
	t.Setenv("DOCKHAND_COSIGN_PUBLIC_KEY", "/etc/dockhand/cosign.pub")
	t.Setenv("DOCKHAND_VERIFY_TIMEOUT", "90s")

	cfg := DefaultConfig()
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if !cfg.VerifySignatures {
		t.Fatal("expected DOCKHAND_VERIFY_SIGNATURES to enable verification")
	}
	if cfg.CosignIdentity != "alice@example.com" || cfg.CosignIssuer != "https://issuer.example" {
		t.Fatalf("unexpected cosign identity/issuer: %q %q", cfg.CosignIdentity, cfg.CosignIssuer)
	}
	if cfg.CosignPublicKey != "/etc/dockhand/cosign.pub" {
		t.Fatalf("unexpected cosign public key: %q", cfg.CosignPublicKey)
	}
	if cfg.VerifyTimeout != 90*time.Second {
		t.Fatalf("expected 90s verify timeout, got %v", cfg.VerifyTimeout)
	}
}

func TestApplyEnvOverridesImageVerifyInvalidValues(t *testing.T) {
	t.Run("bool", func(t *testing.T) {
		t.Setenv("DOCKHAND_VERIFY_SIGNATURES", "sometimes")
		if err := ApplyEnvOverrides(DefaultConfig()); err == nil {
			t.Fatal("expected an error for an invalid boolean")
		}
	})
	t.Run("duration", func(t *testing.T) {
		t.Setenv("DOCKHAND_VERIFY_TIMEOUT", "soon")
		if err := ApplyEnvOverrides(DefaultConfig()); err == nil {
			t.Fatal("expected an error for an invalid duration")
		}
	})
}

func TestValidateValuesImageVerify(t *testing.T) {
	valid := map[string]func(*Config){
		"public key": func(c *Config) {
			c.VerifySignatures = true
			c.CosignPublicKey = "/etc/dockhand/cosign.pub"
		},
		"identity and issuer": func(c *Config) {
			c.VerifySignatures = true
			c.CosignIdentity = "alice@example.com"
			c.CosignIssuer = "https://issuer.example"
		},
	}
	for name, mutate := range valid {
		t.Run("valid "+name, func(t *testing.T) {
			cfg := DefaultConfig()
			mutate(cfg)
			if err := cfg.ValidateValues(); err != nil {
				t.Fatalf("expected valid config: %v", err)
			}
		})
	}

	invalid := map[string]func(*Config){
		"nothing configured": func(c *Config) { c.VerifySignatures = true },
		"identity without issuer": func(c *Config) {
			c.VerifySignatures = true
			c.CosignIdentity = "alice@example.com"
		},
		"issuer without identity": func(c *Config) {
			c.VerifySignatures = true
			c.CosignIssuer = "https://issuer.example"
		},
		"blank public key": func(c *Config) {
			c.VerifySignatures = true
			c.CosignPublicKey = "  "
		},
	}
	for name, mutate := range invalid {
		t.Run("invalid "+name, func(t *testing.T) {
			cfg := DefaultConfig()
			mutate(cfg)
			if err := cfg.ValidateValues(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}

	// The trust policy is only required when verification is enabled.
	disabled := DefaultConfig()
	disabled.CosignIdentity = "alice@example.com"
	if err := disabled.ValidateValues(); err != nil {
		t.Fatalf("cosign settings without verification must not fail validation: %v", err)
	}
}

func TestLoadConfigFromFileImageVerify(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := "verify_signatures: true\n" +
		"cosign_identity: alice@example.com\n" +
		"cosign_issuer: https://issuer.example\n" +
		"cosign_public_key: /etc/dockhand/cosign.pub\n" +
		"verify_timeout: 2m\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFromFile: %v", err)
	}
	if !cfg.VerifySignatures || cfg.CosignIdentity != "alice@example.com" ||
		cfg.CosignIssuer != "https://issuer.example" ||
		cfg.CosignPublicKey != "/etc/dockhand/cosign.pub" {
		t.Fatalf("image verification fields not loaded: %+v", cfg)
	}
	if cfg.VerifyTimeout != 2*time.Minute {
		t.Fatalf("expected 2m verify timeout, got %v", cfg.VerifyTimeout)
	}
	if err := cfg.ValidateValues(); err != nil {
		t.Fatalf("loaded config should be valid: %v", err)
	}
}
