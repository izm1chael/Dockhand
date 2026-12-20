package retention

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// testNow is the fixed reference time for every test.
var testNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// ids returns the ContainerIDs of records, preserving order.
func ids(records []Record) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.ContainerID
	}
	return out
}

// recordsEqual compares records structurally, using time.Time.Equal for
// timestamps so a JSON round trip cannot fail on location representation.
func recordsEqual(a, b []Record) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ContainerID != y.ContainerID || x.ContainerName != y.ContainerName ||
			x.OldImageID != y.OldImageID || x.NewImageID != y.NewImageID ||
			x.Generation != y.Generation || !x.Timestamp.Equal(y.Timestamp) {
			return false
		}
	}
	return true
}

func TestPolicyKeep(t *testing.T) {
	records := []Record{
		{ContainerID: "oldest", Timestamp: testNow.Add(-30 * 24 * time.Hour), Generation: 1},
		{ContainerID: "middle", Timestamp: testNow.Add(-10 * 24 * time.Hour), Generation: 2},
		{ContainerID: "recent", Timestamp: testNow.Add(-2 * time.Hour), Generation: 3},
		{ContainerID: "newest", Timestamp: testNow.Add(-1 * time.Hour), Generation: 4},
	}
	allNewestFirst := []string{"newest", "recent", "middle", "oldest"}

	tests := []struct {
		name      string
		policy    Policy
		wantKeep  []string
		wantPrune []string
	}{
		{
			name:     "zero policy keeps everything",
			policy:   Policy{},
			wantKeep: allNewestFirst,
		},
		{
			name:      "count limit",
			policy:    Policy{KeepLastN: 2},
			wantKeep:  []string{"newest", "recent"},
			wantPrune: []string{"middle", "oldest"},
		},
		{
			name:     "count limit larger than records",
			policy:   Policy{KeepLastN: 10},
			wantKeep: allNewestFirst,
		},
		{
			name:      "age limit",
			policy:    Policy{KeepFor: 72 * time.Hour},
			wantKeep:  []string{"newest", "recent"},
			wantPrune: []string{"middle", "oldest"},
		},
		{
			name:     "age limit keeps boundary",
			policy:   Policy{KeepFor: 10 * 24 * time.Hour},
			wantKeep: []string{"newest", "recent", "middle"},
			wantPrune: []string{
				"oldest",
			},
		},
		{
			name:      "count and age both apply",
			policy:    Policy{KeepLastN: 3, KeepFor: 72 * time.Hour},
			wantKeep:  []string{"newest", "recent"},
			wantPrune: []string{"middle", "oldest"},
		},
		{
			name:      "count wins when both allow",
			policy:    Policy{KeepLastN: 1, KeepFor: 72 * time.Hour},
			wantKeep:  []string{"newest"},
			wantPrune: []string{"recent", "middle", "oldest"},
		},
		{
			name:     "max age does not affect records",
			policy:   Policy{MaxAge: time.Minute},
			wantKeep: allNewestFirst,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := slices.Clone(records)
			keep, prune := tt.policy.Keep(records, testNow)
			if got := ids(keep); !slices.Equal(got, tt.wantKeep) {
				t.Errorf("keep = %v, want %v", got, tt.wantKeep)
			}
			if got := ids(prune); !slices.Equal(got, tt.wantPrune) {
				t.Errorf("prune = %v, want %v", got, tt.wantPrune)
			}
			if !slices.Equal(records, before) {
				t.Errorf("Keep modified its input: got %+v, want %+v", records, before)
			}
		})
	}
}

func TestPolicyKeepEmpty(t *testing.T) {
	keep, prune := Policy{KeepLastN: 3}.Keep(nil, testNow)
	if len(keep) != 0 || len(prune) != 0 {
		t.Fatalf("expected no records, got keep=%v prune=%v", keep, prune)
	}
}

