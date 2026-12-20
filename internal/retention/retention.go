// Package retention implements the pure policy logic behind Dockhand's
// rollback retention and image cleanup.
//
// A rollback point is captured whenever a container is replaced: the old
// container and image are kept so a bad update can be reverted. Policy bounds
// those records by count and age, ImagePolicy bounds the images left behind,
// and Journal stores records as JSON lines (JSONL) and prunes itself.
//
// The package never touches the filesystem, the Docker daemon or a global
// clock. It works on plain values, an explicit now, optional injected clocks
// and io.Reader/io.Writer, leaving I/O, locking and persistence to the daemon
// and state layers.
package retention

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Record is one retained rollback point: the container and image that were
// replaced, and what replaced them.
type Record struct {
	// ContainerID is the ID of the replaced container.
	ContainerID string `json:"container_id"`
	// ContainerName is the human-readable name of the replaced container.
	ContainerName string `json:"container_name,omitempty"`
	// OldImageID is the image the replaced container ran.
	OldImageID string `json:"old_image_id,omitempty"`
	// NewImageID is the image that replaced it.
	NewImageID string `json:"new_image_id,omitempty"`
	// Timestamp is when the rollback point was recorded.
	Timestamp time.Time `json:"timestamp"`
	// Generation is a monotonically increasing counter used to order records
	// that share a timestamp. Higher generations are newer.
	Generation int `json:"generation,omitempty"`
}

// Policy bounds how many rollback records are retained and how old images may
// get. The zero value keeps everything: zero means "no limit" for every field.
// Negative values are rejected by Validate.
type Policy struct {
	// KeepLastN keeps at most the N newest records. Zero means no count limit.
	KeepLastN int `json:"keep_last_n"`
	// KeepFor keeps records no older than this duration. Zero means no age
	// limit.
	KeepFor time.Duration `json:"keep_for"`
	// MaxAge is the maximum age of images considered by ImagesToRemove. Zero
	// means no age limit. Keep ignores MaxAge because records expire through
	// KeepFor.
	MaxAge time.Duration `json:"max_age"`
	// Clock supplies the current time to Now and to Keep when they are called
	// without an explicit time. It is optional and is never persisted.
	Clock func() time.Time `json:"-"`
}

// Validate reports whether the policy is usable. Counts and durations must not
// be negative; zero means "no limit" and is valid.
func (p Policy) Validate() error {
	if p.KeepLastN < 0 {
		return fmt.Errorf("keep-last count must not be negative: %d", p.KeepLastN)
	}
	if p.KeepFor < 0 {
		return fmt.Errorf("keep duration must not be negative: %s", p.KeepFor)
	}
	if p.MaxAge < 0 {
		return fmt.Errorf("max age must not be negative: %s", p.MaxAge)
	}
	return nil
}

// Now returns the current time from Clock, or time.Now when no clock is set.
func (p Policy) Now() time.Time {
	if p.Clock != nil {
		return p.Clock()
	}
	return time.Now()
}

// Keep splits records into the ones to keep and the ones to prune.
//
// Records are considered newest first (Timestamp descending, then Generation
// descending, then ContainerID ascending, with the remaining fields as final
// tie breakers), so the outcome does not depend on the order of the input. A
// record is kept while fewer than KeepLastN records have been kept and it is
// not older than KeepFor; a zero limit is ignored. If now is the zero time it
// is taken from the policy clock (Now).
//
// The input slice is not modified. Both results are in newest-first order.
func (p Policy) Keep(records []Record, now time.Time) (keep, prune []Record) {
	if now.IsZero() {
		now = p.Now()
	}
	sorted := make([]Record, len(records))
	copy(sorted, records)
	sort.SliceStable(sorted, func(i, j int) bool { return recordLess(sorted[i], sorted[j]) })

	for _, rec := range sorted {
		if p.KeepLastN > 0 && len(keep) >= p.KeepLastN {
			prune = append(prune, rec)
			continue
		}
		if p.KeepFor > 0 && now.Sub(rec.Timestamp) > p.KeepFor {
			prune = append(prune, rec)
			continue
		}
		keep = append(keep, rec)
	}
	return keep, prune
}

// recordLess orders records newest first with deterministic tie breakers.
func recordLess(a, b Record) bool {
	if c := a.Timestamp.Compare(b.Timestamp); c != 0 {
		return c > 0
	}
	if a.Generation != b.Generation {
		return a.Generation > b.Generation
	}
	if a.ContainerID != b.ContainerID {
		return a.ContainerID < b.ContainerID
	}
	if a.ContainerName != b.ContainerName {
		return a.ContainerName < b.ContainerName
	}
	if a.OldImageID != b.OldImageID {
		return a.OldImageID < b.OldImageID
	}
	return a.NewImageID < b.NewImageID
}

