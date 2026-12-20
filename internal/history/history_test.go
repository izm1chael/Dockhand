package history

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// useTempStateDir points the history package at a fresh state directory.
func useTempStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DOCKHAND_STATE_DIR", dir)
	return dir
}

func TestAppendWritesJSONLRecord(t *testing.T) {
	dir := useTempStateDir(t)
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rec := Record{
		Timestamp:     start,
		ContainerID:   "abc123",
		ContainerName: "web",
		OldImage:      "sha256:old",
		NewImage:      "nginx:latest",
		Result:        Success,
		DurationMS:    42,
	}
	if err := Append(rec); err != nil {
		t.Fatalf("Append: %v", err)
	}

	path := filepath.Join(dir, FileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read history file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d: %q", len(lines), data)
	}
	var got Record
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("record is not valid JSON: %v", err)
	}
	if got.ContainerID != rec.ContainerID || got.ContainerName != rec.ContainerName ||
		got.OldImage != rec.OldImage || got.NewImage != rec.NewImage ||
		got.Result != rec.Result || got.DurationMS != rec.DurationMS {
		t.Fatalf("record round-trip mismatch: got %+v want %+v", got, rec)
	}
	if !got.Timestamp.Equal(start) {
		t.Fatalf("timestamp mismatch: got %v want %v", got.Timestamp, start)
	}
}

func TestAppendFillsZeroTimestamp(t *testing.T) {
	useTempStateDir(t)
	before := time.Now().Add(-time.Second)
	if err := Append(Record{ContainerID: "c", Result: Success}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	records, err := ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("expected 1 record, got %d", len(records))
	}
	if records[0].Timestamp.Before(before) {
		t.Fatalf("expected timestamp to be filled in, got %v", records[0].Timestamp)
	}
}

func TestConcurrentAppends(t *testing.T) {
	useTempStateDir(t)
	const goroutines = 20
	const perGoroutine = 10
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if err := Append(Record{ContainerID: "c", Result: Success}); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Append: %v", err)
	}
	records, err := ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(records) != goroutines*perGoroutine {
		t.Fatalf("expected %d records, got %d", goroutines*perGoroutine, len(records))
	}
}

func TestMalformedExistingFileTolerated(t *testing.T) {
	dir := useTempStateDir(t)
	path := filepath.Join(dir, FileName)
	valid := func(id string) string {
		b, _ := json.Marshal(Record{Timestamp: time.Now().UTC(), ContainerID: id, Result: Success})
		return string(b)
	}
	content := strings.Join([]string{
		valid("one"),
		"this is not json",
		`{"container_id": "truncated"`, // partial write
		"",
		`{"container_id": "wrong-type", "duration_ms": "not-a-number"}`,
		valid("two"),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	records, err := ReadAll()
	if err != nil {
		t.Fatalf("ReadAll on malformed file: %v", err)
	}
	if len(records) != 2 || records[0].ContainerID != "one" || records[1].ContainerID != "two" {
		t.Fatalf("expected the two valid records, got %+v", records)
	}

	// Appending must not rewrite or reject the existing content.
	if err := Append(Record{ContainerID: "three", Result: Failure}); err != nil {
		t.Fatalf("Append over malformed file: %v", err)
	}
	records, err = ReadAll()
	if err != nil {
		t.Fatalf("ReadAll after append: %v", err)
	}
	if len(records) != 3 || records[2].ContainerID != "three" {
		t.Fatalf("expected appended record after malformed lines, got %+v", records)
	}
}

func TestRotationKeepsFileBounded(t *testing.T) {
	dir := useTempStateDir(t)
	oldMax := maxSize
	maxSize = 200
	defer func() { maxSize = oldMax }()

	for i := 0; i < 20; i++ {
		if err := Append(Record{ContainerID: strings.Repeat("x", 40), Result: Success}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	path := filepath.Join(dir, FileName)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat history: %v", err)
	}
	if fi.Size() > maxSize+300 { // one record may cross the cap before rotating
		t.Fatalf("history file not bounded: %d bytes", fi.Size())
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("expected rotated backup: %v", err)
	}
	records, err := ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(records) == 0 || len(records) >= 20 {
		t.Fatalf("expected a bounded number of records after rotation, got %d", len(records))
	}
}

func TestReadAllMissingFile(t *testing.T) {
	useTempStateDir(t)
	records, err := ReadAll()
	if err != nil {
		t.Fatalf("ReadAll missing: %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("expected no records, got %+v", records)
	}
}

func TestVerifiedFieldJSONCompatibility(t *testing.T) {
	// Records written before the field existed must keep decoding.
	var old Record
	if err := json.Unmarshal([]byte(`{"container_id":"c","result":"success","duration_ms":1}`), &old); err != nil {
		t.Fatalf("decode old record: %v", err)
	}
	if old.Verified != nil {
		t.Fatalf("expected no verified value for an old record, got %v", *old.Verified)
	}

	yes, no := true, false
	cases := []struct {
		name     string
		verified *bool
		want     bool
	}{
		{"unset is omitted", nil, false},
		{"true is written", &yes, true},
		{"false is written", &no, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(Record{ContainerID: "c", Result: Success, Verified: tc.verified})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(b, &raw); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if _, present := raw["verified"]; present != tc.want {
				t.Fatalf("verified field present = %v, want %v (%s)", present, tc.want, b)
			}
		})
	}
}

func TestStateDirHonorsEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKHAND_STATE_DIR", dir)
	if got := StateDir(); got != dir {
		t.Fatalf("StateDir() = %q, want %q", got, dir)
	}
	if got := FilePath(); got != filepath.Join(dir, FileName) {
		t.Fatalf("FilePath() = %q", got)
	}
}
