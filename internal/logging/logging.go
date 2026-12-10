// Package logging builds the process logger: structured JSON to stderr,
// optionally mirrored to a size-rotated file.
package logging

import (
	"io"
	"log/slog"
	"os"

	"gopkg.in/natefinch/lumberjack.v2"
)

// New returns a slog.Logger at the given level ("debug|info|warn|error";
// unknown levels fall back to info). When file is non-empty, records are also
// written there with 20 MiB rotation, 7 backups, 28 days retention.
func New(level, file string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}

	var w io.Writer = os.Stderr
	if file != "" {
		// A dead sink must not starve the live ones: as a Windows
		// service, stderr has no valid handle and io.MultiWriter would
		// abort on it before reaching the file (observed: a zero-byte
		// log and no records). failoverWriter writes to every target
		// and ignores individual errors.
		w = failoverWriter{os.Stderr, &lumberjack.Logger{
			Filename:   file,
			MaxSize:    20, // MiB
			MaxBackups: 7,
			MaxAge:     28, // days
			LocalTime:  true,
		}}
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv}))
}

// failoverWriter writes p to every target, ignoring per-target errors.
type failoverWriter []io.Writer

func (t failoverWriter) Write(p []byte) (int, error) {
	for _, w := range t {
		_, _ = w.Write(p)
	}
	return len(p), nil
}
