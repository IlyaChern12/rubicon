package redisproxy

import (
	"context"
	"net"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Dialer opens a connection to the current Redis master. In Sentinel mode
// it asks Sentinel for the master address on every call, so a session that
// starts after a failover lands on the new master.
type Dialer interface {
	DialMaster(ctx context.Context) (net.Conn, error)
}

// GenerationSource hands out epoch generations for master_replid values.
// It is implemented by generation.Tracker.
type GenerationSource interface {
	// Generation returns the generation of replid, obtaining a new one from
	// PostgreSQL if replid has not been seen. It fails while PostgreSQL is
	// unreachable.
	Generation(ctx context.Context, replid string) (int64, error)
	// Current returns the newest master_replid the gateway knows of and its
	// generation, or "" and 0 before the first one.
	Current() (replid string, gen int64)
}

// TTLSource recommends a lease for a lock key. The proxy applies
// max(requested, recommended), so a recommendation can only extend a
// lease. It is implemented by the control plane cache.
type TTLSource interface {
	Recommend(key contracts.LockKey) (time.Duration, bool)
}

// HealthState receives the availability of Redis. The PostgreSQL proxy
// fails closed while Redis is unavailable.
type HealthState interface {
	SetRedisAvailable(ok bool)
}

// ClientIdentifier returns the ClientID of a new connection and the
// connection to use from then on, which differs from conn when a PROXY
// protocol header had to be consumed.
type ClientIdentifier func(conn net.Conn) (contracts.ClientID, net.Conn, error)

// StaticClient identifies every connection as id: the sidecar mode, where
// the gateway serves a single pod.
func StaticClient(id contracts.ClientID) ClientIdentifier {
	return func(conn net.Conn) (contracts.ClientID, net.Conn, error) {
		return id, conn, nil
	}
}

// NetDialer dials a fixed address: the direct mode and tests.
type NetDialer struct {
	Addr    string
	Timeout time.Duration
}

// DialMaster implements Dialer.
func (d NetDialer) DialMaster(ctx context.Context) (net.Conn, error) {
	nd := net.Dialer{Timeout: d.Timeout}
	return nd.DialContext(ctx, "tcp", d.Addr)
}
