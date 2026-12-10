package redisproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// SentinelDialer asks Sentinel for the current master on every dial, so
// that a session opened after a failover goes to the new master. It tries
// the Sentinels in order and uses the first answer.
type SentinelDialer struct {
	Sentinels  []string
	MasterName string
	// Username and Password authenticate against Sentinel itself.
	Username string
	Password string
	Timeout  time.Duration
	// AddrMap rewrites the address Sentinel announces before dialing; it is
	// needed when the gateway reaches Redis through NAT, as with Docker on
	// a developer machine. Nil keeps the address.
	AddrMap func(addr string) string

	once    sync.Once
	clients []*redis.SentinelClient
}

func (d *SentinelDialer) init() {
	d.once.Do(func() {
		for _, addr := range d.Sentinels {
			d.clients = append(d.clients, redis.NewSentinelClient(&redis.Options{
				Addr:        addr,
				Username:    d.Username,
				Password:    d.Password,
				DialTimeout: d.Timeout,
				MaxRetries:  -1,
			}))
		}
	})
}

// MasterAddr returns the master address as announced by Sentinel, after
// AddrMap.
func (d *SentinelDialer) MasterAddr(ctx context.Context) (string, error) {
	d.init()
	errs := make([]error, 0, len(d.clients))
	for _, c := range d.clients {
		hp, err := c.GetMasterAddrByName(ctx, d.MasterName).Result()
		if err != nil || len(hp) != 2 {
			errs = append(errs, fmt.Errorf("sentinel %s: %w", c.String(), err))
			continue
		}
		addr := net.JoinHostPort(hp[0], hp[1])
		if d.AddrMap != nil {
			addr = d.AddrMap(addr)
		}
		return addr, nil
	}
	if len(errs) == 0 {
		return "", errors.New("redisproxy: no sentinels configured")
	}
	return "", fmt.Errorf("redisproxy: master %q not found: %w", d.MasterName, errors.Join(errs...))
}

// DialMaster implements Dialer.
func (d *SentinelDialer) DialMaster(ctx context.Context) (net.Conn, error) {
	addr, err := d.MasterAddr(ctx)
	if err != nil {
		return nil, err
	}
	nd := net.Dialer{Timeout: d.Timeout}
	conn, err := nd.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial master %s: %w", addr, err)
	}
	return conn, nil
}

// Close releases the Sentinel clients.
func (d *SentinelDialer) Close() error {
	errs := make([]error, 0, len(d.clients))
	for _, c := range d.clients {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}
