package fenceschema

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

const sampleDetail = `{"type": "write_rejected", "mode": "protect", "epoch": "3:7", "stage": "enter", "reason": "stale_epoch", "lock_key": "lock:account:42", "client_id": "pod-a", "gateway_id": "gw-1", "registered_epoch": "3:8", "registered_owner": "pod-b"}`

func TestParseViolation(t *testing.T) {
	v, err := ParseViolation(sampleDetail)
	if err != nil {
		t.Fatal(err)
	}
	want := Violation{
		Type: contracts.EventWriteRejected, Reason: contracts.ReasonStaleEpoch, Stage: StageEnter,
		Mode: contracts.ModeProtect, GatewayID: "gw-1", ClientID: "pod-a", LockKey: "lock:account:42",
		Epoch: "3:7", RegisteredEpoch: "3:8", RegisteredOwner: "pod-b",
	}
	if fmt.Sprint(v) != fmt.Sprint(want) {
		t.Fatalf("got %+v", v)
	}
	for _, bad := range []string{"", "{", `{"reason":"stale_epoch"}`, `{"stage":"enter"}`} {
		if _, err := ParseViolation(bad); err == nil {
			t.Errorf("ParseViolation(%q) accepted", bad)
		}
	}
}

func TestViolationFromError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		ok   bool
	}{
		{"rejection", &pgconn.PgError{Code: "40001", Message: "rubicon: write rejected", Detail: sampleDetail}, true},
		{"wrapped", fmt.Errorf("exec: %w", &pgconn.PgError{Code: "40001", Message: "rubicon: x", Detail: sampleDetail}), true},
		{"plain serialization failure", &pgconn.PgError{Code: "40001", Message: "could not serialize access"}, false},
		{"other code", &pgconn.PgError{Code: "42501", Message: "rubicon: x", Detail: sampleDetail}, false},
		{"bad detail", &pgconn.PgError{Code: "40001", Message: "rubicon: x", Detail: "{}"}, false},
		{"not a pg error", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, ok := ViolationFromError(tt.err)
			if ok != tt.ok {
				t.Fatalf("ok = %v", ok)
			}
			if ok && v.LockKey != "lock:account:42" {
				t.Fatalf("got %+v", v)
			}
		})
	}
}