func TestPolicyKeepTieBreakers(t *testing.T) {
	ts := testNow
	records := []Record{
		{ContainerID: "b", Timestamp: ts, Generation: 2},
		{ContainerID: "a", Timestamp: ts, Generation: 2},
		{ContainerID: "c", Timestamp: ts, Generation: 3},
		{ContainerID: "d", Timestamp: ts.Add(time.Minute), Generation: 1},
	}
	want := []string{"d", "c", "a", "b"}

	keep, _ := Policy{}.Keep(records, ts.Add(time.Hour))
	if got := ids(keep); !slices.Equal(got, want) {
		t.Fatalf("keep = %v, want %v", got, want)
	}

	// The result must not depend on input order.
	slices.Reverse(records)
	keep, _ = Policy{}.Keep(records, ts.Add(time.Hour))
	if got := ids(keep); !slices.Equal(got, want) {
		t.Fatalf("keep after reversal = %v, want %v", got, want)
	}
}

func TestPolicyKeepUsesClock(t *testing.T) {
	clockNow := testNow
	p := Policy{
		KeepFor: 2 * time.Hour,
		Clock:   func() time.Time { return clockNow },
	}
	records := []Record{
		{ContainerID: "old", Timestamp: clockNow.Add(-3 * time.Hour)},
		{ContainerID: "new", Timestamp: clockNow.Add(-time.Hour)},
	}

	keep, prune := p.Keep(records, time.Time{})
	if got := ids(keep); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("keep = %v, want [new]", got)
	}
	if got := ids(prune); !slices.Equal(got, []string{"old"}) {
		t.Fatalf("prune = %v, want [old]", got)
	}

	if got := p.Now(); !got.Equal(clockNow) {
		t.Fatalf("Now() = %v, want %v", got, clockNow)
	}

	// Without a clock, Now falls back to the wall clock.
	before := time.Now()
	got := Policy{}.Now()
	after := time.Now()
	if got.Before(before) || got.After(after) {
		t.Fatalf("Now() = %v, want between %v and %v", got, before, after)
	}
}

