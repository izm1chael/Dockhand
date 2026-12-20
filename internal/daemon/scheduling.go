package daemon

import (
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/schedule"
)

// schedulerFromConfig maps Dockhand's configuration onto the scheduling
// library. Per-container windows are taken from container labels at
// evaluation time, so the policy only carries the global window.
func schedulerFromConfig(cfg *config.Config) (schedule.Scheduler, error) {
	return schedule.FromConfig(schedule.Config{
		PatchWindow:         cfg.PatchWindow,
		PatchWindowTimezone: cfg.PatchWindowTimezone,
		QuietHours:          cfg.QuietHours,
		QuietHoursTimezone:  cfg.QuietHoursTimezone,
		Cron:                cfg.ScheduleCron,
	})
}

// containerAllowed reports whether the window policy permits updating c at
// now. The cron gate is evaluated once per pass, before containers are
// listed, because it has no per-container overrides.
func containerAllowed(sched schedule.Scheduler, now time.Time, c docker.Container) (bool, string) {
	return sched.Policy.Allowed(now, containerName(c), c.Labels)
}

// anyContainerAllowed reports whether at least one container could override a
// closed global window. It lets the pass keep its fast-path skip when no
// override mechanism applies.
func anyContainerAllowed(sched schedule.Scheduler, now time.Time, containers []docker.Container) bool {
	for _, c := range containers {
		if allowed, _ := containerAllowed(sched, now, c); allowed {
			return true
		}
	}
	return false
}
