// Package history maintains a best-effort audit trail of container updates.
//
// Records are appended as one JSON object per line (JSONL) to
// dockhand_history.jsonl under the Dockhand state directory. Every operation
// in this package is best-effort by design: callers must be able to ignore an
// error and continue with the update they were performing.
package history

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// FileName is the audit trail file created under the state directory.
const FileName = "dockhand_history.jsonl"

// DefaultMaxSize is the size at which the history file is rotated to
// FileName+".1" (5 MiB).
const DefaultMaxSize int64 = 5 << 20

// Result describes the outcome of an update attempt.
type Result string

const (
	// Success means the container was recreated successfully.
	Success Result = "success"
	// Failure means the update failed without a rollback being reported.
	Failure Result = "failure"
	// Rollback means the update failed and the previous container was
	// restored (possibly incompletely; Error carries the details).
	Rollback Result = "rollback"
)

// Record is a single update-history entry.
type Record struct {
	Timestamp     time.Time `json:"timestamp"`
	ContainerID   string    `json:"container_id"`
	ContainerName string    `json:"container_name,omitempty"`
	OldImage      string    `json:"old_image,omitempty"`
	NewImage      string    `json:"new_image,omitempty"`
	Result        Result    `json:"result"`
	Error         string    `json:"error,omitempty"`
	DurationMS    int64     `json:"duration_ms"`
	// Verified is the image signature verification outcome. It is nil (and
	// omitted from JSON) when verification was not attempted, so records
	// written before the field existed keep their meaning.
	Verified *bool `json:"verified,omitempty"`
}

var (
	// mu serializes appends and rotation inside this process. Cross-process
	// appends still work because records are written with O_APPEND.
	mu sync.Mutex
	// maxSize is a variable so tests can lower the rotation threshold.
	maxSize = DefaultMaxSize
)

// StateDir returns the directory holding Dockhand state.
//
// It mirrors the resolution used by internal/state (DOCKHAND_STATE_DIR first,
// then /var/lib/dockhand when writable, then the working directory, then the
// system temp directory) without importing it, so the two packages stay
// independent.
func StateDir() string {
	if dir := os.Getenv("DOCKHAND_STATE_DIR"); dir != "" {
		// Clean and absolutize the provided directory. If it cannot be
		// resolved, fall through to the defaults.
		dir = filepath.Clean(dir)
		if !filepath.IsAbs(dir) {
			if abs, err := filepath.Abs(dir); err == nil {
				dir = abs
			} else {
				dir = ""
			}
		}
		if dir != "" {
			return dir
		}
	}
	defaultDir := "/var/lib/dockhand"
	if writableDir(defaultDir) {
		return defaultDir
	}
	if wd, err := os.Getwd(); err == nil && writableDir(wd) {
		return wd
	}
	return os.TempDir()
}

// FilePath returns the absolute path of the history file.
func FilePath() string {
	return filepath.Join(StateDir(), FileName)
}

// writableDir reports whether dir exists (or can be created) and accepts
// writes by the current process.
func writableDir(dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".dockhand-history-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// Append adds one record to the history file. A zero Timestamp is filled in
// with the current UTC time. The file is rotated when it reaches the size cap.
func Append(r Record) error {
	if r.Timestamp.IsZero() {
		r.Timestamp = time.Now().UTC()
	}
	path := FilePath()
	mu.Lock()
	defer mu.Unlock()
	return appendFile(path, r, maxSize)
}

// appendFile writes r to path, rotating first when path has reached limit.
// Callers must hold mu when concurrent appends are possible.
func appendFile(path string, r Record, limit int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	root, name, err := openHistoryRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if limit > 0 {
		if fi, statErr := root.Stat(name); statErr == nil && fi.Size() >= limit {
			if err := rotate(root, name); err != nil {
				return err
			}
		}
	}

	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// openHistoryRoot confines all file operations for path to its parent
// directory, so a crafted path or symlink cannot escape it.
func openHistoryRoot(path string) (*os.Root, string, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	return root, filepath.Base(path), nil
}

// rotate moves the current history file aside, replacing any older backup.
func rotate(root *os.Root, name string) error {
	backup := name + ".1"
	_ = root.Remove(backup)
	if err := root.Rename(name, backup); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ReadAll returns every well-formed record in the history file. Malformed or
// partially written lines are skipped so one bad line cannot hide the rest of
// the audit trail. A missing file yields an empty slice and no error.
func ReadAll() ([]Record, error) {
	return ReadFile(FilePath())
}

// ReadFile is ReadAll for an explicit path.
func ReadFile(path string) ([]Record, error) {
	root, name, err := openHistoryRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(name)
	if err != nil {
		if os.IsNotExist(err) {
			return []Record{}, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	records := make([]Record, 0)
	scanner := bufio.NewScanner(f)
	// Allow long single records (for example a very long error text).
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil {
			continue
		}
		records = append(records, r)
	}
	if err := scanner.Err(); err != nil {
		return records, err
	}
	return records, nil
}
