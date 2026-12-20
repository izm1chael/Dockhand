package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/registryauth"
	"github.com/dockhand/dockhand/internal/schedule"
	"gopkg.in/yaml.v3"
)

// DefaultHostSocketPath is the conventional Docker socket path on a host. It
// is the default HostSocketPath and the fallback when no local Unix endpoint
// can be derived.
const DefaultHostSocketPath = "/var/run/docker.sock"

// Accepted values for Config.SelfUpdate.
const (
	// SelfUpdateAuto lets Dockhand update its own container when possible.
	SelfUpdateAuto = "auto"
	// SelfUpdateOff disables self-update entirely.
	SelfUpdateOff = "off"
)

// SelfUpdateEnabled reports whether Dockhand may update its own container.
// The empty value means the default ("auto").
func (c *Config) SelfUpdateEnabled() bool {
	if c == nil {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(c.SelfUpdate), SelfUpdateOff)
}

// Config holds runtime configuration for Dockhand
type Config struct {
	PollInterval time.Duration `json:"poll_interval" yaml:"poll_interval"`
	PatchWindow  string        `json:"patch_window" yaml:"patch_window"`
	// PatchWindowTimezone is the IANA timezone used to evaluate PatchWindow
	// (and per-container window overrides). Empty means the host's local time.
	PatchWindowTimezone string `json:"patch_window_timezone" yaml:"patch_window_timezone"`
	// ScheduleCron is an optional five-field cron expression. When set, an
	// update is allowed only when both the patch window and the cron match.
	ScheduleCron string `json:"schedule_cron" yaml:"schedule_cron"`
	// QuietHours suppresses non-failure notifications in "HH:MM-HH:MM".
	QuietHours string `json:"quiet_hours" yaml:"quiet_hours"`
	// QuietHoursTimezone is the IANA timezone used to evaluate QuietHours.
	QuietHoursTimezone string `json:"quiet_hours_timezone" yaml:"quiet_hours_timezone"`

	ManageLatestOnly bool `json:"manage_latest_only" yaml:"manage_latest_only"`
	// ManageCompose controls whether containers created by Docker Compose are
	// updated. Replacing one outside Compose leaves its Compose metadata stale,
	// so users can turn this off.
	ManageCompose bool `json:"manage_compose" yaml:"manage_compose"`
	OptOut        bool `json:"opt_out" yaml:"opt_out"`
	// VerifyTimeout bounds both the post-update container verification and
	// image signature verification.
	VerifyTimeout  time.Duration `json:"verify_timeout" yaml:"verify_timeout"`
	VerifyInterval time.Duration `json:"verify_interval" yaml:"verify_interval"`
	VerifyCommand  []string      `json:"verify_command" yaml:"verify_command"`

	// Image signature verification (cosign). VerifySignatures enables it;
	// trust is configured either with CosignPublicKey or with both
	// CosignIdentity and CosignIssuer.
	VerifySignatures bool   `json:"verify_signatures" yaml:"verify_signatures"`
	CosignIdentity   string `json:"cosign_identity" yaml:"cosign_identity"`
	CosignIssuer     string `json:"cosign_issuer" yaml:"cosign_issuer"`
	CosignPublicKey  string `json:"cosign_public_key" yaml:"cosign_public_key"`
	// Timeout for any container-level pre-update hook (duration string, e.g. "30s" or "5m")
	HookTimeout time.Duration `json:"hook_timeout" yaml:"hook_timeout"`
	// Circuit breaker triggers to avoid notification storms (number of failures within cooldown)
	CircuitBreakerThreshold int           `json:"circuit_breaker_threshold" yaml:"circuit_breaker_threshold"`
	CircuitBreakerCooldown  time.Duration `json:"circuit_breaker_cooldown" yaml:"circuit_breaker_cooldown"`
	// Should Dockhand sanitize container names (strip disallowed chars and lowercase)
	SanitizeNames bool `json:"sanitize_names" yaml:"sanitize_names"`

	// Notification configuration
	NotificationLevel string `json:"notification_level" yaml:"notification_level"` // "all", "failure", "none"

	// Metrics
	MetricsEnabled bool `json:"metrics_enabled" yaml:"metrics_enabled"`
	MetricsPort    int  `json:"metrics_port" yaml:"metrics_port"`

	// InfluxDB (push)
	InfluxURL      string        `json:"influx_url" yaml:"influx_url"`
	InfluxToken    string        `json:"influx_token" yaml:"influx_token"`
	InfluxOrg      string        `json:"influx_org" yaml:"influx_org"`
	InfluxBucket   string        `json:"influx_bucket" yaml:"influx_bucket"`
	InfluxInterval time.Duration `json:"influx_interval" yaml:"influx_interval"`
	DiscordWebhook string        `json:"discord_webhook" yaml:"discord_webhook"`
	SlackWebhook   string        `json:"slack_webhook" yaml:"slack_webhook"`
	TeamsWebhook   string        `json:"teams_webhook" yaml:"teams_webhook"`

	// Dry-run: check what would be updated without making changes
	DryRun bool `json:"dry_run" yaml:"dry_run"`

	// SelfUpdate controls whether Dockhand updates its own container:
	// "auto" (default) or "off".
	SelfUpdate string `json:"self_update" yaml:"self_update"`

	// RollbackRetention keeps replaced containers as rollback points. The
	// default "none" removes them, preserving the historical behavior.
	// Accepted specs: "none", "keep-last:N", "age:DURATION" or a
	// comma-separated combination such as "keep-last:3,age:168h".
	RollbackRetention string `json:"rollback_retention" yaml:"rollback_retention"`
	// ImageCleanup controls which unused images are removed after an update:
	// "old" (default, the replaced image), "none", "keep-last:N" or
	// "age:DURATION".
	ImageCleanup string `json:"image_cleanup" yaml:"image_cleanup"`

	// Private registry credentials (simple auth support). RegistryUser and
	// RegistryPass are the global fallback used for registries without a
	// specific entry in RegistryAuth.
	RegistryUser string `json:"registry_user" yaml:"registry_user"`
	RegistryPass string `json:"registry_pass" yaml:"registry_pass"`
	// RegistryAuth maps normalized registry hosts to credentials parsed from
	// DOCKHAND_REGISTRY_AUTH_<HOST> environment variables. It is never read
	// from or written to the config file.
	RegistryAuth map[string]registryauth.Credential `json:"-" yaml:"-"`

	TelegramToken  string `json:"telegram_token" yaml:"telegram_token"`
	TelegramChatID string `json:"telegram_chat_id" yaml:"telegram_chat_id"`

	MastodonServer string `json:"mastodon_server" yaml:"mastodon_server"`
	MastodonToken  string `json:"mastodon_token" yaml:"mastodon_token"`

	EmailHost string   `json:"email_host" yaml:"email_host"`
	EmailPort int      `json:"email_port" yaml:"email_port"`
	EmailUser string   `json:"email_user" yaml:"email_user"`
	EmailPass string   `json:"email_pass" yaml:"email_pass"`
	EmailTo   []string `json:"email_to" yaml:"email_to"`

	// Additional notifiers
	GenericWebhookURL string `json:"generic_webhook_url" yaml:"generic_webhook_url"`
	GotifyURL         string `json:"gotify_url" yaml:"gotify_url"`
	GotifyToken       string `json:"gotify_token" yaml:"gotify_token"`
	PushoverUser      string `json:"pushover_user" yaml:"pushover_user"`
	PushoverToken     string `json:"pushover_token" yaml:"pushover_token"`
	// Apprise gateway URL (optional)
	AppriseURL string `json:"apprise_url" yaml:"apprise_url"`

	// HostSocketPath is the path to the Docker socket on the host machine.
	// Used by the self-update worker to mount the socket correctly.
	HostSocketPath string `json:"host_socket_path" yaml:"host_socket_path"`

	// PinDigests ensures the container is updated to a specific sha256 digest
	// rather than a mutable tag.
	PinDigests bool `json:"pin_digests" yaml:"pin_digests"`

	// DockerHosts is a list of Docker daemon endpoints to manage.
	// Examples: "unix:///var/run/docker.sock", "tcp://192.168.1.5:2375"
	// If empty, defaults to local socket.
	DockerHosts []string `json:"docker_hosts" yaml:"docker_hosts"`

	// MaxConcurrentUpdates limits how many containers are processed in parallel.
	// Default: 1 (sequential). Set to 5-10 for faster updates in large environments.
	MaxConcurrentUpdates int `json:"max_concurrent_updates" yaml:"max_concurrent_updates"`
}

