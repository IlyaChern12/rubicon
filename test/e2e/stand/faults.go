package stand

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// SetToxiproxy enables or disables a Toxiproxy proxy ("redis" or
// "postgres"). Disabling closes its connections and refuses new ones.
func (s *Stand) SetToxiproxy(ctx context.Context, proxy string, enabled bool) error {
	addr, err := s.Port(ctx, "toxiproxy", 8474)
	if err != nil {
		return err
	}
	body := fmt.Sprintf(`{"enabled": %t}`, enabled)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/proxies/"+proxy, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("stand: toxiproxy: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("stand: toxiproxy: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("stand: toxiproxy %s enabled=%t: status %d", proxy, enabled, resp.StatusCode)
	}
	_, _ = fmt.Fprintf(s.log, "toxiproxy %s enabled=%t\n", proxy, enabled)
	return nil
}

// RedisMaster returns "host port" of the master as Sentinel sees it.
func (s *Stand) RedisMaster(ctx context.Context) (string, error) {
	out, err := s.Compose(ctx, "exec", "-T", "sentinel-1", "redis-cli", "-p", "26379",
		"sentinel", "get-master-addr-by-name", "mymaster")
	if err != nil {
		return "", err
	}
	return strings.Join(strings.Fields(out), " "), nil
}

// Failover runs SENTINEL FAILOVER and waits until all Sentinels agree on
// the new master.
func (s *Stand) Failover(ctx context.Context, timeout time.Duration) (before, after string, err error) {
	before, err = s.RedisMaster(ctx)
	if err != nil {
		return "", "", err
	}
	if _, err := s.Compose(ctx, "exec", "-T", "sentinel-1", "redis-cli", "-p", "26379",
		"sentinel", "failover", "mymaster"); err != nil {
		return before, "", err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		agreed := true
		for _, sn := range []string{"sentinel-1", "sentinel-2", "sentinel-3"} {
			out, err := s.Compose(ctx, "exec", "-T", sn, "redis-cli", "-p", "26379",
				"sentinel", "get-master-addr-by-name", "mymaster")
			if err != nil || strings.Join(strings.Fields(out), " ") == before {
				agreed = false
				break
			}
		}
		if agreed {
			after, err = s.RedisMaster(ctx)
			return before, after, err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return before, "", fmt.Errorf("stand: sentinels did not agree on a new master within %s", timeout)
}

// WaitReady polls a demo service until a call with key succeeds or the
// timeout passes, and returns how long that took.
func WaitReady(ctx context.Context, base, kind, key string, timeout time.Duration) (time.Duration, Call) {
	start := time.Now()
	var last Call
	for time.Since(start) < timeout {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		last = Request(cctx, base, kind, key, 0)
		cancel()
		if last.Status == http.StatusOK {
			return time.Since(start), last
		}
		time.Sleep(250 * time.Millisecond)
	}
	return time.Since(start), last
}
