package contracts

import (
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
)

// Metric names. Labels are limited to low-cardinality values: lock keys and
// client identifiers must never be used as label values.
const (
	MetricRedisCommandsTotal   = "rubicon_redis_commands_total" //nolint:gosec // G101 false positive on a metric name
	MetricLockOpsTotal         = "rubicon_lock_ops_total"
	MetricPGTxnTotal           = "rubicon_pg_txn_total"
	MetricFenceViolationsTotal = "rubicon_fence_violations_total"
	MetricProxyAddedLatency    = "rubicon_proxy_added_latency_seconds"
	MetricGeneration           = "rubicon_generation"
	MetricFailClosed           = "rubicon_fail_closed"
	MetricLockHoldSeconds      = "rubicon_lock_hold_seconds"
	MetricOutboxLagSeconds     = "rubicon_outbox_lag_seconds"
	MetricConfigVersion        = "rubicon_config_version"
)

// Label names.
const (
	LabelCmd      = "cmd"
	LabelResult   = "result"
	LabelLib      = "lib"
	LabelOp       = "op"
	LabelMode     = "mode"
	LabelReason   = "reason"
	LabelProtocol = "protocol"
	LabelPattern  = "pattern"
)

// Common label values.
const (
	// CmdOther replaces command names outside the gateway's fixed list, so
	// clients cannot grow the cmd label.
	CmdOther = "other"

	ResultOK       = "ok"
	ResultFail     = "fail"
	ResultError    = "error"
	ResultRejected = "rejected"

	LibRedsync  = "redsync"
	LibRedisson = "redisson"
	LibUnknown  = "unknown"

	OpAcquire = "acquire"
	OpExtend  = "extend"
	OpRelease = "release"

	ProtocolRedis    = "redis"
	ProtocolPostgres = "postgres"
)

// MetricDesc documents one metric.
type MetricDesc struct {
	Name   string
	Help   string
	Labels []string
}

// MetricDescs returns the descriptions of all Rubicon metrics.
func MetricDescs() []MetricDesc {
	return []MetricDesc{
		{MetricRedisCommandsTotal, "Redis commands proxied by the gateway.", []string{LabelCmd, LabelResult}},
		{MetricLockOpsTotal, "Recognized lock operations by client library.", []string{LabelLib, LabelOp, LabelResult}},
		{MetricPGTxnTotal, "PostgreSQL transactions passed through the gateway.", []string{LabelResult}},
		{MetricFenceViolationsTotal, "Fencing violations detected by fence.enter and triggers.", []string{LabelMode, LabelReason}},
		{MetricProxyAddedLatency, "Latency added by the gateway to a request.", []string{LabelProtocol}},
		{MetricGeneration, "Current epoch generation seen by the gateway.", nil},
		{MetricFailClosed, "1 while the gateway refuses writes because Redis is unavailable.", nil},
		{MetricLockHoldSeconds, "Observed lock hold time by mapping pattern.", []string{LabelPattern}},
		{MetricOutboxLagSeconds, "Age of the oldest event not yet exported from the outbox.", nil},
		{MetricConfigVersion, "Version of the applied mapping configuration.", nil},
	}
}

// LatencyBuckets are the histogram buckets of the added latency, in seconds.
// They are dense below 5 ms because NFR-03 limits p99 to 5 ms.
func LatencyBuckets() []float64 {
	return []float64{0.0001, 0.00025, 0.0005, 0.001, 0.002, 0.003, 0.005, 0.01, 0.025, 0.05, 0.1}
}

// HoldBuckets are the histogram buckets of lock hold times, in seconds.
func HoldBuckets() []float64 {
	return prometheus.ExponentialBuckets(0.001, 2, 18)
}

// Metrics holds the collectors of all Rubicon metrics.
type Metrics struct {
	RedisCommands   *prometheus.CounterVec
	LockOps         *prometheus.CounterVec
	PGTxn           *prometheus.CounterVec
	FenceViolations *prometheus.CounterVec
	AddedLatency    *prometheus.HistogramVec
	Generation      prometheus.Gauge
	FailClosed      prometheus.Gauge
	LockHold        *prometheus.HistogramVec
	OutboxLag       prometheus.Gauge
	ConfigVersion   prometheus.Gauge
}

// NewMetrics creates all collectors and registers them in reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	help := make(map[string]MetricDesc, len(MetricDescs()))
	for _, d := range MetricDescs() {
		help[d.Name] = d
	}
	counter := func(name string) *prometheus.CounterVec {
		d := help[name]
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: d.Name, Help: d.Help}, d.Labels)
	}
	gauge := func(name string) prometheus.Gauge {
		d := help[name]
		return prometheus.NewGauge(prometheus.GaugeOpts{Name: d.Name, Help: d.Help})
	}
	histogram := func(name string, buckets []float64) *prometheus.HistogramVec {
		d := help[name]
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: d.Name, Help: d.Help, Buckets: buckets}, d.Labels)
	}

	m := &Metrics{
		RedisCommands:   counter(MetricRedisCommandsTotal),
		LockOps:         counter(MetricLockOpsTotal),
		PGTxn:           counter(MetricPGTxnTotal),
		FenceViolations: counter(MetricFenceViolationsTotal),
		AddedLatency:    histogram(MetricProxyAddedLatency, LatencyBuckets()),
		Generation:      gauge(MetricGeneration),
		FailClosed:      gauge(MetricFailClosed),
		LockHold:        histogram(MetricLockHoldSeconds, HoldBuckets()),
		OutboxLag:       gauge(MetricOutboxLagSeconds),
		ConfigVersion:   gauge(MetricConfigVersion),
	}
	for _, c := range []prometheus.Collector{
		m.RedisCommands, m.LockOps, m.PGTxn, m.FenceViolations, m.AddedLatency,
		m.Generation, m.FailClosed, m.LockHold, m.OutboxLag, m.ConfigVersion,
	} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("register metric: %w", err)
		}
	}
	return m, nil
}
