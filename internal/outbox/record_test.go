package outbox

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

func TestNormalizeDetails(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		extra map[string]string
		want  string
		err   bool
	}{
		{name: "empty", raw: "", want: ""},
		{name: "empty object", raw: "{}", want: ""},
		{name: "sorted and compacted", raw: `{"b": 1, "a": {"y": [1, 2], "x": null}}`, want: `{"a":{"y":[1,2],"x":null},"b":1}`},
		{name: "extra", raw: `{"operation": "UPDATE"}`, extra: map[string]string{"before_image": "k"}, want: `{"before_image":"k","operation":"UPDATE"}`},
		{name: "big number kept", raw: `{"n": 12345678901234567890}`, want: `{"n":12345678901234567890}`},
		{name: "not an object", raw: `[1]`, err: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeDetails([]byte(tt.raw), tt.extra)
			if (err != nil) != tt.err {
				t.Fatalf("err = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestBatchKey(t *testing.T) {
	first := uuid.MustParse("019b0a2e-5c00-7abc-8def-0123456789ab")
	last := uuid.MustParse("019b0a2e-5c01-7abc-8def-0123456789ac")
	got := BatchKey("events/", first, last)
	ts := uuidTime(first)
	want := "events/" + ts.Format("2006/01/02/15") + "/" + first.String() + "_" + last.String() + ".jsonl.zst"
	if got != want {
		t.Fatalf("key = %s, want %s", got, want)
	}
	v7, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(uuidTime(v7)); d < 0 || d > time.Minute {
		t.Fatalf("uuidTime of a fresh UUIDv7 is %s away", d)
	}
}

func TestEncodeDecodeBatch(t *testing.T) {
	records := []Record{
		{
			ID: "019b0a2e-5c00-7abc-8def-0123456789ab", TS: "2026-12-09T10:00:00.123456Z", Type: "lock_acquired", GatewayID: "gw-1",
			ClientID: "billing-0", LockKey: "lock:account:1", Epoch: "1:2",
		},
		{
			ID: "019b0a2e-5c01-7abc-8def-0123456789ab", TS: "2026-12-09T10:00:01Z", Type: "write_rejected", GatewayID: "gw-1",
			Table: "public.accounts", Mode: "protect", TraceID: strings.Repeat("a", 32), Details: json.RawMessage(`{"reason":"stale_epoch"}`),
		},
	}
	plain, err := EncodeBatch(records)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := EncodeBatch(records)
	if !bytes.Equal(plain, again) {
		t.Fatal("encoding is not deterministic")
	}
	if strings.Count(string(plain), "\n") != 2 || strings.Contains(string(plain), `"details":null`) {
		t.Fatalf("unexpected JSON Lines: %s", plain)
	}
	obj, err := s3store.Compress(plain)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeBatch(obj)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Mode != "protect" || string(got[1].Details) != `{"reason":"stale_epoch"}` {
		t.Fatalf("decoded %+v", got)
	}

	ev, err := got[0].Event()
	if err != nil {
		t.Fatal(err)
	}
	if ev.Epoch != (contracts.Epoch{Generation: 1, Counter: 2}) || ev.Type != contracts.EventLockAcquired || ev.TS.Nanosecond() != 123456000 {
		t.Fatalf("event %+v", ev)
	}
	ev, err = got[1].Event()
	if err != nil || ev.Details["reason"] != "stale_epoch" {
		t.Fatalf("event %+v, %v", ev, err)
	}
}

func TestRecordEventErrors(t *testing.T) {
	for _, r := range []Record{
		{ID: "1", TS: "yesterday"},
		{ID: "2", TS: "2026-12-09T10:00:00Z", Epoch: "x"},
		{ID: "3", TS: "2026-12-09T10:00:00Z", Details: json.RawMessage(`[]`)},
	} {
		if _, err := r.Event(); err == nil {
			t.Errorf("record %s: expected error", r.ID)
		}
	}
	if _, err := DecodeBatch([]byte("garbage")); err == nil {
		t.Error("expected error for garbage")
	}
	obj, _ := s3store.Compress([]byte("{not json}\n"))
	if _, err := DecodeBatch(obj); err == nil {
		t.Error("expected error for bad line")
	}
}
