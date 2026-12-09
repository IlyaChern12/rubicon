package pgproxy

import (
	"context"
	"fmt"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Holder is the content of fence:{T}:holder together with the remaining
// lifetime of the lock key K.
type Holder struct {
	// Found is false when the hash does not exist.
	Found  bool
	Client contracts.ClientID
	Epoch  contracts.Epoch
	// PTTL is the remaining lifetime of K; zero or negative when K is gone.
	PTTL time.Duration
}

// HolderReader reads the holder hash and PTTL of K, preferably in one round
// trip.
type HolderReader interface {
	ReadHolder(ctx context.Context, key contracts.LockKey) (Holder, error)
}

// KeyHinter lists the lock keys a client may hold. In pool mode it is the
// local epoch cache: it only says which holder hashes to read.
type KeyHinter interface {
	Keys(client contracts.ClientID) []contracts.LockKey
}

// HolderEpochSource is the pool-mode EpochSource from docs/contracts.md
// section 6: an epoch is taken from fence:{T}:holder only when the holder
// names this client. A cached epoch may come from an earlier acquire made
// through another gateway replica, so it is never passed to fence.enter.
type HolderEpochSource struct {
	Hints   KeyHinter
	Holders HolderReader
}

// Epochs implements EpochSource.
func (h HolderEpochSource) Epochs(ctx context.Context, client contracts.ClientID) (contracts.EpochSet, error) {
	keys := h.Hints.Keys(client)
	if len(keys) == 0 {
		return nil, nil
	}
	set := make(contracts.EpochSet, len(keys))
	for _, k := range keys {
		hd, err := h.Holders.ReadHolder(ctx, k)
		if err != nil {
			return nil, fmt.Errorf("read holder of %q: %w", k, err)
		}
		if hd.Found && hd.Client == client && !hd.Epoch.IsZero() && hd.PTTL > 0 {
			set[k] = hd.Epoch
		}
	}
	return set, nil
}

// HolderLockChecker is a LockChecker on top of HolderReader.
type HolderLockChecker struct {
	Holders HolderReader
}

// CheckLocks implements LockChecker.
func (c HolderLockChecker) CheckLocks(ctx context.Context, client contracts.ClientID, epochs contracts.EpochSet, minTTL time.Duration) error {
	for k, e := range epochs {
		hd, err := c.Holders.ReadHolder(ctx, k)
		if err != nil {
			return fmt.Errorf("read holder of %q: %w", k, err)
		}
		switch {
		case !hd.Found || hd.PTTL <= 0:
			return &LockLostError{Key: k, Reason: LockReasonReleased}
		case hd.Client != client:
			return &LockLostError{Key: k, Reason: LockReasonOtherClient}
		case hd.Epoch != e:
			return &LockLostError{Key: k, Reason: LockReasonEpoch}
		case hd.PTTL <= minTTL:
			return &LockLostError{Key: k, Reason: LockReasonExpiring}
		}
	}
	return nil
}
