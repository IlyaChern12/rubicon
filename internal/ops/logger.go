package ops

import (
	"io"
	"log/slog"
)

// NewLogger returns a logger writing to w. JSON is the default because the
// logs are collected by the observability stack; text is for local runs.
func NewLogger(w io.Writer, level slog.Leveler, text bool) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if text {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}
