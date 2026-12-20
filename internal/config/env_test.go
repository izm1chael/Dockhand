package config

import (
	"testing"
	"time"
)

func TestApplyEnvOverrides(t *testing.T) {
	cleanup := applyEnvSetup(t)
	defer cleanup()

	cfg := DefaultConfig()
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides failed: %v", err)
	}
	validateAppliedEnvOverrides(t, cfg)
}

func applyEnvSetup(t *testing.T) func() {
	t.Helper()
	// t.Setenv restores the previous values automatically at test end.
	t.Setenv("DOCKHAND_POLL_INTERVAL", "2m")
	t.Setenv("DOCKHAND_PATCH_WINDOW", "01:00-03:00")
	t.Setenv("DOCKHAND_MANAGE_LATEST_ONLY", "false")
	t.Setenv("DOCKHAND_MANAGE_COMPOSE", "false")
	t.Setenv("DOCKHAND_OPT_OUT", "false")
	t.Setenv("DOCKHAND_METRICS_ENABLED", "true")
	t.Setenv("DOCKHAND_METRICS_PORT", "9100")
	t.Setenv("DOCKHAND_INFLUX_URL", "http://influx:8086")
	t.Setenv("DOCKHAND_INFLUX_BUCKET", "b")
	t.Setenv("DOCKHAND_INFLUX_ORG", "o")
	t.Setenv("DOCKHAND_INFLUX_TOKEN", "t")
	t.Setenv("DOCKHAND_INFLUX_INTERVAL", "30s")
	// apprise
	t.Setenv("DOCKHAND_APPRISE_URL", "https://apprise.example/send")
	return func() {}
}

func validateAppliedEnvOverrides(t *testing.T, cfg *Config) {
	t.Helper()
	if cfg.PollInterval != 2*time.Minute {
		t.Fatalf("expected poll 2m, got %v", cfg.PollInterval)
	}
	if cfg.PatchWindow != "01:00-03:00" {
		t.Fatalf("unexpected patch window: %s", cfg.PatchWindow)
	}
	if cfg.ManageLatestOnly != false {
		t.Fatalf("unexpected ManageLatestOnly: %v", cfg.ManageLatestOnly)
	}
	if cfg.ManageCompose != false {
		t.Fatalf("unexpected ManageCompose: %v", cfg.ManageCompose)
	}
	if cfg.OptOut != false {
		t.Fatalf("unexpected OptOut: %v", cfg.OptOut)
	}
	if !cfg.MetricsEnabled {
		t.Fatalf("expected metrics enabled")
	}
	if cfg.MetricsPort != 9100 {
		t.Fatalf("expected metrics port 9100, got %d", cfg.MetricsPort)
	}
	if cfg.InfluxURL != "http://influx:8086" {
		t.Fatalf("unexpected influx url: %s", cfg.InfluxURL)
	}
	if cfg.InfluxBucket != "b" || cfg.InfluxOrg != "o" || cfg.InfluxToken != "t" {
		t.Fatalf("unexpected influx config: %v", cfg)
	}
	if cfg.InfluxInterval != 30*time.Second {
		t.Fatalf("unexpected influx interval: %v", cfg.InfluxInterval)
	}
	if cfg.AppriseURL != "https://apprise.example/send" {
		t.Fatalf("unexpected apprise url: %v", cfg.AppriseURL)
	}
}

func TestApplyEnvOverridesScheduling(t *testing.T) {
	cfg := DefaultConfig()
	t.Setenv("DOCKHAND_PATCH_WINDOW_TIMEZONE", "UTC")
	t.Setenv("DOCKHAND_SCHEDULE_CRON", "0 3 * * *")
	t.Setenv("DOCKHAND_QUIET_HOURS", "22:00-07:00")
	t.Setenv("DOCKHAND_QUIET_HOURS_TIMEZONE", "Europe/Berlin")
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if cfg.PatchWindowTimezone != "UTC" {
		t.Fatalf("unexpected patch window timezone: %q", cfg.PatchWindowTimezone)
	}
	if cfg.ScheduleCron != "0 3 * * *" {
		t.Fatalf("unexpected schedule cron: %q", cfg.ScheduleCron)
	}
	if cfg.QuietHours != "22:00-07:00" {
		t.Fatalf("unexpected quiet hours: %q", cfg.QuietHours)
	}
	if cfg.QuietHoursTimezone != "Europe/Berlin" {
		t.Fatalf("unexpected quiet hours timezone: %q", cfg.QuietHoursTimezone)
	}
}

