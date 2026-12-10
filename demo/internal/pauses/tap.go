// Package pauses turns what a demo service already writes to its log into
// Prometheus metrics: the injected pauses, the outcome of every operation,
// locks lost before release and, for the JVM, GC and safepoint pauses from
// unified logging. Together with the Go runtime pause histogram this is
// the process pause telemetry of the stand; the services themselves are not
// changed (see README).
package pauses

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metric names. They carry the demo_ prefix: the rubicon_ names are
// reserved for the gateway.
const (
	MetricPauseInjected = "demo_pause_injected_seconds"
	MetricOperations    = "demo_operations_total"
	MetricLockLost      = "demo_lock_lost_total"
	MetricJVMGCPause    = "demo_jvm_gc_pause_seconds"
	MetricJVMSafepoint  = "demo_jvm_safepoint_seconds"
	MetricJVMTTSP       = "demo_jvm_time_to_safepoint_seconds"
)

// Outcomes of an operation. The failure codes are those the services
// return in HTTP responses; anything else is counted as "other" so a log
// line cannot grow the label set.
var knownResults = map[string]bool{
	"ok": true, "lock_timeout": true, "write_rejected": true, "stale_token": true,
	"out_of_stock": true, "insufficient_funds": true, "unknown_sku": true,
	"unknown_account": true, "internal": true,
}

// GC pause kinds of the JVM log, the second word after "Pause".
var knownGCKinds = map[string]bool{
	"young": true, "full": true, "remark": true, "cleanup": true, "mixed": true,
	"init": true, "final": true,
}

var (
	// [1.234s][info][gc] GC(5) Pause Young (Normal) (G1 Evacuation Pause) 24M->5M(256M) 3.456ms
	gcPause = regexp.MustCompile(`\[gc\s*\]\s+GC\(\d+\) Pause (\w+).* ([0-9.]+)ms\s*$`)
	// [3.456s][info][safepoint] Safepoint "G1CollectForAllocation", ..., Reaching safepoint: 12345 ns, ..., Total: 2358701 ns
	safepointReach = regexp.MustCompile(`\[safepoint\s*\].*Reaching safepoint: (\d+) ns`)
	safepointTotal = regexp.MustCompile(`\[safepoint\s*\].*Total: (\d+) ns`)
)

// Metrics are the collectors fed by a Tap.
type Metrics struct {
	PauseInjected *prometheus.HistogramVec
	Operations    *prometheus.CounterVec
	LockLost      prometheus.Counter
	JVMGCPause    *prometheus.HistogramVec
	JVMSafepoint  prometheus.Histogram
	JVMTTSP       prometheus.Histogram
}

// NewMetrics creates the collectors and registers them in reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		PauseInjected: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    MetricPauseInjected,
			Help:    "Actual duration of pauses injected between read and write.",
			Buckets: prometheus.ExponentialBuckets(0.01, 2, 16),
		}, []string{"source"}),
		Operations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: MetricOperations,
			Help: "Operations under the lock by outcome; lock_timeout is a lost lock conflict.",
		}, []string{"result"}),
		LockLost: prometheus.NewCounter(prometheus.CounterOpts{
			Name: MetricLockLost,
			Help: "Operations whose lock had expired by the time of release.",
		}),
		JVMGCPause: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    MetricJVMGCPause,
			Help:    "Stop-the-world GC pauses from the JVM unified log.",
			Buckets: prometheus.ExponentialBuckets(0.0001, 2, 16),
		}, []string{"kind"}),
		JVMSafepoint: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    MetricJVMSafepoint,
			Help:    "Total time application threads were stopped at a safepoint.",
			Buckets: prometheus.ExponentialBuckets(0.00001, 2, 20),
		}),
		JVMTTSP: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    MetricJVMTTSP,
			Help:    "Time to reach a safepoint.",
			Buckets: prometheus.ExponentialBuckets(0.00001, 2, 20),
		}),
	}
	reg.MustRegister(m.PauseInjected, m.Operations, m.LockLost, m.JVMGCPause, m.JVMSafepoint, m.JVMTTSP)
	return m
}

// record is the subset of a JSON log line the tap reads. Go services log
// with slog ("msg"), the Java service with the logstash encoder ("message").
type record struct {
	Msg        string          `json:"msg"`
	Message    string          `json:"message"`
	Source     string          `json:"source"`
	DurationMS json.RawMessage `json:"duration_ms"`
	Code       string          `json:"code"`
}

// Line feeds one log line to the metrics. Lines that are neither a known
// JSON record nor a JVM unified log line are ignored.
func (m *Metrics) Line(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if line[0] == '{' {
		m.jsonLine(line)
		return
	}
	if line[0] == '[' {
		m.jvmLine(string(line))
	}
}

func (m *Metrics) jsonLine(line []byte) {
	var r record
	if json.Unmarshal(line, &r) != nil {
		return
	}
	msg := r.Msg
	if msg == "" {
		msg = r.Message
	}
	switch msg {
	case "pause":
		ms, err := strconv.ParseFloat(strings.Trim(string(r.DurationMS), `"`), 64)
		if err != nil || ms < 0 {
			return
		}
		src := r.Source
		if src != "request" {
			src = "sampled"
		}
		m.PauseInjected.WithLabelValues(src).Observe(ms / 1000)
	case "reserved", "debited":
		m.Operations.WithLabelValues("ok").Inc()
	case "reservation failed", "debit failed":
		code := r.Code
		if !knownResults[code] {
			code = "other"
		}
		m.Operations.WithLabelValues(code).Inc()
	case "lock lost before release":
		m.LockLost.Inc()
	}
}

func (m *Metrics) jvmLine(line string) {
	if g := gcPause.FindStringSubmatch(line); g != nil {
		ms, err := strconv.ParseFloat(g[2], 64)
		if err != nil {
			return
		}
		kind := strings.ToLower(g[1])
		if !knownGCKinds[kind] {
			kind = "other"
		}
		m.JVMGCPause.WithLabelValues(kind).Observe(ms / 1000)
		return
	}
	if s := safepointTotal.FindStringSubmatch(line); s != nil {
		if ns, err := strconv.ParseInt(s[1], 10, 64); err == nil {
			m.JVMSafepoint.Observe(time.Duration(ns).Seconds())
		}
		if r := safepointReach.FindStringSubmatch(line); r != nil {
			if ns, err := strconv.ParseInt(r[1], 10, 64); err == nil {
				m.JVMTTSP.Observe(time.Duration(ns).Seconds())
			}
		}
	}
}

// maxLine bounds a single log line; longer lines are passed through but
// not parsed.
const maxLine = 64 << 10

// Copy writes everything from r to w unchanged and feeds every line to m.
// It returns when r is exhausted or w fails. Output is never held back for
// parsing: a line reaches w before it is inspected.
func Copy(w io.Writer, r io.Reader, m *Metrics) error {
	br := bufio.NewReaderSize(r, maxLine)
	var long bool
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			if _, werr := w.Write(chunk); werr != nil {
				return werr
			}
			complete := chunk[len(chunk)-1] == '\n'
			if !long && complete {
				m.Line(chunk)
			}
			long = !complete
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
}
