package redisproxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// MetricReleasesReplayed counts releases completed on a new master.
const MetricReleasesReplayed = "rubicon_lock_releases_replayed_total"

const (
	// maxReleases bounds the memory of a ReleaseLog; past it the oldest
	// releases are forgotten.
	maxReleases = 100_000
	replayBatch = 256
	replayEvery = 500 * time.Millisecond
)

// replaySetNX completes the lost release of a redsync lock: KEYS = {lock,
// holder}, ARGV = {token, gen, cnt}. The token and the epoch are checked
// again next to the DEL, so a lock taken in the meantime is left alone.
var replaySetNX = redis.NewScript(`local h = redis.call('HMGET', KEYS[2], 'token', 'gen', 'cnt')
if h[1] ~= ARGV[1] or h[2] ~= ARGV[2] or h[3] ~= ARGV[3] then
  return 0
end
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return 0
end
return redis.call('DEL', KEYS[1])
`)

// replayRedisson does the same for an RLock, ARGV[4] and ARGV[5] being the
// unlock channel and message. It takes one hold back rather than deleting
// the lock: a thread that locked again before the replay re-entered the
// stale lock, under the same epoch, and still holds it.
var replayRedisson = redis.NewScript(`local h = redis.call('HMGET', KEYS[2], 'token', 'gen', 'cnt')
if h[1] ~= ARGV[1] or h[2] ~= ARGV[2] or h[3] ~= ARGV[3] then
  return 0
end
if redis.call('HEXISTS', KEYS[1], ARGV[1]) == 0 then
  return 0
end
if redis.call('HINCRBY', KEYS[1], ARGV[1], -1) > 0 then
  return 1
end
redis.call('DEL', KEYS[1])
redis.call(ARGV[6], ARGV[4], ARGV[5])
return 1
`)

// release is a release the gateway has passed on to Redis.
type release struct {
	key   contracts.LockKey
	token string
	// epoch is zero when the gateway does not know it: another replica
	// served the acquire, or the cache was cleared by a failover.
	epoch contracts.Epoch
	// redisson locks need channel, message and publish to wake waiters up.
	redisson                  bool
	channel, message, publish string
	// acked is set once Redis has confirmed the release.
	acked bool
	at    time.Time
	// checked is the last generation the release was checked in; only the
	// goroutine that replays uses it.
	checked int64
}

// ReleaseLog remembers recent releases to repeat them after a failover.
//
// Redis replicates asynchronously. A release confirmed by the old master may
// never reach the new one, and then the lock stays taken there until its
// lease ends although its owner is long done. After every change of the
// generation the log looks each recent release up on the new master and
// completes it if the very same acquire, by token and epoch, is still there.
//
// The log only shortens waiting. It is not on the path of correctness: a
// forgotten release costs the rest of the lease, and stale writes are
// refused by their epochs either way. A nil log does nothing.
type ReleaseLog struct {
	window   time.Duration
	gens     GenerationSource
	log      *slog.Logger
	now      func() time.Time
	replayed prometheus.Counter
	wake     chan struct{}

	mu    sync.Mutex
	items []*release // oldest first
}

// NewReleaseLog returns a log that keeps releases for window, or nil when
// window is not positive. reg may be nil.
func NewReleaseLog(window time.Duration, gens GenerationSource, logger *slog.Logger, reg prometheus.Registerer) (*ReleaseLog, error) {
	if window <= 0 {
		return nil, nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	l := &ReleaseLog{
		window: window,
		gens:   gens,
		log:    logger.With(slog.String("component", "releases")),
		now:    time.Now,
		replayed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: MetricReleasesReplayed,
			Help: "Lock releases lost in a failover and completed on the new master.",
		}),
		wake: make(chan struct{}, 1),
	}
	if reg != nil {
		if err := reg.Register(l.replayed); err != nil {
			return nil, fmt.Errorf("redisproxy: register metric: %w", err)
		}
	}
	return l, nil
}

