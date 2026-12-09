//go:build record

package lockproto

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-redsync/redsync/v4"
	"github.com/go-redsync/redsync/v4/redis/goredis/v9"
	"github.com/redis/go-redis/v9"
)

// TestRecord produces the traffic in testdata/traffic: it runs redsync and
// the Redisson scripts against redis-server on 127.0.0.1:6399. To refresh
// the file, start `redis-cli -p 6399 monitor > out.monitor`, run
// `go test -tags record -run TestRecord ./internal/lockproto/`, and replace
// the client ports with 50000.
func TestRecord(t *testing.T) {
	ctx := context.Background()
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6399"})
	rs := redsync.New(goredis.NewPool(c))
	m := rs.NewMutex("lock:account:42", redsync.WithExpiry(8*time.Second), redsync.WithValue("tok-1"))
	if err := m.LockContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExtendContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.UnlockContext(ctx); err != nil {
		t.Fatal(err)
	}
	m2 := rs.NewMutex("{order}:7", redsync.WithExpiry(3*time.Second), redsync.WithSetNXOnExtend(), redsync.WithValue("tok-2"))
	if err := m2.LockContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.ExtendContext(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.UnlockContext(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"redisson-3.17.7", "redisson-4.x"} {
		read := func(n string) *redis.Script {
			b, err := os.ReadFile(filepath.Join("testdata/scripts", dir, n))
			if err != nil {
				t.Fatal(err)
			}
			return redis.NewScript(string(b))
		}
		lock := read("lock.lua")
		name := "8a1c-uuid:1"
		for i := 0; i < 2; i++ {
			if err := lock.Run(ctx, c, []string{"inventory:sku:9"}, 30000, name).Err(); err != nil && err != redis.Nil {
				t.Fatal(err)
			}
		}
		if dir == "redisson-3.17.7" {
			read("renew.lua").Run(ctx, c, []string{"inventory:sku:9"}, 30000, name)
			read("unlock.lua").Run(ctx, c, []string{"inventory:sku:9", "redisson_lock__channel:{inventory:sku:9}"}, 0, 30000, name)
			read("unlock.lua").Run(ctx, c, []string{"inventory:sku:9", "redisson_lock__channel:{inventory:sku:9}"}, 0, 30000, name)
		} else {
			read("renew_batch.lua").Run(ctx, c, []string{"inventory:sku:9"}, 30000, name)
			ch := "redisson_lock__channel:{inventory:sku:9}"
			latch := "redisson_unlock_latch:{inventory:sku:9}:req1"
			read("unlock.lua").Run(ctx, c, []string{"inventory:sku:9", ch, latch}, 0, 30000, name, "PUBLISH", 5000)
			c.Del(ctx, latch)
			read("unlock.lua").Run(ctx, c, []string{"inventory:sku:9", ch, latch}, 0, 30000, name, "PUBLISH", 5000)
		}
	}
	c.Get(ctx, "unrelated")
}
