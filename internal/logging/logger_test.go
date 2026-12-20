package logging

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
)

// preserveGlobals snapshots the package-global logger and zerolog's process
// global level and restores them when the test finishes. Without this, one
// test's Init leaks into the next test (and into other packages' tests).
func preserveGlobals(t *testing.T) {
	t.Helper()

	mu.RLock()
	prevLog := Log
	mu.RUnlock()
	prevLevel := zerolog.GlobalLevel()

	t.Cleanup(func() {
		mu.Lock()
		Log = prevLog
		zerolog.SetGlobalLevel(prevLevel)
		mu.Unlock()
	})
}

func TestInit(t *testing.T) {
	tests := []struct {
		name      string
		level     string
		wantLevel zerolog.Level
	}{
		{"default level", "", zerolog.InfoLevel},
		{"debug level", "debug", zerolog.DebugLevel},
		{"info level", "info", zerolog.InfoLevel},
		{"warn level", "warn", zerolog.WarnLevel},
		{"warning alias", "warning", zerolog.WarnLevel},
		{"error level", "error", zerolog.ErrorLevel},
		{"trace level", "trace", zerolog.TraceLevel},
		{"fatal level", "fatal", zerolog.FatalLevel},
		{"panic level", "panic", zerolog.PanicLevel},
		{"disabled level", "disabled", zerolog.Disabled},
		{"off alias", "off", zerolog.Disabled},
		{"case insensitive", "DEBUG", zerolog.DebugLevel},
		{"surrounding whitespace", "  warn  ", zerolog.WarnLevel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			preserveGlobals(t)

			cleanup, err := Init("", tt.level)
			if err != nil {
				t.Fatalf("Init() failed: %v", err)
			}
			defer cleanup()

			if got := zerolog.GlobalLevel(); got != tt.wantLevel {
				t.Errorf("expected level %v, got %v", tt.wantLevel, got)
			}
		})
	}
}

func TestInitUnknownLevelWarns(t *testing.T) {
	preserveGlobals(t)
	logPath := filepath.Join(t.TempDir(), "test.log")

	cleanup, err := Init(logPath, "verbose")
	if err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	defer cleanup()

	if got := zerolog.GlobalLevel(); got != zerolog.InfoLevel {
		t.Errorf("unknown level should fall back to info, got %v", got)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	contents := string(data)
	if !strings.Contains(contents, "unknown log level") {
		t.Errorf("expected a warning about the unknown level, got %q", contents)
	}
	if !strings.Contains(contents, `"value":"verbose"`) {
		t.Errorf("expected the offending value in the warning, got %q", contents)
	}
}

func TestParseLevel(t *testing.T) {
	tests := []struct {
		value       string
		wantLevel   zerolog.Level
		wantWarning bool
	}{
		{"", zerolog.InfoLevel, false},
		{"info", zerolog.InfoLevel, false},
		{"DEBUG", zerolog.DebugLevel, false},
		{"warning", zerolog.WarnLevel, false},
		{"trace", zerolog.TraceLevel, false},
		{"error", zerolog.ErrorLevel, false},
		{"fatal", zerolog.FatalLevel, false},
		{"panic", zerolog.PanicLevel, false},
		{"disabled", zerolog.Disabled, false},
		{"off", zerolog.Disabled, false},
		{"verbose", zerolog.InfoLevel, true},
		{"bogus", zerolog.InfoLevel, true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			level, warning := parseLevel(tt.value)
			if level != tt.wantLevel {
				t.Errorf("parseLevel(%q) level = %v, want %v", tt.value, level, tt.wantLevel)
			}
			if got := warning != ""; got != tt.wantWarning {
				t.Errorf("parseLevel(%q) warning = %q, want warning: %v", tt.value, warning, tt.wantWarning)
			}
		})
	}
}

func TestInitWithFile(t *testing.T) {
	preserveGlobals(t)
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "test.log")

	cleanup, err := Init(logPath, "info")
	if err != nil {
		t.Fatalf("Init() with file failed: %v", err)
	}
	defer cleanup()

	// Write a test log entry
	Get().Info().Msg("test message")

	// Verify file was created
	if _, err := os.Stat(logPath); os.IsNotExist(err) {
		t.Errorf("log file was not created at %s", logPath)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	if !strings.Contains(string(data), "test message") {
		t.Errorf("expected log entry in file, got %q", string(data))
	}
}

func TestInitWithInvalidFile(t *testing.T) {
	preserveGlobals(t)
	// Ensure Init will create missing directories when given a nested path under a writable temp dir
	tmpDir := t.TempDir()
	nested := filepath.Join(tmpDir, "nonexistent", "logs")
	logPath := filepath.Join(nested, "test.log")

	cleanup, err := Init(logPath, "info")
	if err != nil {
		t.Fatalf("Init() failed to create nested log dir: %v", err)
	}
	defer cleanup()

	// Verify file was created
	if _, err := os.Stat(logPath); os.IsNotExist(err) {
		t.Errorf("log file was not created at %s", logPath)
	}
}

func TestInitMkdirError(t *testing.T) {
	preserveGlobals(t)
	tmpDir := t.TempDir()
	blocker := filepath.Join(tmpDir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("creating blocker file: %v", err)
	}

	cleanup, err := Init(filepath.Join(blocker, "logs", "test.log"), "info")
	if err == nil {
		cleanup()
		t.Fatal("expected Init() to fail when the log directory cannot be created")
	}
	if cleanup != nil {
		t.Error("expected nil cleanup when Init() fails")
	}
}

