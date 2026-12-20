package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
)

func TestDefaultConfig(t *testing.T) {
	c := config.DefaultConfig()
	if c.PollInterval == 0 {
		t.Fatal("expected default poll interval to be >0")
	}
	if c.PatchWindow != "" {
		t.Fatalf("expected default patch window to be empty, got %q", c.PatchWindow)
	}
	if c.PollInterval < time.Minute {
		t.Fatalf("unrealistic poll interval: %v", c.PollInterval)
	}
}

func TestValidateWarnings(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.GotifyURL = "https://gotify"
	// missing token
	w := cfg.Validate()
	if len(w) == 0 {
		t.Fatalf("expected warnings, got none")
	}
	// set token but no URL
	cfg2 := config.DefaultConfig()
	cfg2.GotifyToken = "tok"
	w2 := cfg2.Validate()
	if len(w2) == 0 {
		t.Fatalf("expected warnings for missing URL when token set, got none")
	}
	// pushover mismatches
	cfg3 := config.DefaultConfig()
	cfg3.PushoverUser = "u"
	w3 := cfg3.Validate()
	if len(w3) == 0 {
		t.Fatalf("expected pushover warnings, got none")
	}
	// email host without recipients
	cfg4 := config.DefaultConfig()
	cfg4.EmailHost = "mail"
	w4 := cfg4.Validate()
	if len(w4) == 0 {
		t.Fatalf("expected email warnings, got none")
	}
}

func TestDefaultEmailPort(t *testing.T) {
	if got := config.DefaultConfig().EmailPort; got != 587 {
		t.Fatalf("expected default email port 587, got %d", got)
	}
}

func TestManageCompose(t *testing.T) {
	if !config.DefaultConfig().ManageCompose {
		t.Fatal("expected manage_compose to default to true")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("manage_compose: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.ManageCompose {
		t.Fatal("expected manage_compose: false to disable compose management")
	}
}

func TestIsWithinPatchWindow(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 1, 1, h, m, 0, 0, time.Local)
	}
	tests := []struct {
		name   string
		window string
		now    time.Time
		want   bool
	}{
		{"empty is always open", "", at(3, 0), true},
		{"inside normal window", "02:00-06:00", at(3, 30), true},
		{"outside normal window", "02:00-06:00", at(7, 0), false},
		{"inside wrapped window", "23:00-02:00", at(0, 30), true},
		{"outside wrapped window", "23:00-02:00", at(12, 0), false},
		{"equal bounds mean all day", "10:00-10:00", at(4, 0), true},
		{"malformed", "not-a-window", at(12, 0), false},
		{"out of range hour", "25:00-26:00", at(12, 0), false},
		{"garbage suffix", "10:00-12:00garbage", at(11, 0), false},
		{"unpadded hour", "1:00-2:00", at(1, 30), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.PatchWindow = tc.window
			if got := cfg.IsWithinPatchWindow(tc.now); got != tc.want {
				t.Fatalf("IsWithinPatchWindow(%q, %s) = %v, want %v", tc.window, tc.now, got, tc.want)
			}
		})
	}
}

func TestValidateValues(t *testing.T) {
	if err := config.DefaultConfig().ValidateValues(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"zero poll interval", func(c *config.Config) { c.PollInterval = 0 }},
		{"negative verify interval", func(c *config.Config) { c.VerifyInterval = -time.Second }},
		{"zero hook timeout", func(c *config.Config) { c.HookTimeout = 0 }},
		{"zero influx interval with influx enabled", func(c *config.Config) { c.InfluxURL = "http://influx"; c.InfluxInterval = 0 }},
		{"zero circuit breaker threshold", func(c *config.Config) { c.CircuitBreakerThreshold = 0 }},
		{"zero max concurrent updates", func(c *config.Config) { c.MaxConcurrentUpdates = 0 }},
		{"invalid metrics port", func(c *config.Config) { c.MetricsEnabled = true; c.MetricsPort = 70000 }},
		{"invalid email port", func(c *config.Config) { c.EmailHost = "mail"; c.EmailPort = 0 }},
		{"invalid self update", func(c *config.Config) { c.SelfUpdate = "sometimes" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(cfg)
			if err := cfg.ValidateValues(); err == nil {
				t.Fatal("expected validation error, got nil")
			}
		})
	}
}

