package redisproxy

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/lockproto"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

// cmdNames is the fixed list of values of the cmd label; every other
// command is counted as contracts.CmdOther. The list covers what redsync,
// Redisson and the demo services send.
var cmdNames = []string{
	"GET", "SET", "DEL", "EXISTS", "EXPIRE", "PEXPIRE", "TTL", "PTTL", "INCR", "DECR", "MGET", "MSET",
	"HGET", "HSET", "HDEL", "HEXISTS", "HINCRBY", "HGETALL",
	"EVAL", "EVALSHA", "SCRIPT",
	"PUBLISH", "SUBSCRIBE", "PSUBSCRIBE", "SSUBSCRIBE", "UNSUBSCRIBE", "PUNSUBSCRIBE",
	"MULTI", "EXEC", "DISCARD", "WATCH", "UNWATCH",
	"PING", "AUTH", "HELLO", "CLIENT", "INFO", "SELECT", "QUIT", "RESET", "MONITOR",
}

// cmdIndex returns the position of the command in cmdNames, or
// len(cmdNames) for other.
func cmdIndex(name []byte) int {
	for i, n := range cmdNames {
		if resp.EqualFold(name, n) {
			return i
		}
	}
	return len(cmdNames)
}

const (
	resOK = iota
	resError
	resRejected
	numResults
)

var resultLabels = [numResults]string{contracts.ResultOK, contracts.ResultError, contracts.ResultRejected}

// metrics caches the label children so the hot path does not hash labels.
// All methods are no-ops when the gateway runs without metrics.
type metrics struct {
	m        *contracts.Metrics
	commands [][numResults]prometheus.Counter
	latency  prometheus.Observer
}

func newMetrics(m *contracts.Metrics) *metrics {
	if m == nil {
		return &metrics{}
	}
	out := &metrics{m: m, latency: m.AddedLatency.WithLabelValues(contracts.ProtocolRedis)}
	out.commands = make([][numResults]prometheus.Counter, len(cmdNames)+1)
	for i := range out.commands {
		name := contracts.CmdOther
		if i < len(cmdNames) {
			name = cmdNames[i]
		}
		for r := range numResults {
			out.commands[i][r] = m.RedisCommands.WithLabelValues(name, resultLabels[r])
		}
	}
	return out
}

func (m *metrics) command(idx, result int) {
	if m.m != nil {
		m.commands[idx][result].Inc()
	}
}

func (m *metrics) lockOp(lib string, kind lockproto.Kind, result string) {
	if m.m == nil {
		return
	}
	op := kind.String()
	if kind == lockproto.ExtendOrAcquire {
		op = contracts.OpExtend
	}
	m.m.LockOps.WithLabelValues(lib, op, result).Inc()
}

func (m *metrics) addedLatency(d time.Duration) {
	if m.m != nil {
		m.latency.Observe(d.Seconds())
	}
}