func TestPolicyValidate(t *testing.T) {
	tests := []struct {
		name    string
		policy  Policy
		wantErr string
	}{
		{name: "zero value", policy: Policy{}},
		{name: "positive values", policy: Policy{KeepLastN: 3, KeepFor: time.Hour, MaxAge: 2 * time.Hour}},
		{name: "negative count", policy: Policy{KeepLastN: -1}, wantErr: "must not be negative"},
		{name: "negative keep duration", policy: Policy{KeepFor: -time.Second}, wantErr: "must not be negative"},
		{name: "negative max age", policy: Policy{MaxAge: -time.Second}, wantErr: "must not be negative"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.policy.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseImagePolicy(t *testing.T) {
	tests := []struct {
		spec    string
		want    ImagePolicy
		wantErr string
	}{
		{spec: "none", want: ImagePolicy{Mode: ImageModeNone}},
		{spec: " old ", want: ImagePolicy{Mode: ImageModeOld}},
		{spec: "keep-last:3", want: ImagePolicy{Mode: ImageModeKeepLast, KeepLast: 3}},
		{spec: "keep-last:0", want: ImagePolicy{Mode: ImageModeKeepLast}},
		{spec: "age:720h", want: ImagePolicy{Mode: ImageModeAge, MaxAge: 720 * time.Hour}},
		{spec: "age:1h30m", want: ImagePolicy{Mode: ImageModeAge, MaxAge: 90 * time.Minute}},
		{spec: "", wantErr: "empty"},
		{spec: "bogus", wantErr: "unknown image cleanup mode"},
		{spec: "keep-last", wantErr: "requires a count"},
		{spec: "keep-last:", wantErr: "requires a count"},
		{spec: "keep-last:x", wantErr: "invalid image count"},
		{spec: "keep-last:-1", wantErr: "must not be negative"},
		{spec: "age", wantErr: "requires a duration"},
		{spec: "age:soon", wantErr: "invalid image max age"},
		{spec: "age:-1h", wantErr: "must not be negative"},
		{spec: "none:1", wantErr: "takes no parameter"},
		{spec: "old:1", wantErr: "takes no parameter"},
	}
	for _, tt := range tests {
		t.Run(tt.spec, func(t *testing.T) {
			got, err := ParseImagePolicy(tt.spec)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseImagePolicy(%q) = %+v, %v; want error containing %q", tt.spec, got, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseImagePolicy(%q): %v", tt.spec, err)
			}
			if got != tt.want {
				t.Fatalf("ParseImagePolicy(%q) = %+v, want %+v", tt.spec, got, tt.want)
			}
		})
	}
}

func TestImagePolicyValidate(t *testing.T) {
	tests := []struct {
		name    string
		policy  ImagePolicy
		wantErr string
	}{
		{name: "none", policy: ImagePolicy{Mode: ImageModeNone}},
		{name: "old", policy: ImagePolicy{Mode: ImageModeOld}},
		{name: "keep last", policy: ImagePolicy{Mode: ImageModeKeepLast, KeepLast: 2}},
		{name: "age", policy: ImagePolicy{Mode: ImageModeAge, MaxAge: time.Hour}},
		{name: "empty mode", policy: ImagePolicy{}, wantErr: "unknown image cleanup mode"},
		{name: "unknown mode", policy: ImagePolicy{Mode: "prune"}, wantErr: "unknown image cleanup mode"},
		{name: "negative keep last", policy: ImagePolicy{Mode: ImageModeKeepLast, KeepLast: -1}, wantErr: "must not be negative"},
		{name: "negative max age", policy: ImagePolicy{Mode: ImageModeAge, MaxAge: -time.Hour}, wantErr: "must not be negative"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.policy.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestImagesToRemove(t *testing.T) {
	candidates := []ImageCandidate{
		{ID: "img-current", CreatedAt: testNow.Add(-time.Hour), InUse: true},
		{ID: "img-recent", CreatedAt: testNow.Add(-2 * time.Hour)},
		{ID: "img-middle", CreatedAt: testNow.Add(-10 * 24 * time.Hour)},
		{ID: "img-ancient", CreatedAt: testNow.Add(-200 * 24 * time.Hour)},
	}
	allUnused := []string{"img-ancient", "img-middle", "img-recent"}

	tests := []struct {
		name   string
		policy ImagePolicy
		want   []string
	}{
		{name: "none removes nothing", policy: ImagePolicy{Mode: ImageModeNone}},
		{name: "invalid policy removes nothing", policy: ImagePolicy{Mode: "bogus"}},
		{name: "old removes every unused image", policy: ImagePolicy{Mode: ImageModeOld}, want: allUnused},
		{
			name:   "keep last one keeps newest even though it is in use",
			policy: ImagePolicy{Mode: ImageModeKeepLast, KeepLast: 1},
			want:   allUnused,
		},
		{
			name:   "keep last two",
			policy: ImagePolicy{Mode: ImageModeKeepLast, KeepLast: 2},
			want:   []string{"img-ancient", "img-middle"},
		},
		{name: "keep last zero means no limit", policy: ImagePolicy{Mode: ImageModeKeepLast}},
		{name: "keep last larger than candidates", policy: ImagePolicy{Mode: ImageModeKeepLast, KeepLast: 10}},
		{
			name:   "age keeps young images",
			policy: ImagePolicy{Mode: ImageModeAge, MaxAge: 30 * 24 * time.Hour},
			want:   []string{"img-ancient"},
		},
		{
			name:   "age one hour",
			policy: ImagePolicy{Mode: ImageModeAge, MaxAge: time.Hour},
			want:   allUnused,
		},
		{name: "age zero means no limit", policy: ImagePolicy{Mode: ImageModeAge}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ImagesToRemove(tt.policy, candidates, testNow)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("ImagesToRemove(%+v) = %v, want %v", tt.policy, got, tt.want)
			}
		})
	}
}

func TestImagesToRemoveNeverRemovesInUse(t *testing.T) {
	candidates := []ImageCandidate{
		{ID: "img-a", CreatedAt: testNow.Add(-100 * time.Hour), InUse: true},
		{ID: "img-b", CreatedAt: testNow.Add(-200 * time.Hour), InUse: true},
	}
	got := ImagesToRemove(ImagePolicy{Mode: ImageModeOld}, candidates, testNow)
	if len(got) != 0 {
		t.Fatalf("removed in-use images: %v", got)
	}
}

func TestImagesToRemoveSharedIDs(t *testing.T) {
	// The same ID appears twice; one instance is in use. The ID must survive.
	sharedInUse := []ImageCandidate{
		{ID: "sha256:shared", CreatedAt: testNow.Add(-100 * time.Hour)},
		{ID: "sha256:shared", CreatedAt: testNow.Add(-time.Hour), InUse: true},
	}
	if got := ImagesToRemove(ImagePolicy{Mode: ImageModeOld}, sharedInUse, testNow); len(got) != 0 {
		t.Fatalf("removed shared in-use ID: %v", got)
	}

	// The same ID appears twice; the newest instance is kept by keep-last, so
	// the older instance must not cause the ID to be removed either.
	sharedKept := []ImageCandidate{
		{ID: "sha256:dup", CreatedAt: testNow.Add(-100 * time.Hour)},
		{ID: "sha256:dup", CreatedAt: testNow.Add(-time.Hour)},
	}
	if got := ImagesToRemove(ImagePolicy{Mode: ImageModeKeepLast, KeepLast: 1}, sharedKept, testNow); len(got) != 0 {
		t.Fatalf("removed shared kept ID: %v", got)
	}

	// Both instances are old and unused: the ID is removed exactly once.
	got := ImagesToRemove(ImagePolicy{Mode: ImageModeOld}, sharedKept, testNow)
	if !slices.Equal(got, []string{"sha256:dup"}) {
		t.Fatalf("ImagesToRemove() = %v, want [sha256:dup]", got)
	}
}

func TestImagesToRemoveEmptyID(t *testing.T) {
	candidates := []ImageCandidate{{ID: "", CreatedAt: testNow.Add(-100 * time.Hour)}}
	if got := ImagesToRemove(ImagePolicy{Mode: ImageModeOld}, candidates, testNow); len(got) != 0 {
		t.Fatalf("removed candidate with empty ID: %v", got)
	}
}

func TestImagesToRemoveDeterministic(t *testing.T) {
	candidates := []ImageCandidate{
		{ID: "img-z", CreatedAt: testNow.Add(-time.Hour)},
		{ID: "img-a", CreatedAt: testNow.Add(-time.Hour)},
		{ID: "img-m", CreatedAt: testNow.Add(-2 * time.Hour)},
	}
	want := []string{"img-a", "img-m", "img-z"}
	for _, order := range [][]ImageCandidate{
		candidates,
		{candidates[2], candidates[1], candidates[0]},
		{candidates[1], candidates[2], candidates[0]},
	} {
		if got := ImagesToRemove(ImagePolicy{Mode: ImageModeOld}, order, testNow); !slices.Equal(got, want) {
			t.Fatalf("ImagesToRemove(%v) = %v, want %v", order, got, want)
		}
	}
}

// sampleRecords returns three records, oldest first.
func sampleRecords() []Record {
	return []Record{
		{
			ContainerID: "c1", ContainerName: "web",
			OldImageID: "sha256:old1", NewImageID: "sha256:new1",
			Timestamp: testNow.Add(-3 * time.Hour), Generation: 1,
		},
		{
			ContainerID: "c2", ContainerName: "db",
			OldImageID: "sha256:old2", NewImageID: "sha256:new2",
			Timestamp: testNow.Add(-2 * time.Hour), Generation: 2,
		},
		{
			ContainerID: "c3", ContainerName: "api",
			OldImageID: "sha256:old3", NewImageID: "sha256:new3",
			Timestamp: testNow.Add(-time.Hour), Generation: 3,
		},
	}
}

func TestJournalAppendAndLoad(t *testing.T) {
	var buf bytes.Buffer
	j := &Journal{}
	for _, rec := range sampleRecords() {
		if err := j.Append(&buf, rec); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if len(j.Entries) != 3 {
		t.Fatalf("journal has %d entries, want 3", len(j.Entries))
	}

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("wrote %d lines, want 3: %q", len(lines), buf.String())
	}

	loaded, err := Load(&buf)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !recordsEqual(loaded.Entries, sampleRecords()) {
		t.Fatalf("round trip mismatch: got %+v, want %+v", loaded.Entries, sampleRecords())
	}
}

func TestJournalAppendNilWriter(t *testing.T) {
	j := &Journal{}
	rec := sampleRecords()[0]
	if err := j.Append(nil, rec); err != nil {
		t.Fatalf("Append(nil): %v", err)
	}
	if len(j.Entries) != 1 || j.Entries[0].ContainerID != rec.ContainerID {
		t.Fatalf("in-memory entry missing: %+v", j.Entries)
	}
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestJournalAppendWriteError(t *testing.T) {
	j := &Journal{}
	err := j.Append(failingWriter{}, sampleRecords()[0])
	if err == nil {
		t.Fatal("Append to failing writer returned nil error")
	}
	if len(j.Entries) != 0 {
		t.Fatalf("entry added in memory despite write error: %+v", j.Entries)
	}
}

func TestJournalLoadSkipsMalformed(t *testing.T) {
	input := strings.Join([]string{
		`{"container_id":"a","timestamp":"2026-06-01T10:00:00Z"}`,
		"",
		"   ",
		"not json",
		`{"container_id":"b","timestamp":"2026-06-01T11:00:00Z"}`,
		`{"container_id":`, // torn trailing line
	}, "\n")

	j, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := ids(j.Entries); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("entries = %v, want [a b]", got)
	}
}

// errReader fails every read.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestJournalLoadReadError(t *testing.T) {
	if _, err := Load(errReader{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Load() = %v, want error containing %q", err, "boom")
	}
}

func TestJournalWriteTo(t *testing.T) {
	j := &Journal{Entries: sampleRecords()}
	var buf bytes.Buffer
	n, err := j.WriteTo(&buf)
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if n != int64(buf.Len()) {
		t.Fatalf("WriteTo wrote %d bytes, buffer has %d", n, buf.Len())
	}
	loaded, err := Load(&buf)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !recordsEqual(loaded.Entries, sampleRecords()) {
		t.Fatalf("round trip mismatch: got %+v", loaded.Entries)
	}
}

func TestJournalPrune(t *testing.T) {
	tests := []struct {
		name       string
		policy     Policy
		wantKept   []string
		wantPruned []string
	}{
		{
			name:     "zero policy keeps everything and sorts",
			policy:   Policy{},
			wantKept: []string{"c3", "c2", "c1"},
		},
		{
			name:       "count limit",
			policy:     Policy{KeepLastN: 1},
			wantKept:   []string{"c3"},
			wantPruned: []string{"c2", "c1"},
		},
		{
			name:       "age limit",
			policy:     Policy{KeepFor: 90 * time.Minute},
			wantKept:   []string{"c3"},
			wantPruned: []string{"c2", "c1"},
		},
		{
			name:       "count and age",
			policy:     Policy{KeepLastN: 2, KeepFor: 90 * time.Minute},
			wantKept:   []string{"c3"},
			wantPruned: []string{"c2", "c1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Store the records in reverse order to prove pruning is
			// deterministic regardless of journal order.
			records := sampleRecords()
			slices.Reverse(records)
			j := &Journal{Entries: records}

			pruned := j.Prune(tt.policy, testNow)
			if got := ids(j.Entries); !slices.Equal(got, tt.wantKept) {
				t.Errorf("kept = %v, want %v", got, tt.wantKept)
			}
			if got := ids(pruned); !slices.Equal(got, tt.wantPruned) {
				t.Errorf("pruned = %v, want %v", got, tt.wantPruned)
			}

			// The pruned journal must survive a JSONL round trip.
			var buf bytes.Buffer
			if _, err := j.WriteTo(&buf); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			loaded, err := Load(&buf)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := ids(loaded.Entries); !slices.Equal(got, tt.wantKept) {
				t.Errorf("after round trip = %v, want %v", got, tt.wantKept)
			}
		})
	}
}

func TestJournalPruneUsesClock(t *testing.T) {
	j := &Journal{Entries: sampleRecords()}
	p := Policy{
		KeepFor: time.Hour,
		Clock:   func() time.Time { return testNow },
	}
	pruned := j.Prune(p, time.Time{})
	if len(pruned) != 2 || len(j.Entries) != 1 {
		t.Fatalf("pruned %d, kept %d; want 2 pruned, 1 kept", len(pruned), len(j.Entries))
	}
	if j.Entries[0].ContainerID != "c3" {
		t.Fatalf("kept %q, want c3", j.Entries[0].ContainerID)
	}
}
