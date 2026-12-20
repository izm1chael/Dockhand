package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/retention"
	"github.com/dockhand/dockhand/internal/state"
)

// rollbackJournalFile is the JSONL journal of retained rollback points. It
// lives next to the rename state in the Dockhand state directory.
const rollbackJournalFile = "dockhand_rollback.jsonl"

// oldContainerNameRe matches the temporary names Dockhand gives replaced
// containers ("<name>-old-<timestamp>").
var oldContainerNameRe = regexp.MustCompile(`(?i)^(.+)-old-[0-9A-Za-z]+$`)

// rollbackFileMu serializes read-modify-write cycles on the rollback journal
// across daemon passes and the rollback command.
var rollbackFileMu sync.Mutex

// containerStarter is an optional capability a docker.Client may implement to
// start a stopped container (used to restore a rollback point).
type containerStarter interface {
	StartContainer(ctx context.Context, containerID string) error
}

// RollbackJournalPath returns the absolute path of the rollback journal.
func RollbackJournalPath() string {
	return filepath.Join(state.Dir(), rollbackJournalFile)
}

// loadRollbackJournal reads the journal from disk. A missing file is an empty
// journal.
func loadRollbackJournal() (*retention.Journal, error) {
	dir := state.Dir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return &retention.Journal{}, nil
		}
		return nil, fmt.Errorf("open rollback journal dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(rollbackJournalFile)
	if err != nil {
		if os.IsNotExist(err) {
			return &retention.Journal{}, nil
		}
		return nil, fmt.Errorf("open rollback journal: %w", err)
	}
	defer func() { _ = f.Close() }()
	return retention.Load(f)
}

// writeRollbackJournal atomically replaces the journal file.
func writeRollbackJournal(j *retention.Journal) error {
	dir := state.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create rollback journal dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, rollbackJournalFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("create rollback journal: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := j.WriteTo(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write rollback journal: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync rollback journal: %w", err)
	}
	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod rollback journal: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close rollback journal: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, rollbackJournalFile)); err != nil {
		return fmt.Errorf("replace rollback journal: %w", err)
	}
	return nil
}

// updateRollbackJournal runs fn on the loaded journal and writes the result
// back under the file lock.
func updateRollbackJournal(fn func(*retention.Journal) error) error {
	rollbackFileMu.Lock()
	defer rollbackFileMu.Unlock()
	j, err := loadRollbackJournal()
	if err != nil {
		return err
	}
	if err := fn(j); err != nil {
		return err
	}
	return writeRollbackJournal(j)
}

// ListRollbackPoints returns the retained rollback points, newest first.
func ListRollbackPoints() ([]retention.Record, error) {
	rollbackFileMu.Lock()
	j, err := loadRollbackJournal()
	rollbackFileMu.Unlock()
	if err != nil {
		return nil, err
	}
	out := slices.Clone(j.Entries)
	sort.SliceStable(out, func(i, k int) bool { return recordNewer(out[i], out[k]) })
	return out, nil
}

// recordNewer orders records newest first (timestamp, then generation).
func recordNewer(a, b retention.Record) bool {
	if c := a.Timestamp.Compare(b.Timestamp); c != 0 {
		return c > 0
	}
	return a.Generation > b.Generation
}

// rollbackPolicy returns the parsed retention policy. enabled is false when
// retention is off or the configured value is invalid (the update then keeps
// the historical remove behavior).
func (d *Daemon) rollbackPolicy() (policy retention.Policy, enabled bool) {
	spec := d.Config().RollbackRetention
	if !config.RollbackRetentionEnabled(spec) {
		return retention.Policy{}, false
	}
	p, err := config.ParseRollbackRetention(spec)
	if err != nil {
		logging.Get().Error().Err(err).Str("rollback_retention", spec).Msg("invalid rollback retention; replaced containers will not be kept")
		return retention.Policy{}, false
	}
	return p, true
}

