package journal

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// SlogSink writes events as structured log records at Info level, or Warn
// for events that mean a write was refused or the gateway failed closed.
type SlogSink struct {
	logger *slog.Logger
}

// NewSlogSink returns a sink that logs to logger.
func NewSlogSink(logger *slog.Logger) *SlogSink {
	return &SlogSink{logger: logger}
}

// Emit implements Sink.
func (s *SlogSink) Emit(ctx context.Context, ev contracts.Event) error {
	if !ev.Type.Valid() {
		return fmt.Errorf("journal: unknown event type %q", ev.Type)
	}
	attrs := []slog.Attr{
		slog.String("event_id", ev.ID),
		slog.String("event_type", string(ev.Type)),
		slog.String("gateway_id", ev.GatewayID),
	}
	if !ev.TS.IsZero() {
		attrs = append(attrs, slog.Time("event_ts", ev.TS))
	}
	if ev.ClientID != "" {
		attrs = append(attrs, slog.String("client_id", string(ev.ClientID)))
	}
	if ev.LockKey != "" {
		attrs = append(attrs, slog.String("lock_key", string(ev.LockKey)))
	}
	if !ev.Epoch.IsZero() {
		attrs = append(attrs, slog.String("epoch", ev.Epoch.String()))
	}
	if ev.Table != "" {
		attrs = append(attrs, slog.String("table", ev.Table))
	}
	if ev.Mode != "" {
		attrs = append(attrs, slog.String("mode", string(ev.Mode)))
	}
	if ev.TraceID != "" {
		attrs = append(attrs, slog.String("trace_id", ev.TraceID))
	}
	if len(ev.Details) > 0 {
		attrs = append(attrs, slog.Any("details", ev.Details))
	}
	s.logger.LogAttrs(ctx, level(ev.Type), "journal event", attrs...)
	return nil
}

func level(t contracts.EventType) slog.Level {
	switch t {
	case contracts.EventWriteRejected, contracts.EventPrecommitRollback, contracts.EventFailClosed:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}
