package pgproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// EpochSource returns the epochs a client holds right now. The proxy calls
// it once per transaction, right before fence.enter, and never caches the
// result: in pool mode the implementation must read fence:{T}:holder (see
// HolderEpochSource), in sidecar mode it may read the local epoch cache.
type EpochSource interface {
	Epochs(ctx context.Context, client contracts.ClientID) (contracts.EpochSet, error)
}

// LockChecker verifies before commit that every lock of the transaction
// still belongs to the client with the same epoch and will not expire
// within minTTL. It returns an error wrapping ErrLockLost when a lock is
// gone and any other error when the check could not be made.
type LockChecker interface {
	CheckLocks(ctx context.Context, client contracts.ClientID, epochs contracts.EpochSet, minTTL time.Duration) error
}

// ErrLockLost means the client no longer owns a lock or the lock is about
// to expire.
var ErrLockLost = errors.New("lock lost")

// LockLostError names the lock that failed the pre-commit check.
type LockLostError struct {
	Key    contracts.LockKey
	Reason string
}

// Error implements error.
func (e *LockLostError) Error() string {
	return fmt.Sprintf("lock %q lost: %s", e.Key, e.Reason)
}

// Unwrap makes errors.Is(err, ErrLockLost) true.
func (e *LockLostError) Unwrap() error { return ErrLockLost }

// Reasons reported in LockLostError.
const (
	LockReasonReleased    = "released"
	LockReasonOtherClient = "other_client"
	LockReasonEpoch       = "epoch_changed"
	LockReasonExpiring    = "expiring"
)

// HealthState reports whether the lock service can be trusted: Redis is
// reachable and the generation for its current master is known.
type HealthState interface {
	LockServiceAvailable() bool
}

// TablePolicy tells which tables are protected and in which mode. Names
// come from the statement text: "schema.table" or a bare "table".
type TablePolicy interface {
	TableMode(table string) (contracts.Mode, bool)
}

// ClientIDResolver derives the ClientID of an accepted connection.
type ClientIDResolver interface {
	ClientID(conn net.Conn) (contracts.ClientID, error)
}

// StaticClientID is the sidecar resolver: every connection belongs to the
// one pod the gateway runs next to.
type StaticClientID contracts.ClientID

// ClientID implements ClientIDResolver.
func (s StaticClientID) ClientID(net.Conn) (contracts.ClientID, error) {
	if s == "" {
		return "", errors.New("client id is not configured")
	}
	return contracts.ClientID(s), nil
}

// SourceIPClientID is the pool resolver: the ClientID is the source IP of
// the connection, which proxyproto.Conn takes from the PROXY header. The
// port is dropped because one client opens many connections.
type SourceIPClientID struct{}

// ClientID implements ClientIDResolver.
func (SourceIPClientID) ClientID(conn net.Conn) (contracts.ClientID, error) {
	ap, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		return "", fmt.Errorf("client address %q: %w", conn.RemoteAddr(), err)
	}
	return contracts.ClientID(ap.Addr().Unmap().String()), nil
}
