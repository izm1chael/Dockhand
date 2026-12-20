package daemon

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/registryauth"
)

func TestReloadSwapsConfig(t *testing.T) {
	d := New(config.DefaultConfig(), nil)
	next := config.DefaultConfig()
	next.NotificationLevel = "failure"
	next.PollInterval = 42 * time.Second
	if err := d.Reload(next); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := d.Config().NotificationLevel; got != "failure" {
		t.Fatalf("expected notification level failure, got %q", got)
	}
	if got := d.Config().PollInterval; got != 42*time.Second {
		t.Fatalf("expected poll interval 42s, got %v", got)
	}
	// The poll loop must be woken so it can reset its ticker.
	select {
	case <-d.reloadCh:
	default:
		t.Fatal("expected Reload to signal the poll loop")
	}
}

func TestReloadRejectsInvalidConfig(t *testing.T) {
	d := New(config.DefaultConfig(), nil)
	bad := config.DefaultConfig()
	bad.PollInterval = 0
	if err := d.Reload(bad); err == nil {
		t.Fatal("expected Reload to reject an invalid config")
	}
	if got := d.Config().PollInterval; got != 10*time.Minute {
		t.Fatalf("invalid reload must not change the config, poll interval is %v", got)
	}
	if err := d.Reload(nil); err == nil {
		t.Fatal("expected Reload(nil) to fail")
	}
}

// TestReloadConcurrentReaders is meaningful under -race: Reload swaps the
// config while other goroutines keep reading snapshots and notification levels.
func TestReloadConcurrentReaders(t *testing.T) {
	d := New(config.DefaultConfig(), nil)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = d.notifyAllowed("success")
				_ = d.Config().PollInterval
			}
		}()
	}
	for i := 0; i < 200; i++ {
		next := config.DefaultConfig()
		if i%2 == 0 {
			next.NotificationLevel = "failure"
		} else {
			next.NotificationLevel = "none"
		}
		if err := d.Reload(next); err != nil {
			t.Fatalf("Reload %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if got := d.Config().NotificationLevel; got != "none" {
		t.Fatalf("expected final notification level none, got %q", got)
	}
}

func TestDiffConfigHidesRegistryAuth(t *testing.T) {
	oldCfg := config.DefaultConfig()
	next := config.DefaultConfig()
	next.RegistryAuth = map[string]registryauth.Credential{
		"ghcr.io": {Username: "alice", Password: "hunter2"},
	}

	changes := strings.Join(diffConfig(oldCfg, next), "\n")
	if !strings.Contains(changes, "RegistryAuth changed") {
		t.Fatalf("expected RegistryAuth change in diff, got:\n%s", changes)
	}
	if strings.Contains(changes, "hunter2") {
		t.Fatalf("registry auth secret leaked into diff:\n%s", changes)
	}
}

func TestDiffConfigReportsChangesAndHidesSecrets(t *testing.T) {
	oldCfg := config.DefaultConfig()
	next := config.DefaultConfig()
	next.NotificationLevel = "failure"
	next.PollInterval = time.Minute
	next.RegistryPass = "super-secret"
	next.DiscordWebhook = "https://discord.example/secret-hook"

	changes := strings.Join(diffConfig(oldCfg, next), "\n")
	for _, want := range []string{"notification_level", "poll_interval", "registry_pass changed", "discord_webhook changed"} {
		if !strings.Contains(changes, want) {
			t.Fatalf("expected %q in diff, got:\n%s", want, changes)
		}
	}
	if strings.Contains(changes, "super-secret") || strings.Contains(changes, "secret-hook") {
		t.Fatalf("secret value leaked into diff:\n%s", changes)
	}
	if got := diffConfig(nil, next); len(got) == 0 {
		t.Fatal("expected an initial-config entry")
	}
}
