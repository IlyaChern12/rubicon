package outbox

import (
	"context"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

// Exporter metrics beyond rubicon_outbox_lag_seconds. They are not in
// internal/contracts yet; the names follow its rules: rubicon_ prefix and
// only fixed label values.
const (
	MetricBatchEvents   = "rubicon_outbox_batch_events"
	MetricExportedTotal = "rubicon_outbox_exported_total"
	MetricS3ErrorsTotal = "rubicon_outbox_s3_errors_total"

	// LabelKind is the label of MetricExportedTotal.
	LabelKind        = "kind"
	KindEvents       = "events"
	KindBeforeImages = "before_images"

	labelS3Op = "op"
	s3OpPut   = "put"
	s3OpGet   = "get"
)

// Metrics are the exporter collectors. A nil *Metrics records nothing.
type Metrics struct {
	Lag         prometheus.Gauge
	BatchEvents prometheus.Histogram
	Exported    *prometheus.CounterVec
	S3Errors    *prometheus.CounterVec
}

// NewMetrics creates the collectors and registers them in reg.
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	var lagHelp string
	for _, d := range contracts.MetricDescs() {
		if d.Name == contracts.MetricOutboxLagSeconds {
			lagHelp = d.Help
		}
	}
	m := &Metrics{
		Lag: prometheus.NewGauge(prometheus.GaugeOpts{Name: contracts.MetricOutboxLagSeconds, Help: lagHelp}),
		BatchEvents: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    MetricBatchEvents,
			Help:    "Events in one exported batch object.",
			Buckets: prometheus.ExponentialBuckets(1, 4, 8),
		}),
		Exported: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricExportedTotal,
			Help: "Outbox rows exported to S3, by kind.",
		}, []string{LabelKind}),
		S3Errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricS3ErrorsTotal,
			Help: "Failed S3 requests of the exporter, by operation.",
		}, []string{labelS3Op}),
	}
	for _, c := range []prometheus.Collector{m.Lag, m.BatchEvents, m.Exported, m.S3Errors} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("outbox: register metric: %w", err)
		}
	}
	for _, k := range []string{KindEvents, KindBeforeImages} {
		m.Exported.WithLabelValues(k)
	}
	for _, op := range []string{s3OpPut, s3OpGet} {
		m.S3Errors.WithLabelValues(op)
	}
	return m, nil
}

func (m *Metrics) setLag(seconds float64) {
	if m != nil {
		m.Lag.Set(seconds)
	}
}

func (m *Metrics) batch(n int) {
	if m != nil {
		m.BatchEvents.Observe(float64(n))
		m.Exported.WithLabelValues(KindEvents).Add(float64(n))
	}
}

// ExportedImages counts before-images moved to S3.
func (m *Metrics) ExportedImages(n int) {
	if m != nil && n > 0 {
		m.Exported.WithLabelValues(KindBeforeImages).Add(float64(n))
	}
}

func (m *Metrics) s3Error(op string) {
	if m != nil {
		m.S3Errors.WithLabelValues(op).Inc()
	}
}

// InstrumentStore counts failed requests of st in m.
func InstrumentStore(st s3store.ObjectStore, m *Metrics) s3store.ObjectStore {
	return instrumented{st: st, m: m}
}

type instrumented struct {
	st s3store.ObjectStore
	m  *Metrics
}

func (i instrumented) PutIfAbsent(ctx context.Context, key string, body []byte, contentType string) (bool, error) {
	created, err := i.st.PutIfAbsent(ctx, key, body, contentType)
	if err != nil {
		i.m.s3Error(s3OpPut)
	}
	return created, err
}

func (i instrumented) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := i.st.Get(ctx, key)
	if err != nil {
		i.m.s3Error(s3OpGet)
	}
	return b, err
}
