//go:build integration

package redisproxy

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/IlyaChern12/rubicon/internal/generation"
)

const redisImage = "redis:7.4-alpine"

// redisNode is a Redis container reachable from the test process at Addr
// and from other containers at IP:6379.
type redisNode struct {
	c    testcontainers.Container
	Addr string
	IP   string
}

func startContainer(ctx context.Context, t *testing.T, req testcontainers.ContainerRequest) testcontainers.Container {
	t.Helper()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: req, Started: true})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start %s: %v", req.Image, err)
	}
	return c
}

func endpoint(ctx context.Context, t *testing.T, c testcontainers.Container, port string) string {
	t.Helper()
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.MappedPort(ctx, port)
	if err != nil {
		t.Fatal(err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, p.Port())
}

func startRedis(ctx context.Context, t *testing.T, netName string, args ...string) redisNode {
	t.Helper()
	req := testcontainers.ContainerRequest{
		Image:        redisImage,
		ExposedPorts: []string{"6379/tcp"},
		Cmd:          append([]string{"redis-server", "--save", "", "--appendonly", "no", "--maxmemory-policy", "noeviction"}, args...),
		WaitingFor:   wait.ForLog("Ready to accept connections").WithStartupTimeout(time.Minute),
	}
	if netName != "" {
		req.Networks = []string{netName}
	}
	c := startContainer(ctx, t, req)
	n := redisNode{c: c, Addr: endpoint(ctx, t, c, "6379/tcp")}
	if netName != "" {
		ip, err := c.ContainerIP(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
	}
	return n
}

func newNetwork(ctx context.Context, t *testing.T) string {
	t.Helper()
	nw, err := network.New(ctx)
	testcontainers.CleanupNetwork(t, nw)
	if err != nil {
		t.Fatal(err)
	}
	return nw.Name
}

// addrMap translates container addresses announced by Sentinel into the
// ports Docker publishes on the host.
type addrMap struct {
	mu sync.Mutex
	m  map[string]string
}

func (a *addrMap) add(from, to string) {
	a.mu.Lock()
	if a.m == nil {
		a.m = map[string]string{}
	}
	a.m[from] = to
	a.mu.Unlock()
}

func (a *addrMap) get(addr string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if to, ok := a.m[addr]; ok {
		return to
	}
	return addr
}

func sentinelConf(masterIP string) string {
	return strings.Join([]string{
		"port 26379",
		fmt.Sprintf("sentinel monitor mymaster %s 6379 1", masterIP),
		"sentinel down-after-milliseconds mymaster 1000",
		"sentinel failover-timeout mymaster 5000",
		"sentinel parallel-syncs mymaster 1",
		"",
	}, "\n")
}

// memStore is an in-memory generation.Store with the idempotence of
// fence.next_generation; the PostgreSQL implementation has its own test.
type memStore struct {
	mu   sync.Mutex
	next int64
	byID map[string]int64
}

func (m *memStore) NextGeneration(_ context.Context, replid string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byID == nil {
		m.byID, m.next = map[string]int64{}, 1
	}
	if g, ok := m.byID[replid]; ok {
		return g, nil
	}
	g := m.next
	m.next++
	m.byID[replid] = g
	return g, nil
}

var _ generation.Store = (*memStore)(nil)
