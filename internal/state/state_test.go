package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStateCRUD(t *testing.T) {
	dir := t.TempDir()
	// Use temp dir for state file
	t.Setenv("DOCKHAND_STATE_DIR", dir)

	r := RenameRecord{
		ContainerID: "cid-1",
		TmpName:     "tmp-a",
		OrigName:    "orig-a",
		Timestamp:   time.Now().UTC(),
	}

	if err := AddRenameRecord(r); err != nil {
		t.Fatalf("AddRenameRecord failed: %v", err)
	}

	got, ok, err := GetRenameRecordByTmpName(r.TmpName)
	if err != nil {
		t.Fatalf("GetRenameRecordByTmpName returned error: %v", err)
	}
	if !ok {
		t.Fatalf("expected record to exist")
	}
	if got.ContainerID != r.ContainerID || got.OrigName != r.OrigName {
		t.Fatalf("record mismatch: got %+v want %+v", got, r)
	}

	// Add second record
	r2 := RenameRecord{ContainerID: "cid-2", TmpName: "tmp-b", OrigName: "orig-b", Timestamp: time.Now().UTC()}
	if err := AddRenameRecord(r2); err != nil {
		t.Fatalf("AddRenameRecord r2 failed: %v", err)
	}

	all, err := GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords failed: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 records, got %d", len(all))
	}

	// Remove by tmp name
	if err := RemoveRenameRecordByTmpName(r.TmpName); err != nil {
		t.Fatalf("RemoveRenameRecordByTmpName failed: %v", err)
	}
	all, err = GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords after remove failed: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("expected 1 record after remove, got %d", len(all))
	}

	// Remove by container ID
	if err := RemoveRenameRecordByContainerID(r2.ContainerID); err != nil {
		t.Fatalf("RemoveRenameRecordByContainerID failed: %v", err)
	}
	all, err = GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords after remove by id failed: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("expected 0 records after remove by id, got %d", len(all))
	}

	// Ensure file exists in temp dir (state file was created then removed)
	stateFile := filepath.Join(dir, stateFileName)
	if _, err := os.Stat(stateFile); err == nil {
		// file may exist (empty map saved) or be removed; ensure cleanup on test end
		_ = os.Remove(stateFile)
	}
}

func TestStateHandlesNullDocument(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKHAND_STATE_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte("null"), 0o600); err != nil {
		t.Fatalf("write null state: %v", err)
	}
	all, err := GetAllRenameRecords()
	if err != nil {
		t.Fatalf("GetAllRenameRecords on null file: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("expected empty map, got %d records", len(all))
	}
	if err := AddRenameRecord(RenameRecord{ContainerID: "cid", TmpName: "tmp"}); err != nil {
		t.Fatalf("AddRenameRecord after null file: %v", err)
	}
}

func TestStateFileIsAtomicValidJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKHAND_STATE_DIR", dir)
	if err := AddRenameRecord(RenameRecord{ContainerID: "cid", TmpName: "tmp"}); err != nil {
		t.Fatalf("AddRenameRecord: %v", err)
	}
	path := filepath.Join(dir, stateFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o640 {
		t.Fatalf("expected state file mode 0640, got %o", perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if !json.Valid(data) {
		t.Fatalf("state file is not valid JSON: %q", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read state dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected only the state file in dir, got %d entries (temp files leaked?)", len(entries))
	}
}
