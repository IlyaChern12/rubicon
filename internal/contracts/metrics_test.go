package contracts

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestNewMetricsRegistersAll(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	// Vectors are exported only after a child exists.
	m.RedisCommands.WithLabelValues("SET", ResultOK).Inc()
	m.LockOps.WithLabelValues(LibRedsync, OpAcquire, ResultOK).Inc()
	m.PGTxn.WithLabelValues(ResultOK).Inc()
	m.FenceViolations.WithLabelValues(string(ModeProtect), ReasonStaleEpoch).Inc()
	m.AddedLatency.WithLabelValues(ProtocolRedis).Observe(0.0004)
	m.LockHold.WithLabelValues("lock:account:{id}").Observe(0.2)
	m.Generation.Set(3)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := make(map[string]bool)
	for _, f := range families {
		got[f.GetName()] = true
	}
	for _, d := range MetricDescs() {
		if !got[d.Name] {
			t.Errorf("metric %s not registered", d.Name)
		}
		if !strings.HasPrefix(d.Name, "rubicon_") {
			t.Errorf("metric %s has no rubicon_ prefix", d.Name)
		}
		if d.Help == "" {
			t.Errorf("metric %s has no help", d.Name)
		}
	}
	if v := testutil.ToFloat64(m.Generation); v != 3 {
		t.Fatalf("generation = %v", v)
	}
}

func TestNewMetricsDuplicate(t *testing.T) {
	reg := prometheus.NewRegistry()
	if _, err := NewMetrics(reg); err != nil {
		t.Fatal(err)
	}
	if _, err := NewMetrics(reg); err == nil {
		t.Fatal("second registration must fail")
	}
}

func TestMetricLabelsLowCardinality(t *testing.T) {
	forbidden := []string{"key", "lock_key", "client", "client_id", "token"}
	for _, d := range MetricDescs() {
		for _, l := range d.Labels {
			for _, f := range forbidden {
				if l == f {
					t.Errorf("metric %s uses high-cardinality label %s", d.Name, l)
				}
			}
		}
	}
}
