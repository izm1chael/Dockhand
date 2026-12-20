package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/registryauth"
)

const invalidEnvFmt = "invalid %s: %w"

// EnvironMap converts environment entries in "KEY=value" form (as returned by
// os.Environ) into a map. When a key occurs more than once the last value wins,
// matching how the process environment is consumed.
func EnvironMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// ApplyEnvOverrides reads configuration values from environment variables and
// overrides fields in the provided Config. Returns an error if parsing fails.
//
// Environment variables supported:
// - DOCKHAND_POLL_INTERVAL (duration, e.g. "10m")
// - DOCKHAND_PATCH_WINDOW (string, e.g. "00:00-02:00")
// - DOCKHAND_PATCH_WINDOW_TIMEZONE (IANA name, e.g. "Europe/Berlin")
// - DOCKHAND_SCHEDULE_CRON (five-field cron, e.g. "0 3 * * *")
// - DOCKHAND_QUIET_HOURS (string, e.g. "22:00-07:00")
// - DOCKHAND_QUIET_HOURS_TIMEZONE (IANA name, e.g. "Europe/Berlin")
// - DOCKHAND_MANAGE_LATEST_ONLY (bool, e.g. "true")
// - DOCKHAND_MANAGE_COMPOSE (bool, e.g. "false")
// - DOCKHAND_OPT_OUT (bool, e.g. "true")
// - DOCKHAND_METRICS_ENABLED (bool, "true"/"false")
// - DOCKHAND_METRICS_PORT (int, e.g. 9090)
// - DOCKHAND_INFLUX_URL (string, e.g. http://localhost:8086)
// - DOCKHAND_INFLUX_TOKEN (string)
// - DOCKHAND_INFLUX_ORG (string)
// - DOCKHAND_INFLUX_BUCKET (string)
// - DOCKHAND_INFLUX_INTERVAL (duration, e.g. "1m")
// - DOCKHAND_VERIFY_SIGNATURES (bool, e.g. "true")
// - DOCKHAND_COSIGN_IDENTITY (string, keyless certificate identity)
// - DOCKHAND_COSIGN_ISSUER (string, keyless OIDC issuer)
// - DOCKHAND_COSIGN_PUBLIC_KEY (path to a PEM public key)
// - DOCKHAND_VERIFY_TIMEOUT (duration bounding container and signature verification)
// - DOCKHAND_SELF_UPDATE ("auto" or "off")
// - DOCKHAND_ROLLBACK_RETENTION ("none" or "keep-last:3,age:168h")
// - DOCKHAND_IMAGE_CLEANUP ("old", "none", "keep-last:N" or "age:DURATION")
func ApplyEnvOverrides(cfg *Config) error {
	// Basic fields and booleans
	if err := applyBasicEnv(cfg); err != nil {
		return err
	}

	// Notifications
	if err := applyNotificationEnv(cfg); err != nil {
		return err
	}

	// Email
	if err := applyEmailEnv(cfg); err != nil {
		return err
	}

	// Metrics
	if err := applyMetricsEnv(cfg); err != nil {
		return err
	}

	// Influx
	if err := applyInfluxEnv(cfg); err != nil {
		return err
	}

	// Image signature verification
	if err := applyImageVerifyEnv(cfg); err != nil {
		return err
	}

	// Misc (dry-run, registry, gotify, pushover, notification level)
	return applyMiscEnv(cfg)
}

// applyImageVerifyEnv handles cosign image signature verification settings.
func applyImageVerifyEnv(cfg *Config) error {
	if err := setBoolEnv("DOCKHAND_VERIFY_SIGNATURES", func(b bool) { cfg.VerifySignatures = b }); err != nil {
		return err
	}
	setStringEnv("DOCKHAND_COSIGN_IDENTITY", func(s string) { cfg.CosignIdentity = s })
	setStringEnv("DOCKHAND_COSIGN_ISSUER", func(s string) { cfg.CosignIssuer = s })
	setStringEnv("DOCKHAND_COSIGN_PUBLIC_KEY", func(s string) { cfg.CosignPublicKey = s })
	return setDurationEnv("DOCKHAND_VERIFY_TIMEOUT", func(d time.Duration) { cfg.VerifyTimeout = d })
}

