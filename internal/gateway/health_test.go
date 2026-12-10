package gateway

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeGen struct{ gen int64 }

func (f *fakeGen) Current() (string, int64) { return "replid", f.gen }

func TestHealth(t *testing.T) {
	gen := &fakeGen{}
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "fail_closed"})
	var logs bytes.Buffer
	h := NewHealth(gen, gauge, slog.New(slog.NewTextHandler(&logs, nil)))
	if h.LockServiceAvailable() || h.Ready() || testutil.ToFloat64(gauge) != 1 {
		t.Fatal("nothing is available at start")
	}
	h.SetRedisAvailable(true)
	if h.LockServiceAvailable() {
		t.Fatal("no generation yet")
	}
	gen.gen = 3
	h.Refresh()
	if !h.LockServiceAvailable() || testutil.ToFloat64(gauge) != 0 || h.Generation() != 3 {
		t.Fatal("redis and generation known: lock service available")
	}
	if h.Ready() {
		t.Fatal("not ready without PgBouncer")
	}
	h.SetPostgresAvailable(true)
	if !h.Ready() || !h.PostgresAvailable() || !h.RedisAvailable() {
		t.Fatal("all up: ready")
	}
	h.SetRedisAvailable(false)
	if h.LockServiceAvailable() || h.Ready() || testutil.ToFloat64(gauge) != 1 {
		t.Fatal("redis down: fail closed")
	}
	h.SetRedisAvailable(false)
	if n := strings.Count(logs.String(), "fail closed"); n != 1 {
		t.Fatalf("transition must be logged once, got %d:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "lock service available") {
		t.Fatal("recovery must be logged")
	}
}

func TestHealthNilCollaborators(t *testing.T) {
	h := NewHealth(&fakeGen{gen: 1}, nil, nil)
	h.SetRedisAvailable(true)
	h.SetRedisAvailable(false)
	if h.LockServiceAvailable() {
		t.Fatal("redis is down")
	}
}