// ImageMode selects how unused images are cleaned up.
type ImageMode string

const (
	// ImageModeNone disables image cleanup.
	ImageModeNone ImageMode = "none"
	// ImageModeOld removes every unused image: the classic "remove the old
	// image after an update" behavior.
	ImageModeOld ImageMode = "old"
	// ImageModeKeepLast keeps the KeepLast newest images and removes older
	// unused ones.
	ImageModeKeepLast ImageMode = "keep-last"
	// ImageModeAge keeps images younger than MaxAge and removes older unused
	// ones.
	ImageModeAge ImageMode = "age"
)

// ImagePolicy decides which unused images may be removed after an update.
//
// The zero value has an empty Mode and is invalid; use ImageModeNone for "do
// not clean up". Fields that the selected mode does not use are ignored.
type ImagePolicy struct {
	// Mode selects the cleanup strategy.
	Mode ImageMode `json:"mode"`
	// KeepLast is the number of newest images kept by ImageModeKeepLast. Zero
	// means no count limit, so nothing is removed by count.
	KeepLast int `json:"keep_last"`
	// MaxAge is the age limit for ImageModeAge. Zero means no age limit.
	MaxAge time.Duration `json:"max_age"`
}

// Validate reports whether the policy is usable: the mode must be known and
// the count and duration must not be negative.
func (p ImagePolicy) Validate() error {
	switch p.Mode {
	case ImageModeNone, ImageModeOld, ImageModeKeepLast, ImageModeAge:
	default:
		return fmt.Errorf("unknown image cleanup mode %q: want %q, %q, %q or %q",
			p.Mode, ImageModeNone, ImageModeOld, ImageModeKeepLast, ImageModeAge)
	}
	if p.KeepLast < 0 {
		return fmt.Errorf("keep-last count must not be negative: %d", p.KeepLast)
	}
	if p.MaxAge < 0 {
		return fmt.Errorf("max age must not be negative: %s", p.MaxAge)
	}
	return nil
}

// ParseImagePolicy parses an image cleanup policy from its string form.
//
// Accepted forms are "none", "old", "keep-last:N" and "age:DURATION", where
// N is a non-negative integer and DURATION is a Go duration such as "720h".
// Surrounding space is ignored. The result is validated before it is returned.
func ParseImagePolicy(spec string) (ImagePolicy, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return ImagePolicy{}, errors.New("empty image cleanup policy")
	}
	mode, param, hasParam := strings.Cut(spec, ":")
	mode = strings.TrimSpace(mode)
	param = strings.TrimSpace(param)
	if param == "" {
		hasParam = false
	}

	p := ImagePolicy{Mode: ImageMode(mode)}
	switch p.Mode {
	case ImageModeNone, ImageModeOld:
		if hasParam {
			return ImagePolicy{}, fmt.Errorf("image cleanup mode %q takes no parameter: %q", mode, spec)
		}
	case ImageModeKeepLast:
		if !hasParam {
			return ImagePolicy{}, fmt.Errorf("image cleanup mode %q requires a count, for example %q", mode, "keep-last:3")
		}
		n, err := strconv.Atoi(param)
		if err != nil {
			return ImagePolicy{}, fmt.Errorf("invalid image count %q: %w", param, err)
		}
		p.KeepLast = n
	case ImageModeAge:
		if !hasParam {
			return ImagePolicy{}, fmt.Errorf("image cleanup mode %q requires a duration, for example %q", mode, "age:720h")
		}
		d, err := time.ParseDuration(param)
		if err != nil {
			return ImagePolicy{}, fmt.Errorf("invalid image max age %q: %w", param, err)
		}
		p.MaxAge = d
	default:
		return ImagePolicy{}, fmt.Errorf("unknown image cleanup mode %q", mode)
	}

	if err := p.Validate(); err != nil {
		return ImagePolicy{}, fmt.Errorf("invalid image cleanup policy %q: %w", spec, err)
	}
	return p, nil
}

// ImageCandidate is one local image considered for cleanup.
type ImageCandidate struct {
	// ID is the image ID (or digest) used for removal. Candidates sharing an
	// ID are treated as the same image.
	ID string `json:"id"`
	// CreatedAt is when the image was built.
	CreatedAt time.Time `json:"created_at"`
	// InUse reports whether a container, running or stopped, references it.
	InUse bool `json:"in_use"`
}