// recordRollbackPoint journals a successfully replaced container as a rollback
// point and prunes points that fell out of the policy. It is best-effort: a
// failure is logged and never affects the update.
func (d *Daemon) recordRollbackPoint(ctx context.Context, cli docker.Client, c docker.Container, oldImage, newImage string) {
	policy, enabled := d.rollbackPolicy()
	if !enabled {
		return
	}
	var rec retention.Record
	err := updateRollbackJournal(func(j *retention.Journal) error {
		generation := 0
		for _, entry := range j.Entries {
			if entry.Generation > generation {
				generation = entry.Generation
			}
		}
		rec = retention.Record{
			ContainerID:   c.ID,
			ContainerName: containerName(c),
			OldImageID:    oldImage,
			NewImageID:    newImage,
			Timestamp:     d.now().UTC(),
			Generation:    generation + 1,
		}
		if err := j.Append(nil, rec); err != nil {
			return err
		}
		d.pruneRollbackJournal(ctx, cli, j, policy, rec.ContainerID)
		return nil
	})
	if err != nil {
		logging.Get().Warn().Err(err).Str("container", c.ID).Msg("failed to record rollback point; discarding the retained container")
		d.discardRollbackPoint(ctx, cli, c.ID)
		return
	}
	logging.Get().Info().Str("container", c.ID).Str("name", rec.ContainerName).Msg("retained rollback point")
}

// discardRollbackPoint removes a retained container whose journal entry could
// not be written, so it does not linger forever. Failures clear the retained
// mark instead, letting startup recovery deal with the container.
func (d *Daemon) discardRollbackPoint(ctx context.Context, cli docker.Client, containerID string) {
	remover, canRemove := cli.(containerRemover)
	if canRemove {
		err := remover.RemoveContainer(ctx, containerID)
		if err == nil {
			if err := state.RemoveRenameRecordByContainerID(containerID); err != nil {
				logging.Get().Warn().Err(err).Str("container", containerID).Msg("failed to clear rename record after discarding rollback point")
			}
			return
		}
		logging.Get().Warn().Err(err).Str("container", containerID).Msg("failed to remove unjournaled retained container")
	}
	if err := state.SetRenameRecordRetainedByContainerID(containerID, false); err != nil {
		logging.Get().Warn().Err(err).Str("container", containerID).Msg("failed to unmark unjournaled retained container")
	}
}

// pruneRollbackJournal removes records outside the policy and their retained
// containers. A record whose container could not be removed is kept so the
// next update retries. protectID is the record just added and is never pruned.
func (d *Daemon) pruneRollbackJournal(ctx context.Context, cli docker.Client, j *retention.Journal, policy retention.Policy, protectID string) {
	keep, prune := policy.Keep(j.Entries, d.now())
	for _, rec := range prune {
		if rec.ContainerID == protectID {
			keep = append(keep, rec)
			continue
		}
		if err := d.removeRetainedPoint(ctx, cli, rec); err != nil {
			logging.Get().Warn().Err(err).Str("container", rec.ContainerID).Msg("failed to prune retained rollback container; keeping its record")
			keep = append(keep, rec)
		}
	}
	j.Entries = keep
}

// removeRetainedPoint deletes a retained container and its bookkeeping. A
// container that is already gone only loses its records.
func (d *Daemon) removeRetainedPoint(ctx context.Context, cli docker.Client, rec retention.Record) error {
	exists, err := containerExists(ctx, cli, rec.ContainerID)
	if err != nil {
		return err
	}
	if exists {
		remover, ok := cli.(containerRemover)
		if !ok {
			return errors.New("docker client cannot remove containers")
		}
		if stopper, ok := cli.(containerStopper); ok {
			_ = stopper.StopContainer(ctx, rec.ContainerID)
		}
		if err := remover.RemoveContainer(ctx, rec.ContainerID); err != nil {
			return err
		}
	}
	if err := state.RemoveRenameRecordByContainerID(rec.ContainerID); err != nil {
		logging.Get().Warn().Err(err).Str("container", rec.ContainerID).Msg("failed to clear rename record of pruned rollback point")
	}
	return nil
}

// containerExists reports whether a container ID is known to the client.
func containerExists(ctx context.Context, cli docker.Client, containerID string) (bool, error) {
	list, err := cli.ListAllContainers(ctx)
	if err != nil {
		return false, err
	}
	for _, c := range list {
		if c.ID == containerID || strings.HasPrefix(c.ID, containerID) {
			return true, nil
		}
	}
	return false, nil
}

