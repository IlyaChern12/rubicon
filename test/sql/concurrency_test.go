//go:build integration

package sqltest

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/fenceschema"
)

// write is one committed write to account 1: the epoch counter it carried
// and the balance it replaced, read under the row lock.
type write struct {
	client string
	epoch  int64
	prev   int64
}

// TestNFR02_ConcurrentEpochsLinearizable runs many clients against one key
// at once, two clients per epoch, in jittered order and with random pauses
// between fence.enter and the write. Every write sets the balance to its
// epoch counter and remembers the balance it replaced. NFR-02 holds if the
// replaced value is always smaller: no write with a smaller (or equal,
// foreign) epoch lands after a write with a larger one.
func TestNFR02_ConcurrentEpochsLinearizable(t *testing.T) {
	const epochs = 40
	for _, strategy := range []contracts.LockStrategy{contracts.LockStrategyRow, contracts.LockStrategyAdvisory} {
		t.Run(string(strategy), func(t *testing.T) {
			d := newDemo(t, contracts.ModeProtect, strategy)
			mustExec(t, d.db.Admin, "UPDATE accounts SET balance = 0 WHERE id = 1")
			warm(t, d.app, 40)

			type attempt struct {
				client string
				epoch  int64
			}
			var attempts []attempt
			for e := int64(1); e <= epochs; e++ {
				attempts = append(attempts, attempt{fmt.Sprintf("pod-%d-a", e), e}, attempt{fmt.Sprintf("pod-%d-b", e), e})
			}
			rand.Shuffle(len(attempts), func(i, j int) { attempts[i], attempts[j] = attempts[j], attempts[i] })

			var (
				mu       sync.Mutex
				writes   []write
				rejected int
				wg       sync.WaitGroup
			)
			for _, a := range attempts {
				wg.Go(func() {
					// Start roughly in epoch order with a jitter wider than the
					// gap, so that neighbors overtake each other.
					time.Sleep(time.Duration(a.epoch)*3*time.Millisecond + time.Duration(rand.IntN(6000))*time.Microsecond)
					var w write
					err := d.txAs(t, a.client, map[string]string{keyAccount1: fmt.Sprintf("1:%d", a.epoch)}, func(tx pgx.Tx) error {
						time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
						if err := tx.QueryRow(t.Context(), "SELECT balance FROM accounts WHERE id = 1 FOR UPDATE").Scan(&w.prev); err != nil {
							return err
						}
						_, err := tx.Exec(t.Context(), "UPDATE accounts SET balance = $1 WHERE id = 1", a.epoch)
						return err
					})
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						if _, ok := fenceschema.ViolationFromError(err); !ok {
							t.Errorf("%s: unexpected error %v", a.client, err)
						}
						rejected++
						return
					}
					w.client, w.epoch = a.client, a.epoch
					writes = append(writes, w)
				})
			}
			wg.Wait()

			if len(writes) == 0 || rejected == 0 {
				t.Fatalf("%d writes, %d rejected: the run did not interleave", len(writes), rejected)
			}
			for _, w := range writes {
				if w.prev >= w.epoch {
					t.Errorf("%s wrote epoch %d over a write of epoch %d", w.client, w.epoch, w.prev)
				}
			}
			t.Logf("%s: %d writes committed, %d rejected", strategy, len(writes), rejected)
		})
	}
}

// TestNFR02_WriteWithoutEpochAfterOwner runs owners and a client without an
// epoch against one key at once. The client may write only while nobody
// owns the key: once an owner has written, every write without epoch must
// be rejected.
//
// Deadlocks are expected here and allowed: the client without epoch locks
// the data row before its trigger reaches fence_state, an owner locks
// fence_state in fence.enter before the data row. PostgreSQL aborts one of
// them with 40P01, which is as retryable as 40001 and changes nothing.
func TestNFR02_WriteWithoutEpochAfterOwner(t *testing.T) {
	d := newDemo(t, contracts.ModeProtect, contracts.LockStrategyRow)
	mustExec(t, d.db.Admin, "UPDATE accounts SET balance = 0 WHERE id = 1")

	var (
		mu     sync.Mutex
		passed []int64 // balance replaced by each accepted write without epoch
		wg     sync.WaitGroup
	)
	for i := range 60 {
		wg.Go(func() {
			time.Sleep(time.Duration(rand.IntN(5)) * time.Millisecond)
			if i%3 != 0 {
				epoch := int64(i + 1)
				err := d.txAs(t, fmt.Sprintf("owner-%d", i), map[string]string{keyAccount1: fmt.Sprintf("1:%d", epoch)}, func(tx pgx.Tx) error {
					_, err := tx.Exec(t.Context(), "UPDATE accounts SET balance = $1 WHERE id = 1", epoch)
					return err
				})
				if _, ok := fenceschema.ViolationFromError(err); err != nil && !ok && !isDeadlock(err) {
					t.Errorf("owner: %v", err)
				}
				return
			}
			var prev int64
			err := d.txAs(t, "stranger", nil, func(tx pgx.Tx) error {
				if err := tx.QueryRow(t.Context(), "SELECT balance FROM accounts WHERE id = 1 FOR UPDATE").Scan(&prev); err != nil {
					return err
				}
				_, err := tx.Exec(t.Context(), "UPDATE accounts SET balance = balance WHERE id = 1")
				return err
			})
			if err != nil {
				v, ok := fenceschema.ViolationFromError(err)
				if (!ok || v.Reason != contracts.ReasonMissingEpoch) && !isDeadlock(err) {
					t.Errorf("stranger: %v", err)
				}
				return
			}
			mu.Lock()
			passed = append(passed, prev)
			mu.Unlock()
		})
	}
	wg.Wait()
	for _, prev := range passed {
		if prev != 0 {
			t.Errorf("write without epoch accepted after an owner wrote epoch %d", prev)
		}
	}
}

// warm opens n connections up front, so that connection setup does not
// bunch the goroutines together.
func warm(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	conns := make([]*pgxpool.Conn, 0, n)
	for range n {
		c, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Release()
	}
}

func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// Clients entering with the same keys in any order must not deadlock:
// fence.enter locks keys in sorted order.
func TestEnterMultiKeyNoDeadlock(t *testing.T) {
	for _, strategy := range []contracts.LockStrategy{contracts.LockStrategyRow, contracts.LockStrategyAdvisory} {
		t.Run(string(strategy), func(t *testing.T) {
			d := newDemo(t, contracts.ModeProtect, strategy)
			var wg sync.WaitGroup
			for i := range 40 {
				wg.Go(func() {
					epochs := map[string]string{
						keyAccount1: fmt.Sprintf("1:%d", i+1),
						keyAccount2: fmt.Sprintf("1:%d", 41-i),
					}
					err := d.txAs(t, fmt.Sprintf("pod-%d", i), epochs, func(tx pgx.Tx) error {
						time.Sleep(time.Millisecond)
						_, err := tx.Exec(t.Context(), "UPDATE accounts SET balance = balance + 1")
						return err
					})
					if _, ok := fenceschema.ViolationFromError(err); err != nil && !ok {
						t.Errorf("pod-%d: %v", i, err)
					}
				})
			}
			wg.Wait()
		})
	}
}
