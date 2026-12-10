package redisproxy

import (
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func newTestLog(t *testing.T) *ReleaseLog {
	t.Helper()
	l, err := NewReleaseLog(10*time.Second, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestReleaseLogOff(t *testing.T) {
	l, err := NewReleaseLog(0, nil, nil, nil)
	if l != nil || err != nil {
		t.Fatalf("zero window: %v %v", l, err)
	}
	l.add(&release{key: "k", token: "t"})
	l.Notify()
	l.Run(t.Context(), nil)
}

func TestReleaseLogKeepsWindow(t *testing.T) {
	l := newTestLog(t)
	now := time.Unix(100, 0)
	l.now = func() time.Time { return now }
	l.add(&release{key: "k", token: "old"})
	now = now.Add(6 * time.Second)
	// Releases of one key are all kept: the stale lock on the new master
	// may belong to any of them.
	l.add(&release{key: "k", token: "a"})
	l.add(&release{key: "k", token: "b"})
	now = now.Add(5 * time.Second)
	got := l.due(1)
	if len(got) != 2 || got[0].token != "a" || got[1].token != "b" {
		t.Fatalf("kept %+v", got)
	}
	// What was checked on one master is due again on the next.
	got[0].checked = 1
	if n := len(l.due(1)); n != 1 {
		t.Fatalf("%d due in the same generation", n)
	}
	if n := len(l.due(2)); n != 2 {
		t.Fatalf("%d due in the next generation", n)
	}
	// A release made in the current generation waits for the next one.
	l.add(&release{key: "k", token: "c", epoch: contracts.Epoch{Generation: 2, Counter: 1}})
	if a, b := len(l.due(2)), len(l.due(3)); a != 2 || b != 3 {
		t.Fatalf("due %d and %d", a, b)
	}
}

func TestReleaseLogIsBounded(t *testing.T) {
	l := newTestLog(t)
	for range maxReleases + 10 {
		l.add(&release{key: "k", token: "t"})
	}
	if n := len(l.due(2)); n != maxReleases {
		t.Fatalf("kept %d", n)
	}
}

func TestReleaseLogAddRules(t *testing.T) {
	epoch := contracts.Epoch{Generation: 1, Counter: 2}
	tests := []struct {
		name string
		r    release
		want int
	}{
		{"redsync", release{token: "t", acked: true, epoch: epoch}, 1},
		{"redsync unconfirmed", release{token: "t"}, 1},
		{"redisson", release{token: "t", redisson: true, acked: true, epoch: epoch}, 1},
		{"redisson unconfirmed", release{token: "t", redisson: true, epoch: epoch}, 0},
		{"redisson without epoch", release{token: "t", redisson: true, acked: true}, 0},
		{"no token", release{acked: true, epoch: epoch}, 0},
	}
	for _, tt := range tests {
		l := newTestLog(t)
		l.add(&tt.r)
		if n := len(l.due(2)); n != tt.want {
			t.Errorf("%s: kept %d, want %d", tt.name, n, tt.want)
		}
	}
}

func TestReleaseMatches(t *testing.T) {
	epoch := contracts.Epoch{Generation: 1, Counter: 7}
	tests := []struct {
		name          string
		r             release
		token, g, cnt string
		want          bool
	}{
		{"same acquire", release{token: "t", epoch: epoch}, "t", "1", "7", true},
		{"other token", release{token: "t", epoch: epoch}, "x", "1", "7", false},
		{"later acquire", release{token: "t", epoch: epoch}, "t", "1", "8", false},
		{"unknown epoch, before the failover", release{token: "t"}, "t", "1", "8", true},
		{"unknown epoch, after the failover", release{token: "t"}, "t", "2", "1", false},
		{"redisson needs the epoch", release{token: "t", redisson: true}, "t", "1", "7", false},
		{"no holder", release{token: "t", epoch: epoch}, "", "", "", false},
	}
	for _, tt := range tests {
		if got := tt.r.matches(tt.token, tt.g, tt.cnt, 2); got != tt.want {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}
