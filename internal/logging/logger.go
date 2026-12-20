package logging

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rs/zerolog"
)

const (
	// defaultDirPerm is used for directories that must be traversable by the
	// process that writes logs. Directories require the execute bit for
	// traversal; using a named constant avoids embedding a literal in the
	// call site which helps static checks. Files are created with 0600 below.
	defaultDirPerm = 0o700
)

var (
	// mu guards Log and serializes configuration of zerolog's process-global
	// level. Get takes a read lock and returns a snapshot, so logging never
	// races with Init.
	mu sync.RWMutex
	// Log is the package-global logger configured by Init.
	Log zerolog.Logger
)

// Init initializes the global logger. If logFilePath is non-empty, logs are
// written to both stdout and the file. level accepts "trace", "debug", "info"
// (the default), "warn"/"warning", "error", "fatal", "panic" and
// "disabled"/"off"; matching is case-insensitive. An unrecognized level falls
// back to info and logs a warning.
//
// Init must be called once at startup, before other goroutines begin logging.
// It is safe to call concurrently with Get and with other Init calls, but each
// call replaces the package-global logger and the process-global level, so the
// last call wins. Repeated calls are intended for tests and embedding, not for
// normal operation.
func Init(logFilePath, level string) (func(), error) {
	l, warning := parseLevel(level)

	var writers []io.Writer
	writers = append(writers, os.Stdout)
	var f *os.File
	if logFilePath != "" {
		// Ensure the directory exists before attempting to open the file
		if err := os.MkdirAll(filepath.Dir(logFilePath), defaultDirPerm); err != nil {
			return nil, fmt.Errorf("failed to create log directory: %w", err)
		}
		var err error
		// Use 0600 for log file to avoid world/group-readable logs. Access is
		// scoped to the configured directory via os.Root.
		root, rootErr := os.OpenRoot(filepath.Dir(logFilePath))
		if rootErr != nil {
			return nil, fmt.Errorf("failed to open log directory: %w", rootErr)
		}
		f, err = root.OpenFile(filepath.Base(logFilePath), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		writers = append(writers, f)
	}

	logger := zerolog.New(teeWriter{writers: writers}).With().Timestamp().Logger()

	mu.Lock()
	Log = logger
	zerolog.SetGlobalLevel(l)
	mu.Unlock()

	if warning != "" {
		// Report the bad configuration through the newly configured logger
		// rather than silently downgrading it.
		logger.Warn().Str("value", level).Msg(warning)
	}

	var closeOnce sync.Once
	// Return cleanup func. It is idempotent: closing the same file twice would
	// otherwise return an error (and is a bug in any caller that double-calls).
	return func() {
		closeOnce.Do(func() {
			if f != nil {
				_ = f.Close()
			}
		})
	}, nil
}

// Get returns a pointer to the current package-global logger.
//
// The logger is snapshotted under the package lock, so the returned value stays
// safe to use even if Init is called again concurrently.
func Get() *zerolog.Logger {
	mu.RLock()
	l := Log
	mu.RUnlock()
	return &l
}

// parseLevel maps a configured level string to a zerolog level. It returns a
// non-empty warning when value is not recognized; in that case the level falls
// back to info.
func parseLevel(value string) (zerolog.Level, string) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "info":
		return zerolog.InfoLevel, ""
	case "trace":
		return zerolog.TraceLevel, ""
	case "debug":
		return zerolog.DebugLevel, ""
	case "warn", "warning":
		return zerolog.WarnLevel, ""
	case "error":
		return zerolog.ErrorLevel, ""
	case "fatal":
		return zerolog.FatalLevel, ""
	case "panic":
		return zerolog.PanicLevel, ""
	case "disabled", "disable", "off", "none":
		return zerolog.Disabled, ""
	default:
		return zerolog.InfoLevel, fmt.Sprintf("unknown log level %q; falling back to %q", value, "info")
	}
}

// teeWriter fans a write out to every sink. Unlike io.MultiWriter it keeps
// going after a sink fails, so a broken stdout pipe cannot stop the log file
// (or any later sink) from receiving the entry. It reports the first sink error
// after every sink has been attempted.
type teeWriter struct {
	writers []io.Writer
}

func (t teeWriter) Write(p []byte) (int, error) {
	var (
		written  int
		firstErr error
	)
	for _, w := range t.writers {
		n, err := w.Write(p)
		if n > written {
			written = n
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil && written < len(p) {
		firstErr = io.ErrShortWrite
	}
	return written, firstErr
}
