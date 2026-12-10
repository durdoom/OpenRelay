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

	writers := []io.Writer{os.Stderr}
	if file != "" {
		writers = append(writers, &lumberjack.Logger{
			Filename:   file,
			MaxSize:    20, // MiB
			MaxBackups: 7,
			MaxAge:     28, // days
			LocalTime:  true,
		})
	}
	return slog.New(slog.NewJSONHandler(io.MultiWriter(writers...), &slog.HandlerOptions{Level: lv}))
}