func TestInitErrorLeavesGlobalsUnchanged(t *testing.T) {
	preserveGlobals(t)
	logPath := filepath.Join(t.TempDir(), "ok.log")

	cleanup, err := Init(logPath, "warn")
	if err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	defer cleanup()

	tmpDir := t.TempDir()
	blocker := filepath.Join(tmpDir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("creating blocker file: %v", err)
	}

	if _, err := Init(filepath.Join(blocker, "logs", "test.log"), "debug"); err == nil {
		t.Fatal("expected Init() to fail")
	}

	if got := zerolog.GlobalLevel(); got != zerolog.WarnLevel {
		t.Errorf("failed Init changed the global level: got %v, want %v", got, zerolog.WarnLevel)
	}

	// The global logger must still be the one from the successful Init.
	Get().Warn().Msg("after failed init")
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	if !strings.Contains(string(data), "after failed init") {
		t.Errorf("failed Init replaced the global logger; %q missing from %q", "after failed init", string(data))
	}
}

func TestCleanupIdempotent(t *testing.T) {
	preserveGlobals(t)
	logPath := filepath.Join(t.TempDir(), "test.log")

	cleanup, err := Init(logPath, "info")
	if err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	// Calling cleanup twice (or concurrently) must be safe: the underlying
	// file may only be closed once.
	cleanup()
	cleanup()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cleanup()
		}()
	}
	wg.Wait()
}

func TestGet(t *testing.T) {
	preserveGlobals(t)

	cleanup, err := Init("", "info")
	if err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	defer cleanup()

	logger := Get()
	if logger == nil {
		t.Fatal("Get() returned nil logger")
	}

	// Verify we can use the logger
	logger.Info().Msg("test")
}

func TestGetSnapshotSurvivesReinit(t *testing.T) {
	preserveGlobals(t)
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first.log")
	secondPath := filepath.Join(dir, "second.log")

	cleanup1, err := Init(firstPath, "debug")
	if err != nil {
		t.Fatalf("first Init() failed: %v", err)
	}
	defer cleanup1()
	first := Get()

	cleanup2, err := Init(secondPath, "debug")
	if err != nil {
		t.Fatalf("second Init() failed: %v", err)
	}
	defer cleanup2()

	// The snapshot taken before the second Init must keep writing to the
	// first Init's sinks, while Get() now returns the new logger.
	first.Info().Msg("from snapshot")
	Get().Info().Msg("from global")

	firstData, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("reading first log file: %v", err)
	}
	if !strings.Contains(string(firstData), "from snapshot") {
		t.Errorf("snapshot logger lost its sink; got %q", string(firstData))
	}
	if strings.Contains(string(firstData), "from global") {
		t.Errorf("snapshot logger was replaced by the second Init; got %q", string(firstData))
	}

	secondData, err := os.ReadFile(secondPath)
	if err != nil {
		t.Fatalf("reading second log file: %v", err)
	}
	if !strings.Contains(string(secondData), "from global") {
		t.Errorf("global logger did not switch to the second sink; got %q", string(secondData))
	}
}

func TestInitConcurrent(t *testing.T) {
	preserveGlobals(t)

	levels := []string{"debug", "info", "warn", "error", "verbose"}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cleanup, err := Init("", levels[i%len(levels)])
			if err != nil {
				t.Errorf("Init() failed: %v", err)
				return
			}
			defer cleanup()
			Get().Info().Msg("concurrent log")
		}(i)
	}
	wg.Wait()
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write([]byte) (int, error) {
	return 0, f.err
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	return len(p) / 2, nil
}

func TestTeeWriter(t *testing.T) {
	t.Run("writes to every sink", func(t *testing.T) {
		var a, b bytes.Buffer
		w := teeWriter{writers: []io.Writer{&a, &b}}

		n, err := w.Write([]byte("hello"))
		if err != nil {
			t.Fatalf("Write() error = %v", err)
		}
		if n != len("hello") {
			t.Errorf("Write() = %d, want %d", n, len("hello"))
		}
		if a.String() != "hello" || b.String() != "hello" {
			t.Errorf("sinks got %q and %q, want both %q", a.String(), b.String(), "hello")
		}
	})

	t.Run("failing sink does not block later sinks", func(t *testing.T) {
		sentinel := errors.New("stdout closed")
		var buf bytes.Buffer
		w := teeWriter{writers: []io.Writer{failingWriter{err: sentinel}, &buf}}

		n, err := w.Write([]byte("hello"))
		if buf.String() != "hello" {
			t.Fatalf("second sink got %q, want %q", buf.String(), "hello")
		}
		if n != len("hello") {
			t.Errorf("Write() = %d, want %d", n, len("hello"))
		}
		if !errors.Is(err, sentinel) {
			t.Errorf("Write() error = %v, want %v", err, sentinel)
		}
	})

	t.Run("all sinks failing reports first error", func(t *testing.T) {
		first := errors.New("first")
		second := errors.New("second")
		w := teeWriter{writers: []io.Writer{failingWriter{err: first}, failingWriter{err: second}}}

		n, err := w.Write([]byte("hello"))
		if n != 0 {
			t.Errorf("Write() = %d, want 0", n)
		}
		if !errors.Is(err, first) {
			t.Errorf("Write() error = %v, want %v", err, first)
		}
	})

	t.Run("short write reports ErrShortWrite", func(t *testing.T) {
		w := teeWriter{writers: []io.Writer{shortWriter{}}}

		_, err := w.Write([]byte("hello"))
		if !errors.Is(err, io.ErrShortWrite) {
			t.Errorf("Write() error = %v, want %v", err, io.ErrShortWrite)
		}
	})
}
