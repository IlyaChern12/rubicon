package generation

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// switchMasterChannel is the Sentinel event published after a failover.
const switchMasterChannel = "+switch-master"

// Health receives the availability of Redis as seen by the watcher.
type Health interface {
	SetRedisAvailable(ok bool)
}

// InfoReader is the part of a go-redis client the watcher needs.
type InfoReader interface {
	Info(ctx context.Context, section ...string) *redis.StringCmd
}

// Watcher reads INFO replication from the master on a timer and right
// after Sentinel announces +switch-master, and feeds new master_replid
// values to the Tracker. It only speeds up detection on connections that
// stay open: every proxy session checks its own master before a Lua
// acquire regardless (docs/contracts.md, section 4).
type Watcher struct {
	// Master is a client of the current master: redis.NewFailoverClient in
	// Sentinel mode, redis.NewClient in direct mode.
	Master InfoReader
	// Sentinel, if set, is subscribed to +switch-master.
	Sentinel *redis.SentinelClient
	Tracker  *Tracker
	Interval time.Duration
	Health   Health
	Logger   *slog.Logger
}

// Run polls until ctx is done.
func (w *Watcher) Run(ctx context.Context) {
	log := w.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	interval := w.Interval
	if interval <= 0 {
		interval = time.Second
	}
	wake := make(chan struct{}, 1)
	if w.Sentinel != nil {
		go w.listen(ctx, wake, log)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := w.Poll(ctx); err != nil && ctx.Err() == nil {
			log.Warn("master poll failed", slog.Any("err", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

func (w *Watcher) listen(ctx context.Context, wake chan<- struct{}, log *slog.Logger) {
	ps := w.Sentinel.Subscribe(ctx, switchMasterChannel)
	defer ps.Close()
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			log.Info("sentinel switch-master", slog.String("payload", msg.Payload))
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
}

// Poll reads INFO replication once and registers the master_replid of a
// master with the Tracker.
func (w *Watcher) Poll(ctx context.Context) error {
	info, err := w.Master.Info(ctx, "replication").Result()
	if err != nil {
		w.setHealth(false)
		return fmt.Errorf("info replication: %w", err)
	}
	w.setHealth(true)
	role, replid := ParseReplication(info)
	if role != "master" {
		// The failover client is between masters; the next poll or the
		// Sentinel event will find the new one.
		return nil
	}
	if _, err := w.Tracker.Generation(ctx, replid); err != nil {
		return err
	}
	return nil
}

func (w *Watcher) setHealth(ok bool) {
	if w.Health != nil {
		w.Health.SetRedisAvailable(ok)
	}
}

// ParseReplication extracts role and master_replid from the text of
// INFO replication.
func ParseReplication(info string) (role, replid string) {
	for line := range strings.SplitSeq(info, "\n") {
		k, v, ok := strings.Cut(strings.TrimRight(line, "\r"), ":")
		if !ok {
			continue
		}
		switch k {
		case "role":
			role = v
		case "master_replid":
			replid = v
		}
	}
	return role, replid
}
