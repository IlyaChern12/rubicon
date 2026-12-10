package pgproxy

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func TestViolationSeriesStartAtZero(t *testing.T) {
	m, err := contracts.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	r := NewViolationRecorder(RecorderOptions{Metrics: m})
	defer r.Close()
	// Both modes, every known reason and "unknown".
	if got, want := testutil.CollectAndCount(m.FenceViolations), 2*(len(knownReasons)+1); got != want {
		t.Fatalf("%d series before the first violation, want %d", got, want)
	}
}