// parsePatchWindow parses "HH:MM-HH:MM" into minutes since midnight.
// It reports ok=false for anything malformed or out of range.
func parsePatchWindow(pw string) (start, end int, ok bool) {
	// Exactly "HH:MM-HH:MM".
	if len(pw) != len("15:04-15:04") || pw[5] != '-' {
		return 0, 0, false
	}
	s, err := time.Parse("15:04", pw[:5])
	if err != nil {
		return 0, 0, false
	}
	e, err := time.Parse("15:04", pw[6:])
	if err != nil {
		return 0, 0, false
	}
	return s.Hour()*60 + s.Minute(), e.Hour()*60 + e.Minute(), true
}

// IsWithinPatchWindow returns true when the provided time is inside the configured patch window.
// PatchWindow format: "HH:MM-HH:MM" in local time. Supports windows that span midnight (e.g., "23:00-02:00").
func (c *Config) IsWithinPatchWindow(now time.Time) bool {
	if c.PatchWindow == "" {
		// empty window means always allowed
		return true
	}
	startMinutes, endMinutes, ok := parsePatchWindow(c.PatchWindow)
	if !ok {
		// invalid format - be conservative and return false (don't patch)
		return false
	}
	// Convert current time to minutes since midnight
	nowMinutes := now.Hour()*60 + now.Minute()

	if startMinutes == endMinutes {
		// Equal bounds describe a full-day window.
		return true
	}
	if endMinutes > startMinutes {
		// Normal window (e.g., 02:00-06:00)
		return nowMinutes >= startMinutes && nowMinutes <= endMinutes
	}
	// Window wraps midnight (e.g., 23:00-01:00)
	// Valid if now >= start OR now <= end
	return nowMinutes >= startMinutes || nowMinutes <= endMinutes
}