// Rollback restores the retained rollback point matching target (a container
// name or ID, or the retained "-old-" name). The container currently owning
// the original name is set aside, the retained container is renamed back and
// started, and its journal entry is dropped. The set-aside container is only
// removed after the rollback succeeded; on failure it is restored.
func Rollback(ctx context.Context, hosts []Host, target string) (retention.Record, error) {
	target = strings.TrimSpace(strings.TrimPrefix(target, "/"))
	if target == "" {
		return retention.Record{}, errors.New("rollback target is empty")
	}
	points, err := ListRollbackPoints()
	if err != nil {
		return retention.Record{}, err
	}
	rec, ok := findRollbackRecord(points, target)
	if !ok {
		// The target may be the retained container's current "-old-" name.
		if _, c, found := findContainerByName(ctx, hosts, target); found {
			rec, ok = findRollbackRecord(points, c.ID)
		}
	}
	if !ok {
		return retention.Record{}, fmt.Errorf("no retained rollback point matches %q", target)
	}

	cli, retained, err := findContainerByID(ctx, hosts, rec.ContainerID)
	if err != nil {
		return retention.Record{}, err
	}
	starter, ok := cli.(containerStarter)
	if !ok {
		return retention.Record{}, errors.New("docker client cannot start containers; rollback is not supported on this host")
	}

	origName := strings.TrimPrefix(rec.ContainerName, "/")
	if origName == "" {
		origName = originalNameForRetained(retained)
	}
	if origName == "" {
		return retention.Record{}, fmt.Errorf("cannot determine the original name of retained container %s", rec.ContainerID)
	}

	// Move the current container out of the way without destroying it yet.
	currentCli, current, hasCurrent := findContainerByName(ctx, hosts, origName)
	var displaced *displacedContainer
	if hasCurrent && current.ID != retained.ID {
		displaced, err = displaceContainer(ctx, currentCli, current)
		if err != nil {
			return retention.Record{}, err
		}
	}

	retainedName := containerName(retained)
	if err := cli.RenameContainer(ctx, retained.ID, origName); err != nil {
		if displaced != nil {
			displaced.restore(ctx)
		}
		return retention.Record{}, fmt.Errorf("rename retained container %s to %s: %w", retained.ID, origName, err)
	}
	if err := starter.StartContainer(ctx, retained.ID); err != nil {
		// Put the retained name back so the journal still points at it.
		if retainedName != "" {
			_ = cli.RenameContainer(ctx, retained.ID, retainedName)
		}
		if displaced != nil {
			displaced.restore(ctx)
		}
		return retention.Record{}, fmt.Errorf("start retained container %s: %w", retained.ID, err)
	}
	if displaced != nil {
		displaced.discard(ctx)
	}
	if err := removeRollbackRecord(rec.ContainerID); err != nil {
		return rec, fmt.Errorf("container %s restored but its rollback record could not be removed: %w", origName, err)
	}
	if err := state.RemoveRenameRecordByContainerID(retained.ID); err != nil {
		logging.Get().Warn().Err(err).Str("container", retained.ID).Msg("failed to clear rename record after rollback")
	}
	return rec, nil
}

// displacedContainer is the container that owned the original name before a
// rollback and was renamed aside. It is restored when the rollback fails and
// removed when it succeeds.
type displacedContainer struct {
	cli  docker.Client
	c    docker.Container
	name string // temporary name it was moved to
	orig string // original name
}

// displaceContainer stops the current container and renames it aside so the
// retained container can take its name.
func displaceContainer(ctx context.Context, cli docker.Client, c docker.Container) (*displacedContainer, error) {
	orig := containerName(c)
	if orig == "" {
		return nil, fmt.Errorf("container %s has no name to restore", c.ID)
	}
	if stopper, ok := cli.(containerStopper); ok {
		_ = stopper.StopContainer(ctx, c.ID) // not running is not an error
	}
	tmp := fmt.Sprintf("dockhand-rollback-%d", time.Now().UnixNano())
	if err := cli.RenameContainer(ctx, c.ID, tmp); err != nil {
		return nil, fmt.Errorf("rename current container %s aside: %w", c.ID, err)
	}
	return &displacedContainer{cli: cli, c: c, name: tmp, orig: orig}, nil
}

// restore puts the displaced container back under its original name and
// restarts it when possible.
func (p *displacedContainer) restore(ctx context.Context) {
	if err := p.cli.RenameContainer(ctx, p.c.ID, p.orig); err != nil {
		logging.Get().Warn().Err(err).Str("container", p.c.ID).Str("name", p.orig).Msg("failed to restore displaced container name")
		return
	}
	if starter, ok := p.cli.(containerStarter); ok {
		if err := starter.StartContainer(ctx, p.c.ID); err != nil {
			logging.Get().Warn().Err(err).Str("container", p.c.ID).Msg("failed to restart displaced container")
		}
	}
}

