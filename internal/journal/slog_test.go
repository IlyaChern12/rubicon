package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func TestSlogSinkEmit(t *testing.T) {
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		ev        contracts.Event
		wantLevel string
		want      map[string]any
		absent    []string
	}{
		{
			name:      "acquired",
			ev:        contracts.Event{ID: "e1", TS: ts, Type: contracts.EventLockAcquired, GatewayID: "gw-1", ClientID: "billing-0", LockKey: "lock:account:42", Epoch: contracts.Epoch{Generation: 3, Counter: 7}},
			wantLevel: "INFO",
			want:      map[string]any{"event_type": "lock_acquired", "client_id": "billing-0", "lock_key": "lock:account:42", "epoch": "3:7"},
			absent:    []string{"table", "mode", "trace_id", "details"},
		},
		{
			name: "rejected",
			ev: contracts.Event{
				ID: "e2", Type: contracts.EventWriteRejected, GatewayID: "gw-1", Table: "public.accounts",
				Mode: contracts.ModeProtect, TraceID: "4bf92f3577b34da6a3ce929d0e0e4736",
				Details: map[string]any{"reason": contracts.ReasonStaleEpoch},
			},
			wantLevel: "WARN",
			want:      map[string]any{"event_type": "write_rejected", "table": "public.accounts", "mode": "protect", "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736"},
			absent:    []string{"epoch", "client_id", "event_ts"},
		},
		{
			name:      "fail closed",
			ev:        contracts.Event{ID: "e3", Type: contracts.EventFailClosed, GatewayID: "gw-1"},
			wantLevel: "WARN",
			want:      map[string]any{"event_type": "fail_closed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			sink := NewSlogSink(slog.New(slog.NewJSONHandler(&buf, nil)))
			if err := sink.Emit(context.Background(), tt.ev); err != nil {
				t.Fatal(err)
			}
			var rec map[string]any
			if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
				t.Fatalf("log is not JSON: %v: %s", err, buf.String())
			}
			if rec["level"] != tt.wantLevel {
				t.Errorf("level = %v, want %s", rec["level"], tt.wantLevel)
			}
			for k, v := range tt.want {
				if rec[k] != v {
					t.Errorf("%s = %v, want %v", k, rec[k], v)
				}
			}
			for _, k := range tt.absent {
				if _, ok := rec[k]; ok {
					t.Errorf("%s must be absent", k)
				}
			}
		})
	}
}

func TestSlogSinkRejectsUnknownType(t *testing.T) {
	var buf bytes.Buffer
	sink := NewSlogSink(slog.New(slog.NewJSONHandler(&buf, nil)))
	if err := sink.Emit(context.Background(), contracts.Event{Type: "lock_stolen"}); err == nil {
		t.Fatal("expected error")
	}
	if buf.Len() != 0 {
		t.Fatalf("nothing must be logged, got %s", buf.String())
	}
}

type failingSink struct{ err error }

func (f failingSink) Emit(context.Context, contracts.Event) error { return f.err }

func TestMulti(t *testing.T) {
	errA := errors.New("a")
	errB := errors.New("b")
	tests := []struct {
		name  string
		sinks Multi
		want  []error
	}{
		{"empty", Multi{}, nil},
		{"all ok", Multi{Discard{}, Discard{}}, nil},
		{"joins errors", Multi{failingSink{errA}, Discard{}, failingSink{errB}}, []error{errA, errB}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.sinks.Emit(context.Background(), contracts.Event{Type: contracts.EventTxnEntered})
			if len(tt.want) == 0 && err != nil {
				t.Fatalf("unexpected error %v", err)
			}
			for _, w := range tt.want {
				if !errors.Is(err, w) {
					t.Errorf("error %v does not wrap %v", err, w)
				}
			}
		})
	}
}