// DefaultConfig returns a sane default configuration
func DefaultConfig() *Config {
	return &Config{
		PollInterval:            10 * time.Minute,
		PatchWindow:             "",
		ManageLatestOnly:        true,
		ManageCompose:           true, // manage Compose containers unless explicitly disabled
		OptOut:                  true, // default to opt-out (manage unless dockhand.disable=true)
		VerifyTimeout:           60 * time.Second,
		VerifyInterval:          500 * time.Millisecond,
		HookTimeout:             5 * time.Minute,
		CircuitBreakerThreshold: 3,
		CircuitBreakerCooldown:  10 * time.Minute,
		NotificationLevel:       "all",

		// Metrics defaults (opt-in)
		MetricsEnabled: false,
		MetricsPort:    9090,

		// Influx defaults
		InfluxInterval: 1 * time.Minute,
		// default SMTP submission port
		EmailPort: 587,
		// default: no dry-run, no registry auth
		DryRun: false,
		// self-update is enabled by default
		SelfUpdate: SelfUpdateAuto,
		// keep no rollback points and remove the replaced image by default
		RollbackRetention: DefaultRollbackRetention,
		ImageCleanup:      DefaultImageCleanup,
		// sanitize names by default
		SanitizeNames: true,

		// Default assumes standard Docker installation
		HostSocketPath: DefaultHostSocketPath,

		// By default we do not pin to digests
		PinDigests: false,

		// By default run sequential updates for safety
		MaxConcurrentUpdates: 1,
		// By default manage local socket only (empty list implies local)
		DockerHosts: []string{},
	}
}

// Validate returns a list of non-fatal configuration warnings, such as
// incomplete notifier credential combinations.
func (c *Config) Validate() []string {
	warnings := notifierWarnings(c)
	if pw := validatePatchWindow(c.PatchWindow); pw != "" {
		warnings = append(warnings, pw)
	}
	return warnings
}

// notifierWarnings returns non-fatal warnings related to incomplete notifier configuration
func notifierWarnings(c *Config) []string {
	var warnings []string
	if c.GotifyURL != "" && c.GotifyToken == "" {
		warnings = append(warnings, "gotify URL provided but token is missing")
	}
	if c.GotifyToken != "" && c.GotifyURL == "" {
		warnings = append(warnings, "gotify token provided but URL is missing")
	}
	if c.PushoverUser != "" && c.PushoverToken == "" {
		warnings = append(warnings, "pushover user provided but token is missing")
	}
	if c.PushoverToken != "" && c.PushoverUser == "" {
		warnings = append(warnings, "pushover token provided but user is missing")
	}
	if c.EmailHost != "" && len(c.EmailTo) == 0 {
		warnings = append(warnings, "email host provided but no recipients configured (EmailTo)")
	}
	if c.EmailHost == "" && len(c.EmailTo) > 0 {
		warnings = append(warnings, "email recipients configured but email host is empty")
	}
	return warnings
}

// validatePatchWindow returns a warning string when the provided patch window is invalid, or empty when valid/empty.
func validatePatchWindow(pw string) string {
	if pw == "" {
		return ""
	}
	if _, _, ok := parsePatchWindow(pw); !ok {
		return fmt.Sprintf("invalid PatchWindow format: %q (expected HH:MM-HH:MM)", pw)
	}
	return ""
}

