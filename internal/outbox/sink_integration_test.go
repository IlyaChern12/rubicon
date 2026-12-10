//go:build integration

package outbox_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/outbox"
)

func TestJournalSinkToOutbox(t *testing.T) {
	e := newEnv(t)
	gw := e.db.Connect(t, contracts.RoleGateway, rolePassword)
	sink, err := outbox.NewSink(gw, outbox.SinkConfig{BatchSize: 100, FlushInterval: 20 * time.Millisecond}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sink.Run(ctx) }()

	types := []contracts.EventType{contracts.EventLockAcquired, contracts.EventLockExtended, contracts.EventLockReleased, contracts.EventTxnEntered}
	for i := range 400 {
		ev := contracts.Event{
			Type: types[i%len(types)], GatewayID: "gw-1", ClientID: "pod-a",
			LockKey: "lock:account:7", Epoch: contracts.Epoch{Generation: 3, Counter: int64(i + 1)},
			Details: map[string]any{"ttl_ms": 30000},
		}
		if err := sink.Emit(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.Emit(ctx, contracts.Event{
		Type: contracts.EventFailClosed, GatewayID: "gw-1",
		Details: map[string]any{"reason": contracts.ReasonLockServiceUnavailable},
	}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	var total, acquiredRows, entered int64
	err = e.db.Admin.QueryRow(t.Context(), `
		SELECT count(*), count(*) FILTER (WHERE type = 'lock_acquired' AND epoch = '3:1' AND client_id = 'pod-a'
		                                         AND (details->>'ttl_ms')::int = 30000),
		       count(*) FILTER (WHERE type = 'txn_entered')
		  FROM fence.outbox_event`).Scan(&total, &acquiredRows, &entered)
	if err != nil {
		t.Fatal(err)
	}
	// 300 lock events and one fail_closed; txn_entered is PostgreSQL's.
	if total != 301 || acquiredRows != 1 || entered != 0 {
		t.Fatalf("outbox: total %d, first acquire %d, txn_entered %d", total, acquiredRows, entered)
	}

	drain(t, e.newExporter(t, e.store, 1000))
	e.exportedOnce(t)
}

func TestAppendEventsGuards(t *testing.T) {
	e := newEnv(t)
	gw := e.db.Connect(t, contracts.RoleGateway, rolePassword)
	ctx := t.Context()
	tests := []struct {
		name    string
		payload string
		code    string
	}{
		{"write events are the database's", `[{"type":"write_accepted","gateway_id":"gw"}]`, "22023"},
		{"no gateway", `[{"type":"lock_acquired"}]`, "22023"},
		{"bad epoch", `[{"type":"lock_acquired","gateway_id":"gw","epoch":"x"}]`, "22023"},
		{"not an array", `{"type":"lock_acquired"}`, "22023"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := gw.Exec(ctx, outbox.AppendEventsQuery, tt.payload)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tt.code {
				t.Fatalf("err = %v, want SQLSTATE %s", err, tt.code)
			}
		})
	}

	id := "019b0a2e-5c00-7abc-8def-0123456789ab"
	payload := `[{"id":"` + id + `","type":"lock_released","gateway_id":"gw","epoch":"0:0","client_id":""}]`
	for range 2 {
		if _, err := gw.Exec(ctx, outbox.AppendEventsQuery, payload); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	var epoch, client *string
	if err := e.db.Admin.QueryRow(ctx, "SELECT count(*), min(epoch), min(client_id) FROM fence.outbox_event WHERE id = $1", id).Scan(&n, &epoch, &client); err != nil {
		t.Fatal(err)
	}
	if n != 1 || epoch != nil || client != nil {
		t.Fatalf("retried append: %d rows, epoch %v, client %v", n, epoch, client)
	}
	if _, err := gw.Exec(ctx, "INSERT INTO fence.outbox_event (type, gateway_id) VALUES ('lock_acquired', 'gw')"); err == nil {
		t.Fatal("gateway inserted into the outbox directly")
	}
}