// applyBasicEnv consolidates basic fields and boolean env parsing
func applyBasicEnv(cfg *Config) error {
	if err := setDurationEnv("DOCKHAND_POLL_INTERVAL", func(d time.Duration) { cfg.PollInterval = d }); err != nil {
		return err
	}
	setStringEnv("DOCKHAND_PATCH_WINDOW", func(s string) { cfg.PatchWindow = s })
	setStringEnv("DOCKHAND_PATCH_WINDOW_TIMEZONE", func(s string) { cfg.PatchWindowTimezone = s })
	setStringEnv("DOCKHAND_SCHEDULE_CRON", func(s string) { cfg.ScheduleCron = s })
	setStringEnv("DOCKHAND_QUIET_HOURS", func(s string) { cfg.QuietHours = s })
	setStringEnv("DOCKHAND_QUIET_HOURS_TIMEZONE", func(s string) { cfg.QuietHoursTimezone = s })

	if err := setBoolEnv("DOCKHAND_MANAGE_LATEST_ONLY", func(b bool) { cfg.ManageLatestOnly = b }); err != nil {
		return err
	}
	if err := setBoolEnv("DOCKHAND_MANAGE_COMPOSE", func(b bool) { cfg.ManageCompose = b }); err != nil {
		return err
	}
	if err := setBoolEnv("DOCKHAND_OPT_OUT", func(b bool) { cfg.OptOut = b }); err != nil {
		return err
	}
	if err := setBoolEnv("DOCKHAND_SANITIZE_NAMES", func(b bool) { cfg.SanitizeNames = b }); err != nil {
		return err
	}
	if v := os.Getenv("DOCKHAND_DOCKER_HOSTS"); v != "" {
		cfg.DockerHosts = splitCSV(v)
	}
	return nil
}

// applyMiscEnv handles dry-run, registry auth, gotify, pushover, and notification level
func applyMiscEnv(cfg *Config) error {
	if err := applyDryRunAndRegistry(cfg); err != nil {
		return err
	}
	if err := applyPushNotifications(cfg); err != nil {
		return err
	}
	return applyRuntimeFlags(cfg)
}

func applyDryRunAndRegistry(cfg *Config) error {
	if err := setBoolEnv("DOCKHAND_DRY_RUN", func(b bool) { cfg.DryRun = b }); err != nil {
		return err
	}
	setStringEnv("DOCKHAND_REGISTRY_USER", func(s string) { cfg.RegistryUser = s })
	setStringEnv("DOCKHAND_REGISTRY_PASS", func(s string) { cfg.RegistryPass = s })
	// Per-registry credentials (DOCKHAND_REGISTRY_AUTH_<HOST>); the legacy
	// user/pass above stay the fallback for unmatched registries.
	cfg.RegistryAuth = registryauth.Parse(EnvironMap(os.Environ())).Credentials
	return nil
}

func applyPushNotifications(cfg *Config) error {
	if v := os.Getenv("DOCKHAND_GOTIFY_URL"); v != "" {
		cfg.GotifyURL = v
	}
	if v := os.Getenv("DOCKHAND_GOTIFY_TOKEN"); v != "" {
		cfg.GotifyToken = v
	}
	if v := os.Getenv("DOCKHAND_PUSHOVER_USER"); v != "" {
		cfg.PushoverUser = v
	}
	if v := os.Getenv("DOCKHAND_PUSHOVER_TOKEN"); v != "" {
		cfg.PushoverToken = v
	}
	return nil
}

func applyRuntimeFlags(cfg *Config) error {
	setStringEnv("DOCKHAND_NOTIFICATION_LEVEL", func(s string) { cfg.NotificationLevel = s })
	setStringEnv("DOCKHAND_SELF_UPDATE", func(s string) { cfg.SelfUpdate = s })
	setStringEnv("DOCKHAND_ROLLBACK_RETENTION", func(s string) { cfg.RollbackRetention = s })
	setStringEnv("DOCKHAND_IMAGE_CLEANUP", func(s string) { cfg.ImageCleanup = s })
	if err := setIntEnv("DOCKHAND_CIRCUIT_BREAKER_THRESHOLD", func(n int) { cfg.CircuitBreakerThreshold = n }); err != nil {
		return err
	}
	if err := setDurationEnv("DOCKHAND_CIRCUIT_BREAKER_COOLDOWN", func(d time.Duration) { cfg.CircuitBreakerCooldown = d }); err != nil {
		return err
	}
	setStringEnv("DOCKHAND_HOST_SOCKET_PATH", func(s string) { cfg.HostSocketPath = s })
	if err := setBoolEnv("DOCKHAND_PIN_DIGESTS", func(b bool) { cfg.PinDigests = b }); err != nil {
		return err
	}
	return setIntEnv("DOCKHAND_MAX_CONCURRENT_UPDATES", func(n int) {
		cfg.MaxConcurrentUpdates = n
	})
}

