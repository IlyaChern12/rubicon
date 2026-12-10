package s3store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Memory is an in-memory bucket for unit tests. The hooks, when set, are
// called under no lock and may inject failures.
type Memory struct {
	// BeforePut fails the PUT before the object is stored.
	BeforePut func(key string) error
	// AfterPut runs once the object is stored; its error is returned as if
	// the reply had been lost.
	AfterPut func(key string) error

	mu      sync.Mutex
	objects map[string][]byte
	puts    int
}

// NewMemory returns an empty bucket.
func NewMemory() *Memory {
	return &Memory{objects: map[string][]byte{}}
}

// PutIfAbsent implements ObjectStore.
func (m *Memory) PutIfAbsent(_ context.Context, key string, body []byte, _ string) (bool, error) {
	if m.BeforePut != nil {
		if err := m.BeforePut(key); err != nil {
			return false, err
		}
	}
	m.mu.Lock()
	_, exists := m.objects[key]
	if !exists {
		m.objects[key] = slices.Clone(body)
		m.puts++
	}
	m.mu.Unlock()
	if m.AfterPut != nil {
		if err := m.AfterPut(key); err != nil {
			return false, err
		}
	}
	return !exists, nil
}

// Get implements ObjectStore.
func (m *Memory) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return slices.Clone(b), nil
}

// List returns keys under prefix after startAfter in lexical order.
func (m *Memory) List(_ context.Context, prefix, startAfter string, limit int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) && k > startAfter {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if limit > 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	return keys, nil
}

// Put stores an object unconditionally, for preparing test state.
func (m *Memory) Put(key string, body []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = slices.Clone(body)
}

// Puts returns how many objects PutIfAbsent created.
func (m *Memory) Puts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.puts
}