func TestApplyEnvOverridesDryRunAndBoolForms(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DryRun = true
	t.Setenv("DOCKHAND_DRY_RUN", "false")
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if cfg.DryRun {
		t.Fatal("expected DOCKHAND_DRY_RUN=false to disable dry-run")
	}

	t.Setenv("DOCKHAND_DRY_RUN", "1")
	t.Setenv("DOCKHAND_METRICS_ENABLED", "TRUE")
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if !cfg.DryRun {
		t.Fatal("expected DOCKHAND_DRY_RUN=1 to enable dry-run")
	}
	if !cfg.MetricsEnabled {
		t.Fatal("expected DOCKHAND_METRICS_ENABLED=TRUE to enable metrics")
	}

	t.Setenv("DOCKHAND_DRY_RUN", "yes")
	if err := ApplyEnvOverrides(cfg); err == nil {
		t.Fatal("expected error for invalid boolean")
	}
}

func TestApplyEnvOverridesFiltersEmptyCSVEntries(t *testing.T) {
	cfg := DefaultConfig()
	t.Setenv("DOCKHAND_DOCKER_HOSTS", " unix:///a.sock, ,tcp://host:2375,")
	t.Setenv("DOCKHAND_EMAIL_TO", "a@example.com, ,b@example.com,")
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if len(cfg.DockerHosts) != 2 || cfg.DockerHosts[0] != "unix:///a.sock" || cfg.DockerHosts[1] != "tcp://host:2375" {
		t.Fatalf("unexpected docker hosts: %#v", cfg.DockerHosts)
	}
	if len(cfg.EmailTo) != 2 || cfg.EmailTo[0] != "a@example.com" || cfg.EmailTo[1] != "b@example.com" {
		t.Fatalf("unexpected email recipients: %#v", cfg.EmailTo)
	}
}

func TestApplyEnvOverridesEmptyValueClears(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DiscordWebhook = "https://discord.example/hook"
	t.Setenv("DOCKHAND_DISCORD_WEBHOOK", "")
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if cfg.DiscordWebhook != "" {
		t.Fatalf("expected empty env var to clear webhook, got %q", cfg.DiscordWebhook)
	}
}

func TestApplyEnvOverridesSelfUpdate(t *testing.T) {
	cfg := DefaultConfig()
	t.Setenv("DOCKHAND_SELF_UPDATE", "off")
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	if cfg.SelfUpdate != SelfUpdateOff || cfg.SelfUpdateEnabled() {
		t.Fatalf("DOCKHAND_SELF_UPDATE=off not applied: %q enabled=%v", cfg.SelfUpdate, cfg.SelfUpdateEnabled())
	}
}

func TestApplyEnvOverridesRegistryAuth(t *testing.T) {
	t.Setenv("DOCKHAND_REGISTRY_USER", "legacy")
	t.Setenv("DOCKHAND_REGISTRY_PASS", "legacypass")
	t.Setenv("DOCKHAND_REGISTRY_AUTH_GHCR_IO", "bob:token")

	cfg := DefaultConfig()
	if err := ApplyEnvOverrides(cfg); err != nil {
		t.Fatalf("ApplyEnvOverrides: %v", err)
	}
	auth := cfg.RegistryCredentials()
	if got, ok := auth.Lookup("ghcr.io"); !ok || got.Username != "bob" || got.Password != "token" {
		t.Fatalf("Lookup(ghcr.io) = %#v, %v; want per-registry credential", got, ok)
	}
	if got, ok := auth.Lookup("quay.io"); !ok || got.Username != "legacy" || got.Password != "legacypass" {
		t.Fatalf("Lookup(quay.io) = %#v, %v; want legacy fallback", got, ok)
	}
}

func TestEnvironMap(t *testing.T) {
	got := EnvironMap([]string{"A=1", "B=two=three", "A=last", "MALFORMED"})
	want := map[string]string{"A": "last", "B": "two=three"}
	if len(got) != len(want) {
		t.Fatalf("EnvironMap = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("EnvironMap[%q] = %q, want %q", k, got[k], v)
		}
	}
}