// Notify starts a replay; call it when the generation changes.
func (l *ReleaseLog) Notify() {
	if l == nil {
		return
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// add remembers r. A release Redis has not confirmed is kept only for
// redsync, whose token is unique to the acquire: Redisson repeats its own
// unlock, and taking a hold back twice could free a lock still in use.
func (l *ReleaseLog) add(r *release) {
	if l == nil || r.token == "" || (r.redisson && (!r.acked || r.epoch == contracts.Epoch{})) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)
	if len(l.items) >= maxReleases {
		l.items = l.items[1:]
	}
	r.at = now
	l.items = append(l.items, r)
}

// prune drops what is older than the window.
func (l *ReleaseLog) prune(now time.Time) {
	n := 0
	for n < len(l.items) && now.Sub(l.items[n].at) > l.window {
		n++
	}
	l.items = l.items[n:]
}

// due returns the releases to check on the master of generation gen. They
// stay in the log until the window ends: another failover may follow, and
// then the same releases have to be checked again.
func (l *ReleaseLog) due(gen int64) []*release {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(l.now())
	var out []*release
	for _, r := range l.items {
		// Locks of this generation were released on this very master.
		if r.checked < gen && r.epoch.Generation < gen {
			out = append(out, r)
		}
	}
	return out
}

// Run replays releases on the master behind c after every Notify, until ctx
// is done. Sessions of the old master report a few more releases after the
// generation has changed, so the replay goes on for the whole window.
func (l *ReleaseLog) Run(ctx context.Context, c redis.Cmdable) {
	if l == nil {
		return
	}
	t := time.NewTicker(replayEvery)
	defer t.Stop()
	var until time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
			until = l.now().Add(l.window)
		case <-t.C:
			if until.IsZero() || l.now().After(until) {
				continue
			}
		}
		n, err := l.Replay(ctx, c)
		if err != nil && ctx.Err() == nil {
			// Expected while the failover is going on; the next tick retries.
			l.log.Debug("release replay", slog.Any("err", err))
		}
		if n > 0 {
			l.log.Info("lost releases completed", slog.Int("locks", n))
		}
	}
}

// errOtherMaster: c is not connected to the master of the current
// generation yet.
var errOtherMaster = errors.New("not the master of the current generation")

// Replay checks the remembered releases against the master behind c and
// returns how many it completed. A release is checked once per generation:
// either the lock survived the failover by then, or it never will. Replay
// must not run concurrently with itself.
func (l *ReleaseLog) Replay(ctx context.Context, c redis.Cmdable) (int, error) {
	replid, gen := l.gens.Current()
	info, err := c.Info(ctx, "replication").Result()
	if err != nil {
		return 0, fmt.Errorf("info replication: %w", err)
	}
	if role, id := parseReplicationText([]byte(info)); role != "master" || id != replid {
		return 0, errOtherMaster
	}
	byKey := make(map[contracts.LockKey][]*release)
	var keys []contracts.LockKey
	for _, r := range l.due(gen) {
		if _, ok := byKey[r.key]; !ok {
			keys = append(keys, r.key)
		}
		byKey[r.key] = append(byKey[r.key], r)
	}
	done := 0
	for batch := range slices.Chunk(keys, replayBatch) {
		n, err := l.replayKeys(ctx, c, batch, byKey, gen)
		done += n
		l.replayed.Add(float64(n))
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

// replayKeys reads the holders of keys in one round trip and completes the
// releases that match.
func (l *ReleaseLog) replayKeys(ctx context.Context, c redis.Cmdable, keys []contracts.LockKey, byKey map[contracts.LockKey][]*release, gen int64) (int, error) {
	holders := make([]*redis.SliceCmd, len(keys))
	if _, err := c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, k := range keys {
			holders[i] = p.HMGet(ctx, k.HolderKey(), contracts.HolderFieldToken, contracts.HolderFieldGeneration, contracts.HolderFieldCounter)
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("read holders: %w", err)
	}
	done := 0
	for i, k := range keys {
		v := holders[i].Val()
		if len(v) != 3 {
			continue
		}
		token, _ := v[0].(string)
		g, _ := v[1].(string)
		cnt, _ := v[2].(string)
		for _, r := range byKey[k] {
			if !r.matches(token, g, cnt, gen) {
				continue
			}
			if r.redisson {
				// Taking a hold back must not be repeated, not even when
				// the outcome is unknown, see add.
				r.checked = math.MaxInt64
			}
			ok, err := l.complete(ctx, c, r, g, cnt)
			if err != nil {
				return done, fmt.Errorf("complete release of %s: %w", k, err)
			}
			if ok {
				done++
			}
			break
		}
		for _, r := range byKey[k] {
			r.checked = max(r.checked, gen)
		}
	}
	return done, nil
}

// matches reports whether the holder is the acquire that r released: the
// same token and epoch or, when the epoch is unknown, a redsync token taken
// before the failover.
func (r *release) matches(token, g, cnt string, gen int64) bool {
	if token != r.token {
		return false
	}
	hg, err := strconv.ParseInt(g, 10, 64)
	if err != nil || hg >= gen {
		return false
	}
	if (r.epoch == contracts.Epoch{}) {
		return !r.redisson
	}
	return hg == r.epoch.Generation && cnt == strconv.FormatInt(r.epoch.Counter, 10)
}

func (l *ReleaseLog) complete(ctx context.Context, c redis.Cmdable, r *release, g, cnt string) (bool, error) {
	keys := []string{string(r.key), r.key.HolderKey()}
	var n int64
	var err error
	if r.redisson {
		n, err = replayRedisson.Eval(ctx, c, keys, r.token, g, cnt, r.channel, r.message, r.publish).Int64()
	} else {
		n, err = replaySetNX.Eval(ctx, c, keys, r.token, g, cnt).Int64()
	}
	return n == 1, err
}