// setBoolEnv is a small helper to parse boolean environment variables
func setBoolEnv(env string, setter func(bool)) error {
	if v := os.Getenv(env); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf(invalidEnvFmt, env, err)
		}
		setter(b)
	}
	return nil
}

// applyNotificationEnv consolidates notification-related env parsing
func applyNotificationEnv(cfg *Config) error {
	setStringEnv("DOCKHAND_DISCORD_WEBHOOK", func(s string) { cfg.DiscordWebhook = s })
	setStringEnv("DOCKHAND_SLACK_WEBHOOK", func(s string) { cfg.SlackWebhook = s })
	setStringEnv("DOCKHAND_TEAMS_WEBHOOK", func(s string) { cfg.TeamsWebhook = s })
	setStringEnv("DOCKHAND_TELEGRAM_TOKEN", func(s string) { cfg.TelegramToken = s })
	setStringEnv("DOCKHAND_TELEGRAM_CHAT_ID", func(s string) { cfg.TelegramChatID = s })
	setStringEnv("DOCKHAND_MASTODON_SERVER", func(s string) { cfg.MastodonServer = s })
	setStringEnv("DOCKHAND_MASTODON_TOKEN", func(s string) { cfg.MastodonToken = s })
	setStringEnv("DOCKHAND_GENERIC_WEBHOOK_URL", func(s string) { cfg.GenericWebhookURL = s })
	setStringEnv("DOCKHAND_APPRISE_URL", func(s string) { cfg.AppriseURL = s })
	return setDurationEnv("DOCKHAND_HOOK_TIMEOUT", func(d time.Duration) { cfg.HookTimeout = d })
}

// setStringEnv assigns an environment variable string to a setter when the
// variable is present (an explicitly empty value clears the setting).
func setStringEnv(env string, setter func(string)) {
	if v, ok := os.LookupEnv(env); ok {
		setter(v)
	}
}

// splitCSV splits a comma-separated value, trimming whitespace and dropping
// empty entries (e.g. from a trailing comma).
func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// setDurationEnv parses a duration env var and assigns it via setter if present
func setDurationEnv(env string, setter func(time.Duration)) error {
	if v := os.Getenv(env); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf(invalidEnvFmt, env, err)
		}
		setter(d)
	}
	return nil
}

// setIntEnv parses an int env var and assigns it via setter if present
func setIntEnv(env string, setter func(int)) error {
	if v := os.Getenv(env); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf(invalidEnvFmt, env, err)
		}
		setter(n)
	}
	return nil
}

// applyEmailEnv consolidates email-related env parsing
func applyEmailEnv(cfg *Config) error {
	if v := os.Getenv("DOCKHAND_EMAIL_HOST"); v != "" {
		cfg.EmailHost = v
	}
	if v := os.Getenv("DOCKHAND_EMAIL_USER"); v != "" {
		cfg.EmailUser = v
	}
	if v := os.Getenv("DOCKHAND_EMAIL_PASS"); v != "" {
		cfg.EmailPass = v
	}
	if v := os.Getenv("DOCKHAND_EMAIL_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid DOCKHAND_EMAIL_PORT: %w", err)
		}
		cfg.EmailPort = p
	}
	if v := os.Getenv("DOCKHAND_EMAIL_TO"); v != "" {
		cfg.EmailTo = splitCSV(v)
	}
	return nil
}

// applyMetricsEnv consolidates metrics-related env parsing
func applyMetricsEnv(cfg *Config) error {
	if err := setBoolEnv("DOCKHAND_METRICS_ENABLED", func(b bool) { cfg.MetricsEnabled = b }); err != nil {
		return err
	}
	if v := os.Getenv("DOCKHAND_METRICS_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid DOCKHAND_METRICS_PORT: %w", err)
		}
		cfg.MetricsPort = p
	}
	return nil
}

// applyInfluxEnv consolidates Influx-related env parsing
func applyInfluxEnv(cfg *Config) error {
	if v := os.Getenv("DOCKHAND_INFLUX_URL"); v != "" {
		cfg.InfluxURL = v
	}
	if v := os.Getenv("DOCKHAND_INFLUX_TOKEN"); v != "" {
		cfg.InfluxToken = v
	}
	if v := os.Getenv("DOCKHAND_INFLUX_ORG"); v != "" {
		cfg.InfluxOrg = v
	}
	if v := os.Getenv("DOCKHAND_INFLUX_BUCKET"); v != "" {
		cfg.InfluxBucket = v
	}
	if v := os.Getenv("DOCKHAND_INFLUX_INTERVAL"); v != "" {
		dur, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid DOCKHAND_INFLUX_INTERVAL: %w", err)
		}
		cfg.InfluxInterval = dur
	}
	return nil
}