// ValidateValues returns an error when configuration values are out of range
// or inconsistent. Unlike Validate (which returns non-fatal warnings), these
// values would cause panics or misbehavior at runtime.
func (c *Config) ValidateValues() error {
	durations := []struct {
		name  string
		value time.Duration
	}{
		{"poll_interval", c.PollInterval},
		{"verify_timeout", c.VerifyTimeout},
		{"verify_interval", c.VerifyInterval},
		{"hook_timeout", c.HookTimeout},
		{"circuit_breaker_cooldown", c.CircuitBreakerCooldown},
	}
	for _, d := range durations {
		if d.value <= 0 {
			return fmt.Errorf("%s must be greater than zero (got %s)", d.name, d.value)
		}
	}
	if c.InfluxURL != "" && c.InfluxInterval <= 0 {
		return fmt.Errorf("influx_interval must be greater than zero when InfluxDB is enabled (got %s)", c.InfluxInterval)
	}
	if c.CircuitBreakerThreshold < 1 {
		return fmt.Errorf("circuit_breaker_threshold must be at least 1 (got %d)", c.CircuitBreakerThreshold)
	}
	if c.MaxConcurrentUpdates < 1 {
		return fmt.Errorf("max_concurrent_updates must be at least 1 (got %d)", c.MaxConcurrentUpdates)
	}
	if c.MetricsEnabled && (c.MetricsPort < 1 || c.MetricsPort > 65535) {
		return fmt.Errorf("metrics_port must be between 1 and 65535 (got %d)", c.MetricsPort)
	}
	if c.EmailHost != "" && (c.EmailPort < 1 || c.EmailPort > 65535) {
		return fmt.Errorf("email_port must be between 1 and 65535 when email is configured (got %d)", c.EmailPort)
	}
	if c.VerifySignatures && !c.hasSignatureTrustPolicy() {
		return fmt.Errorf("verify_signatures requires either cosign_public_key or both cosign_identity and cosign_issuer")
	}
	if err := validateSelfUpdate(c.SelfUpdate); err != nil {
		return err
	}
	if _, err := c.RollbackRetentionPolicy(); err != nil {
		return fmt.Errorf("rollback_retention: %w", err)
	}
	if _, err := c.ImageCleanupPolicy(); err != nil {
		return fmt.Errorf("image_cleanup: %w", err)
	}
	return validateScheduleValues(c)
}

// validateSelfUpdate rejects values other than "auto" or "off". An empty value
// means the default ("auto").
func validateSelfUpdate(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", SelfUpdateAuto, SelfUpdateOff:
		return nil
	default:
		return fmt.Errorf("self_update must be %q or %q (got %q)", SelfUpdateAuto, SelfUpdateOff, v)
	}
}

// hasSignatureTrustPolicy reports whether the cosign settings describe a
// usable trust policy: a public key, or keyless identity plus issuer.
func (c *Config) hasSignatureTrustPolicy() bool {
	if strings.TrimSpace(c.CosignPublicKey) != "" {
		return true
	}
	return strings.TrimSpace(c.CosignIdentity) != "" && strings.TrimSpace(c.CosignIssuer) != ""
}

// validateScheduleValues rejects invalid global scheduling settings. Invalid
// per-container window overrides are deliberately not an error here: they are
// evaluated later and reported by schedule.Policy.Allowed, which falls back to
// the global window.
func validateScheduleValues(c *Config) error {
	if _, err := schedule.ParseWindow(c.PatchWindow, c.PatchWindowTimezone); err != nil {
		return fmt.Errorf("patch_window: %w", err)
	}
	if c.QuietHoursTimezone != "" {
		// ParseQuietHours ignores the timezone when quiet hours are disabled,
		// but a typo in the timezone should still fail at startup.
		if _, err := time.LoadLocation(c.QuietHoursTimezone); err != nil {
			return fmt.Errorf("quiet_hours_timezone: %w", err)
		}
	}
	if _, err := schedule.ParseQuietHours(c.QuietHours, c.QuietHoursTimezone); err != nil {
		return fmt.Errorf("quiet_hours: %w", err)
	}
	if strings.TrimSpace(c.ScheduleCron) != "" {
		if _, err := schedule.ParseCron(c.ScheduleCron); err != nil {
			return fmt.Errorf("schedule_cron: %w", err)
		}
	}
	return nil
}

// LoadConfigFromFile loads config from a YAML/JSON file. Unknown keys are
// rejected so typos are surfaced instead of silently ignored.
func LoadConfigFromFile(path string) (*Config, error) {
	cfg := DefaultConfig()
	// Confine the read to the configured file's directory (os.Root prevents
	// escaping it through crafted paths or symlinks).
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && err != io.EOF {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}