// ImagesToRemove returns the IDs of images that policy allows to delete.
//
// In-use images are never returned. Candidates sharing an ID are treated as
// one image: if any of them is in use or kept, the ID is not returned. Empty
// IDs are never returned because they cannot be removed safely. An invalid
// policy is treated like "none": nothing is removed.
//
// For ImageModeKeepLast the newest KeepLast candidates are kept, counting
// in-use images too; in-use images are kept in addition, so more than
// KeepLast images may survive. Recency ties are broken by ID. The result is
// sorted and contains each ID at most once.
func ImagesToRemove(policy ImagePolicy, candidates []ImageCandidate, now time.Time) []string {
	if policy.Validate() != nil || policy.Mode == ImageModeNone {
		return nil
	}

	sorted := make([]ImageCandidate, len(candidates))
	copy(sorted, candidates)
	sort.SliceStable(sorted, func(i, j int) bool {
		if c := sorted[i].CreatedAt.Compare(sorted[j].CreatedAt); c != 0 {
			return c > 0
		}
		return sorted[i].ID < sorted[j].ID
	})

	keep := make(map[string]bool, len(sorted))
	for _, c := range sorted {
		if c.InUse {
			keep[c.ID] = true
		}
	}

	switch policy.Mode {
	case ImageModeOld:
		// Only in-use images are kept.
	case ImageModeKeepLast:
		if policy.KeepLast > 0 {
			for i, c := range sorted {
				if i >= policy.KeepLast {
					break
				}
				keep[c.ID] = true
			}
		} else {
			for _, c := range sorted {
				keep[c.ID] = true
			}
		}
	case ImageModeAge:
		if policy.MaxAge > 0 {
			for _, c := range sorted {
				if now.Sub(c.CreatedAt) <= policy.MaxAge {
					keep[c.ID] = true
				}
			}
		} else {
			for _, c := range sorted {
				keep[c.ID] = true
			}
		}
	}

	remove := make(map[string]bool)
	for _, c := range candidates {
		if c.ID == "" || c.InUse || keep[c.ID] {
			continue
		}
		remove[c.ID] = true
	}
	if len(remove) == 0 {
		return nil
	}
	ids := make([]string, 0, len(remove))
	for id := range remove {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Journal is an in-memory list of rollback records that reads and writes as
// JSON lines (JSONL): one JSON object per record.
//
// Load, Append and WriteTo do the encoding, so a journal file can be appended
// to and reparsed without rewriting it. Prune drops records with a Policy. The
// zero value is an empty journal ready to use.
type Journal struct {
	// Entries are the records currently in the journal.
	Entries []Record
}

// Load reads a JSONL journal from r.
//
// Blank lines are ignored and malformed lines are skipped, so a partially
// written trailing entry cannot hide the valid rollback points before it. A
// read error is returned.
func Load(r io.Reader) (*Journal, error) {
	j := &Journal{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		j.Entries = append(j.Entries, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read retention journal: %w", err)
	}
	return j, nil
}

// Append adds rec to the journal and writes it as one JSONL line to w. A nil
// w only updates the in-memory journal. The in-memory entry is added only
// after the write succeeds.
func (j *Journal) Append(w io.Writer, rec Record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal retention record: %w", err)
	}
	if w != nil {
		line = append(line, '\n')
		if _, err := w.Write(line); err != nil {
			return fmt.Errorf("write retention record: %w", err)
		}
	}
	j.Entries = append(j.Entries, rec)
	return nil
}

// WriteTo writes every entry as one JSONL line to w and implements
// io.WriterTo. It returns the number of bytes written.
func (j *Journal) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for _, rec := range j.Entries {
		line, err := json.Marshal(rec)
		if err != nil {
			return total, fmt.Errorf("marshal retention record: %w", err)
		}
		line = append(line, '\n')
		n, err := w.Write(line)
		total += int64(n)
		if err != nil {
			return total, fmt.Errorf("write retention record: %w", err)
		}
	}
	return total, nil
}

// Prune applies p at now, drops the pruned entries from the journal and
// returns them. The remaining entries are ordered newest first, as Keep
// produces them. If now is the zero time it is taken from the policy clock.
func (j *Journal) Prune(p Policy, now time.Time) (pruned []Record) {
	keep, pruned := p.Keep(j.Entries, now)
	j.Entries = keep
	return pruned
}