func TestValidateValuesScheduling(t *testing.T) {
	valid := config.DefaultConfig()
	valid.PatchWindow = "02:00-06:00"
	valid.PatchWindowTimezone = "UTC"
	valid.ScheduleCron = "0 3 * * *"
	valid.QuietHours = "22:00-07:00"
	valid.QuietHoursTimezone = "UTC"
	if err := valid.ValidateValues(); err != nil {
		t.Fatalf("valid scheduling config rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"invalid patch window", func(c *config.Config) { c.PatchWindow = "not-a-window" }},
		{"invalid patch window timezone", func(c *config.Config) { c.PatchWindowTimezone = "Mars/Olympus" }},
		{"invalid cron", func(c *config.Config) { c.ScheduleCron = "not a cron" }},
		{"invalid quiet hours", func(c *config.Config) { c.QuietHours = "not-a-window" }},
		{"invalid quiet hours timezone", func(c *config.Config) {
			c.QuietHours = ""
			c.QuietHoursTimezone = "Mars/Olympus"
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(cfg)
			if err := cfg.ValidateValues(); err == nil {
				t.Fatal("expected validation error, got nil")
			}
		})
	}
}

func TestSelfUpdateConfig(t *testing.T) {
	def := config.DefaultConfig()
	if def.SelfUpdate != config.SelfUpdateAuto {
		t.Fatalf("default self_update = %q, want auto", def.SelfUpdate)
	}
	if !def.SelfUpdateEnabled() {
		t.Fatal("self-update should be enabled by default")
	}
	if err := def.ValidateValues(); err != nil {
		t.Fatalf("default self_update should validate: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("self_update: off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.SelfUpdate != config.SelfUpdateOff || cfg.SelfUpdateEnabled() {
		t.Fatalf("self_update: off not applied: %q enabled=%v", cfg.SelfUpdate, cfg.SelfUpdateEnabled())
	}
	if err := cfg.ValidateValues(); err != nil {
		t.Fatalf("self_update: off should validate: %v", err)
	}

	for _, valid := range []string{"", "auto", "AUTO", " off "} {
		c := config.DefaultConfig()
		c.SelfUpdate = valid
		if err := c.ValidateValues(); err != nil {
			t.Fatalf("self_update %q should be valid: %v", valid, err)
		}
	}
	c := config.DefaultConfig()
	c.SelfUpdate = "disabled"
	if err := c.ValidateValues(); err == nil {
		t.Fatal("expected an invalid self_update value to fail")
	}
}

func TestLoadConfigFromFile(t *testing.T) {
	dir := t.TempDir()

	valid := filepath.Join(dir, "valid.yaml")
	if err := os.WriteFile(valid, []byte("poll_interval: 30m\nemail_port: 2525\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromFile(valid)
	if err != nil {
		t.Fatalf("load valid config: %v", err)
	}
	if cfg.PollInterval != 30*time.Minute || cfg.EmailPort != 2525 {
		t.Fatalf("unexpected config: poll=%v emailPort=%d", cfg.PollInterval, cfg.EmailPort)
	}

	unknown := filepath.Join(dir, "unknown.yaml")
	if err := os.WriteFile(unknown, []byte("poll_intervall: 30m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadConfigFromFile(unknown); err == nil {
		t.Fatal("expected error for unknown field")
	}

	empty := filepath.Join(dir, "empty.yaml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadConfigFromFile(empty); err != nil {
		t.Fatalf("empty config should load defaults: %v", err)
	}
}

func TestLoadConfigFromFileScheduling(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scheduling.yaml")
	body := "patch_window: \"02:00-06:00\"\n" +
		"patch_window_timezone: UTC\n" +
		"schedule_cron: \"0 3 * * *\"\n" +
		"quiet_hours: \"22:00-07:00\"\n" +
		"quiet_hours_timezone: UTC\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromFile(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.PatchWindowTimezone != "UTC" || cfg.ScheduleCron != "0 3 * * *" ||
		cfg.QuietHours != "22:00-07:00" || cfg.QuietHoursTimezone != "UTC" {
		t.Fatalf("scheduling fields not loaded: %+v", cfg)
	}
	if err := cfg.ValidateValues(); err != nil {
		t.Fatalf("loaded scheduling config should be valid: %v", err)
	}
}

func FuzzIsWithinPatchWindow(f *testing.F) {
	for _, s := range []string{"", "00:00-02:00", "23:00-01:00", "10:00-10:00", "bad", "25:00-26:00", "1:2-3:4"} {
		f.Add(s)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)
	f.Fuzz(func(t *testing.T, pw string) {
		cfg := config.DefaultConfig()
		cfg.PatchWindow = pw
		// Must never panic, whatever the input.
		_ = cfg.IsWithinPatchWindow(now)
		_ = cfg.Validate()
	})
}
