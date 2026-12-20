package daemon

import (
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/history"
	"github.com/dockhand/dockhand/internal/logging"
)

// recordHistory appends one audit record for an update attempt. It is
// deliberately best-effort: a history failure is logged and otherwise
// ignored so it can never break an update. verified is the image signature
// verification outcome (nil when verification was not attempted).
func (d *Daemon) recordHistory(c docker.Container, oldImage, newImage string, started time.Time, updateErr error, verified *bool) {
	appendFn := d.historyAppend
	if appendFn == nil {
		appendFn = history.Append
	}
	now := d.now()
	rec := history.Record{
		Timestamp:     now.UTC(),
		ContainerID:   c.ID,
		ContainerName: containerName(c),
		OldImage:      oldImage,
		NewImage:      newImage,
		Result:        history.Success,
		DurationMS:    now.Sub(started).Milliseconds(),
		Verified:      verified,
	}
	if rec.DurationMS < 0 {
		rec.DurationMS = 0
	}
	if updateErr != nil {
		rec.Error = updateErr.Error()
		rec.Result = history.Failure
		if isRollbackError(updateErr) {
			rec.Result = history.Rollback
		}
	}
	if err := appendFn(rec); err != nil {
		logging.Get().Warn().Err(err).Str("container", c.ID).Msg("failed to append update history (ignored)")
	}
}

// now returns the current time using the injectable clock when present.
func (d *Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// containerName returns the primary name of a container without Docker's
// leading slash.
func containerName(c docker.Container) string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// isRollbackError reports whether a recreate error describes a rollback of
// the previous container (either successful or incomplete).
func isRollbackError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "rollback") || strings.Contains(msg, "rolled back")
}