// discard removes the displaced container after a successful rollback. A
// missing remover leaves it stopped under its temporary name.
func (p *displacedContainer) discard(ctx context.Context) {
	remover, ok := p.cli.(containerRemover)
	if !ok {
		logging.Get().Warn().Str("container", p.c.ID).Str("name", p.name).Msg("docker client cannot remove the displaced container; it is stopped and left in place")
		return
	}
	if err := remover.RemoveContainer(ctx, p.c.ID); err != nil {
		logging.Get().Warn().Err(err).Str("container", p.c.ID).Msg("failed to remove displaced container after rollback")
	}
}

// removeRollbackRecord drops one record from the journal.
func removeRollbackRecord(containerID string) error {
	return updateRollbackJournal(func(j *retention.Journal) error {
		kept := j.Entries[:0]
		for _, rec := range j.Entries {
			if rec.ContainerID != containerID {
				kept = append(kept, rec)
			}
		}
		j.Entries = kept
		return nil
	})
}

// findRollbackRecord returns the newest record matching a container name, full
// ID or ID prefix.
func findRollbackRecord(records []retention.Record, target string) (retention.Record, bool) {
	var best retention.Record
	found := false
	for _, rec := range records {
		match := rec.ContainerID == target ||
			(target != "" && strings.HasPrefix(rec.ContainerID, target)) ||
			strings.TrimPrefix(rec.ContainerName, "/") == target
		if !match {
			continue
		}
		if !found || recordNewer(rec, best) {
			best = rec
			found = true
		}
	}
	return best, found
}

// findContainerByID locates a container across hosts.
func findContainerByID(ctx context.Context, hosts []Host, containerID string) (docker.Client, docker.Container, error) {
	for _, h := range hosts {
		list, err := h.Client.ListAllContainers(ctx)
		if err != nil {
			logging.Get().Warn().Err(err).Str("host", h.Name).Msg("failed listing containers for rollback")
			continue
		}
		for _, c := range list {
			if c.ID == containerID || strings.HasPrefix(c.ID, containerID) {
				return h.Client, c, nil
			}
		}
	}
	return nil, docker.Container{}, fmt.Errorf("retained container %s not found on any host", containerID)
}

// findContainerByName locates a container by any of its names across hosts.
func findContainerByName(ctx context.Context, hosts []Host, name string) (docker.Client, docker.Container, bool) {
	name = strings.TrimPrefix(name, "/")
	for _, h := range hosts {
		list, err := h.Client.ListAllContainers(ctx)
		if err != nil {
			continue
		}
		for _, c := range list {
			for _, n := range c.Names {
				if strings.TrimPrefix(n, "/") == name {
					return h.Client, c, true
				}
			}
		}
	}
	return nil, docker.Container{}, false
}

// originalNameForRetained derives the original container name from a retained
// container's "-old-" name or its persisted rename record.
func originalNameForRetained(c docker.Container) string {
	for _, n := range c.Names {
		if m := oldContainerNameRe.FindStringSubmatch(strings.TrimPrefix(n, "/")); m != nil {
			return m[1]
		}
	}
	if rec, found, err := state.GetRenameRecordByContainerID(c.ID); err == nil && found {
		return rec.OrigName
	}
	return ""
}

// hasOldContainerName reports whether any name looks like a retained
// "-old-" name.
func hasOldContainerName(names []string) bool {
	for _, n := range names {
		if oldContainerNameRe.MatchString(strings.TrimPrefix(n, "/")) {
			return true
		}
	}
	return false
}

// isRetainedContainer reports whether c is a rollback point that normal
// management must leave alone.
func (d *Daemon) isRetainedContainer(c docker.Container) bool {
	if c.Labels[docker.RollbackRetainedLabel] == "true" {
		return true
	}
	if !hasOldContainerName(c.Names) {
		return false
	}
	if rec, found, err := state.GetRenameRecordByContainerID(c.ID); err == nil && found && rec.Retained {
		return true
	}
	points, err := ListRollbackPoints()
	if err != nil {
		return false
	}
	for _, rec := range points {
		if rec.ContainerID == c.ID {
			return true
		}
	}
	return false
}
