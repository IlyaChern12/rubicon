package pgproxy

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// proxyOpt adjusts the test configuration of a server.
type proxyOpt func(*Config)

type fakeEpochs struct {
	mu   sync.Mutex
	sets map[contracts.ClientID]contracts.EpochSet
	err  error
	n    atomic.Int64
}

func (f *fakeEpochs) set(client contracts.ClientID, set contracts.EpochSet) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sets == nil {
		f.sets = make(map[contracts.ClientID]contracts.EpochSet)
	}
	f.sets[client] = set
}

func (f *fakeEpochs) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeEpochs) Epochs(_ context.Context, client contracts.ClientID) (contracts.EpochSet, error) {
	f.n.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.sets[client], nil
}

type fakeLocks struct {
	mu    sync.Mutex
	err   error
	calls int
	last  contracts.EpochSet
}

func (f *fakeLocks) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeLocks) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeLocks) CheckLocks(_ context.Context, _ contracts.ClientID, epochs contracts.EpochSet, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = epochs
	return f.err
}

type fakeHealth struct{ down atomic.Bool }

func (f *fakeHealth) LockServiceAvailable() bool { return !f.down.Load() }

type tablePolicy map[string]contracts.Mode

func (p tablePolicy) TableMode(table string) (contracts.Mode, bool) {
	m, ok := p[table]
	return m, ok
}

type fakeViolations struct {
	mu  sync.Mutex
	got []Violation
}

func (f *fakeViolations) Submit(v Violation) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, v)
	return true
}

func (f *fakeViolations) list() []Violation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Violation(nil), f.got...)
}
