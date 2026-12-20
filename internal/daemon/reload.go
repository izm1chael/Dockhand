package daemon

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/schedule"
)

// Config returns the configuration snapshot currently in use.
//
// Config values are immutable once published: Reload replaces the whole
// pointer instead of mutating fields, so callers can keep using the returned
// value for as long as they need a consistent view.
func (d *Daemon) Config() *config.Config {
	d.cfgMu.RLock()
	defer d.cfgMu.RUnlock()
	if d.cfg != nil {
		return d.cfg
	}
	return config.DefaultConfig()
}

// Scheduler returns the scheduling snapshot built from the configuration in
// use. It is rebuilt together with the config on Reload, under cfgMu, so a
// reader never observes a scheduler from a different configuration.
func (d *Daemon) Scheduler() schedule.Scheduler {
	d.cfgMu.RLock()
	defer d.cfgMu.RUnlock()
	return d.sched
}

// Reload validates and swaps in a new configuration. It is safe to call while
// reconciliation passes are running: readers take a snapshot through Config,
// and the swap happens under cfgMu.
//
// Fields that take effect immediately: everything read per pass through
// Config, i.e. patch window, dry-run, manage-latest-only/opt-out, pinning,
// verify/hook timeouts and command, circuit-breaker settings, max concurrent
// updates, notification level, host socket path and poll interval (the poll
// loop resets its ticker when it observes the reload).
//
// Settings that are bound to long-lived objects at startup and therefore
// require a restart: Docker hosts/clients, metrics/Influx servers, notifier
// transports (webhooks, tokens, SMTP, ...), the semver resolver's registry
// credentials and the image signature verifier.
func (d *Daemon) Reload(cfg *config.Config) error {
	if cfg == nil {
		return errors.New("cannot reload a nil configuration")
	}
	if err := cfg.ValidateValues(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	// Build the scheduler before taking the lock so the swap of cfg and sched
	// stays atomic for readers and a bad schedule cannot half-apply.
	sched, err := schedulerFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	for _, w := range cfg.Validate() {
		logging.Get().Warn().Str("warning", w).Msg("config validation after reload")
	}

	d.cfgMu.Lock()
	old := d.cfg
	d.cfg = cfg
	d.sched = sched
	d.cfgMu.Unlock()

	changes := diffConfig(old, cfg)
	if len(changes) == 0 {
		logging.Get().Info().Msg("configuration reloaded (no effective changes)")
	} else {
		logging.Get().Info().Strs("changes", changes).Msg("configuration reloaded")
	}

	// Wake the poll loop so a changed poll interval is applied promptly.
	if d.reloadCh != nil {
		select {
		case d.reloadCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// diffConfig describes which configuration fields changed. Secret values are
// never logged; only the field name is reported.
func diffConfig(oldCfg, newCfg *config.Config) []string {
	if oldCfg == nil {
		if newCfg == nil {
			return nil
		}
		return []string{"initial configuration applied"}
	}
	if newCfg == nil {
		return []string{"configuration cleared"}
	}
	oldVal := reflect.ValueOf(oldCfg).Elem()
	newVal := reflect.ValueOf(newCfg).Elem()
	typ := oldVal.Type()

	changes := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" { // unexported
			continue
		}
		oldField := oldVal.Field(i).Interface()
		newField := newVal.Field(i).Interface()
		if reflect.DeepEqual(oldField, newField) {
			continue
		}
		name := field.Tag.Get("json")
		if name == "" || name == "-" {
			name = field.Name
		}
		if isSecretField(name) {
			changes = append(changes, name+" changed")
			continue
		}
		changes = append(changes, fmt.Sprintf("%s: %v -> %v", name, oldField, newField))
	}
	return changes
}

// isSecretField reports whether a config field name may carry a credential.
func isSecretField(name string) bool {
	lower := strings.ToLower(name)
	for _, marker := range []string{"token", "pass", "webhook", "secret", "key", "auth"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
