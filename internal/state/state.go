package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// RenameRecord records a rename performed by Dockhand
type RenameRecord struct {
	ContainerID string    `json:"container_id"`
	TmpName     string    `json:"tmp_name"`
	OrigName    string    `json:"orig_name"`
	Timestamp   time.Time `json:"timestamp"`
	// Retained marks the renamed container as a rollback point kept by the
	// rollback retention policy. Recovery must leave such containers alone.
	Retained bool `json:"retained,omitempty"`
}

var mu sync.Mutex

const stateFileName = "dockhand_state.json"

// writableDir reports whether dir exists (or can be created) and accepts
// writes by the current process.
func writableDir(dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".dockhand-write-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func stateFilePath() string {
	if dir := os.Getenv("DOCKHAND_STATE_DIR"); dir != "" {
		// Validate and canonicalize the provided directory to avoid
		// accidental path traversal or relative paths coming from the
		// environment. If the env value cannot be resolved to an absolute
		// clean path, ignore it and fall through to defaults.
		dir = filepath.Clean(dir)
		if !filepath.IsAbs(dir) {
			if abs, err := filepath.Abs(dir); err == nil {
				dir = abs
			} else {
				dir = ""
			}
		}
		if dir != "" {
			return filepath.Join(dir, stateFileName)
		}
	}
	// Prefer a persistent location under /var/lib/dockhand when possible; fall back to the current working dir
	// to avoid relying on ephemeral temp directories that may be cleared on reboot.
	// Note: MkdirAll succeeds when the directory already exists even if it is
	// not writable, so probe with an actual write before choosing it.
	defaultDir := "/var/lib/dockhand"
	if writableDir(defaultDir) {
		return filepath.Join(defaultDir, stateFileName)
	}
	if wd, err := os.Getwd(); err == nil && writableDir(wd) {
		return filepath.Join(wd, stateFileName)
	}
	// Last resort: use temp dir
	return filepath.Join(os.TempDir(), stateFileName)
}

// Dir returns the directory holding Dockhand state, resolved the same way as
// the state file. Other state files (history, rollback journal) live there too.
func Dir() string {
	return filepath.Dir(stateFilePath())
}

// loadAll reads state file WITHOUT acquiring the package mutex. Caller must hold the lock if concurrent access is possible.
func loadAllUnlocked() (map[string]RenameRecord, error) {
	p := stateFilePath()
	// Sanitize and validate the produced path to avoid path traversal or unexpected filenames.
	p = filepath.Clean(p)
	if filepath.Base(p) != stateFileName {
		return nil, fmt.Errorf("invalid state file path")
	}
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("resolve state file path: %w", err)
		}
		p = abs
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]RenameRecord), nil
		}
		return nil, fmt.Errorf("load state: %w", err)
	}
	out := make(map[string]RenameRecord)
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("unmarshal state: %w", err)
	}
	if out == nil {
		// A JSON "null" document unmarshals into a nil map without error.
		out = make(map[string]RenameRecord)
	}
	return out, nil
}

// saveAll writes state file WITHOUT acquiring the package mutex. Caller must hold the lock if concurrent access is possible.
func saveAllUnlocked(m map[string]RenameRecord) error {
	p := stateFilePath()
	// Sanitize and validate the produced path
	p = filepath.Clean(p)
	if filepath.Base(p) != stateFileName {
		return fmt.Errorf("invalid state file path")
	}
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return fmt.Errorf("resolve state file path: %w", err)
		}
		p = abs
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	// Ensure directory exists with restrictive permissions
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir state dir: %w", err)
	}

	// Write atomically: a crash mid-write must never truncate the previous
	// state, otherwise recovery records are lost exactly when they matter.
	tmp, err := os.CreateTemp(dir, stateFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, p); err != nil {
		return fmt.Errorf("replace state file: %w", err)
	}
	// #nosec G304 -- dir is the already-validated state directory
	if root, err := os.OpenRoot(dir); err == nil {
		if d, err := root.Open("."); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
		_ = root.Close()
	}
	return nil
}

// AddRenameRecord persists a rename record keyed by the temporary name. This function holds the package mutex
// for the entire read-modify-write cycle to avoid lost updates.
func AddRenameRecord(r RenameRecord) error {
	mu.Lock()
	defer mu.Unlock()
	m, err := loadAllUnlocked()
	if err != nil {
		return err
	}
	m[r.TmpName] = r
	return saveAllUnlocked(m)
}

// RemoveRenameRecordByTmpName removes a rename record by the temporary name. Protected by the package mutex.
func RemoveRenameRecordByTmpName(tmp string) error {
	mu.Lock()
	defer mu.Unlock()
	m, err := loadAllUnlocked()
	if err != nil {
		return err
	}
	delete(m, tmp)
	return saveAllUnlocked(m)
}

// RemoveRenameRecordByContainerID removes any records matching the container ID. Protected by the package mutex.
func RemoveRenameRecordByContainerID(containerID string) error {
	mu.Lock()
	defer mu.Unlock()
	m, err := loadAllUnlocked()
	if err != nil {
		return err
	}
	for k, v := range m {
		if v.ContainerID == containerID {
			delete(m, k)
		}
	}
	return saveAllUnlocked(m)
}

// GetRenameRecordByTmpName looks up a record by temporary name
func GetRenameRecordByTmpName(tmp string) (RenameRecord, bool, error) {
	mu.Lock()
	defer mu.Unlock()
	m, err := loadAllUnlocked()
	if err != nil {
		return RenameRecord{}, false, err
	}
	r, ok := m[tmp]
	return r, ok, nil
}

// GetRenameRecordByContainerID returns the first rename record for containerID.
func GetRenameRecordByContainerID(containerID string) (RenameRecord, bool, error) {
	mu.Lock()
	defer mu.Unlock()
	m, err := loadAllUnlocked()
	if err != nil {
		return RenameRecord{}, false, err
	}
	for _, r := range m {
		if r.ContainerID == containerID {
			return r, true, nil
		}
	}
	return RenameRecord{}, false, nil
}

// SetRenameRecordRetainedByContainerID marks (or unmarks) every rename record
// for containerID as a retained rollback point. It is idempotent and does
// nothing when no record exists.
func SetRenameRecordRetainedByContainerID(containerID string, retained bool) error {
	mu.Lock()
	defer mu.Unlock()
	m, err := loadAllUnlocked()
	if err != nil {
		return err
	}
	changed := false
	for k, v := range m {
		if v.ContainerID != containerID || v.Retained == retained {
			continue
		}
		v.Retained = retained
		m[k] = v
		changed = true
	}
	if !changed {
		return nil
	}
	return saveAllUnlocked(m)
}

// GetAllRenameRecords returns all persisted rename records
func GetAllRenameRecords() (map[string]RenameRecord, error) {
	mu.Lock()
	defer mu.Unlock()
	return loadAllUnlocked()
}
