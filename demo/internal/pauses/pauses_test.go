package pauses

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func histCount(t *testing.T, o prometheus.Observer) (uint64, float64) {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	if !ok {
		t.Fatal("not a metric")
	}
	var d dto.Metric
	if err := m.Write(&d); err != nil {
		t.Fatal(err)
	}
	return d.GetHistogram().GetSampleCount(), d.GetHistogram().GetSampleSum()
}

// Real lines as the services and the JVM write them.
const sample = `{"time":"2026-12-09T10:00:00Z","level":"INFO","msg":"starting","service":"inventory-redsync"}
{"time":"2026-12-09T10:00:01Z","level":"INFO","msg":"pause","lock_key":"lock:sku:sku-1","source":"request","planned_ms":60000,"duration_ms":60002,"interrupted":false}
{"time":"2026-12-09T10:00:01Z","level":"INFO","msg":"pause","lock_key":"lock:sku:sku-1","source":"sampled","planned_ms":120,"duration_ms":121,"interrupted":false}
{"time":"2026-12-09T10:00:02Z","level":"INFO","msg":"reserved","sku":"sku-1","qty_before":10,"fence_token":0}
{"time":"2026-12-09T10:00:02Z","level":"WARN","msg":"lock lost before release","lock_key":"lock:sku:sku-1","error":null}
{"time":"2026-12-09T10:00:03Z","level":"WARN","msg":"reservation failed","sku":"sku-1","code":"lock_timeout","error":"x"}
{"time":"2026-12-09T10:00:03Z","level":"WARN","msg":"reservation failed","sku":"sku-1","code":"write_rejected","error":"x"}
{"@timestamp":"2026-12-09T10:00:04Z","level":"INFO","message":"pause","lock_key":"lock:account:42","source":"request","planned_ms":"45000","duration_ms":"45001"}
{"@timestamp":"2026-12-09T10:00:05Z","level":"INFO","message":"debited","account":42}
{"@timestamp":"2026-12-09T10:00:05Z","level":"WARN","message":"debit failed","account":42,"code":"something_new"}
{"msg":"pause","duration_ms":"oops"}
{"msg":"pause","duration_ms":-5}
{not json
Picked up JAVA_TOOL_OPTIONS: -Xlog:gc,safepoint:stdout
[0.567s][info][gc] GC(0) Pause Young (Allocation Failure) 4M->1M(15M) 3.210ms
[2.345s][info][gc] GC(5) Pause Young (Normal) (G1 Evacuation Pause) 24M->5M(256M) 4.5ms
[9.000s][info][gc] GC(9) Pause Full (System.gc()) 30M->10M(256M) 120.000ms
[9.100s][info][gc] GC(10) Pause Weird 1M->1M(2M) 1.000ms
[9.200s][info][gc      ] GC(11) Concurrent Mark Cycle 12.000ms
[3.456s][info][safepoint] Safepoint "G1CollectForAllocation", Time since last: 1000614 ns, Reaching safepoint: 213291 ns, Cleanup: 1000 ns, At safepoint: 1835541 ns, Total: 2048832 ns
[3.500s][info][safepoint   ] Safepoint "Cleanup", Time since last: 1 ns, Reaching safepoint: 1000 ns, At safepoint: 2000 ns, Total: 3000 ns
[4.000s][info][gc,heap] GC(12) Eden regions: 1->0(10)
`

func TestCopyPassesThroughAndParses(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	var out bytes.Buffer
	in := sample + "trailing line without newline"
	if err := Copy(&out, strings.NewReader(in), m); err != nil {
		t.Fatal(err)
	}
	if out.String() != in {
		t.Fatal("output differs from input")
	}

	if n, sum := histCount(t, m.PauseInjected.WithLabelValues("request")); n != 2 || sum < 105 || sum > 105.01 {
		t.Errorf("request pauses: %d, sum %v", n, sum)
	}
	if n, _ := histCount(t, m.PauseInjected.WithLabelValues("sampled")); n != 1 {
		t.Errorf("sampled pauses: %d", n)
	}
	for result, want := range map[string]float64{"ok": 2, "lock_timeout": 1, "write_rejected": 1, "other": 1} {
		if got := testutil.ToFloat64(m.Operations.WithLabelValues(result)); got != want {
			t.Errorf("operations{result=%q} = %v, want %v", result, got, want)
		}
	}
	if got := testutil.ToFloat64(m.LockLost); got != 1 {
		t.Errorf("lock lost %v", got)
	}
	if n, sum := histCount(t, m.JVMGCPause.WithLabelValues("young")); n != 2 || sum < 0.0077 || sum > 0.0078 {
		t.Errorf("young GC: %d, sum %v", n, sum)
	}
	if n, _ := histCount(t, m.JVMGCPause.WithLabelValues("full")); n != 1 {
		t.Errorf("full GC: %d", n)
	}
	if n, _ := histCount(t, m.JVMGCPause.WithLabelValues("other")); n != 1 {
		t.Errorf("other GC: %d", n)
	}
	if n, sum := histCount(t, m.JVMSafepoint); n != 2 || sum < 0.00205 || sum > 0.00206 {
		t.Errorf("safepoints: %d, sum %v", n, sum)
	}
	if n, _ := histCount(t, m.JVMTTSP); n != 2 {
		t.Errorf("time to safepoint: %d", n)
	}
}

func TestCopySkipsOverlongLines(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	long := `{"msg":"reserved","pad":"` + strings.Repeat("x", 2*maxLine) + `"}` + "\n"
	in := long + `{"msg":"reserved"}` + "\n"
	var out bytes.Buffer
	if err := Copy(&out, strings.NewReader(in), m); err != nil {
		t.Fatal(err)
	}
	if out.String() != in {
		t.Fatal("output differs from input")
	}
	if got := testutil.ToFloat64(m.Operations.WithLabelValues("ok")); got != 1 {
		t.Fatalf("parsed %v records, want only the short one", got)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestCopyReportsWriteError(t *testing.T) {
	if err := Copy(failWriter{}, strings.NewReader("a\n"), NewMetrics(prometheus.NewRegistry())); err == nil {
		t.Fatal("write error swallowed")
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	var last error
	for range 50 {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return string(b)
		}
		last = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(last)
	return ""
}

func TestServeExposesGoPauses(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	ln, err := Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	reg, m := NewRegistry(true)
	m.Line([]byte(`{"msg":"reserved"}`))
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, reg) }()
	body := get(t, "http://"+ln.Addr().String()+"/metrics")
	for _, want := range []string{"go_sched_pauses_total_gc_seconds_bucket", `demo_operations_total{result="ok"} 1`} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(t.Context(), "bad address"); err == nil {
		t.Fatal("bad address accepted")
	}
}

// TestHelperChild is the child process of the Wrap tests.
func TestHelperChild(t *testing.T) {
	if os.Getenv("PAUSES_HELPER") != "1" {
		t.Skip("helper process")
	}
	_, _ = os.Stdout.WriteString(`{"message":"debited"}` + "\n")
	_, _ = os.Stderr.WriteString("[1.0s][info][gc] GC(1) Pause Young (Normal) 1M->0M(2M) 2.000ms\n")
	os.Exit(3)
}

func TestWrapCopiesChildOutputAndExitCode(t *testing.T) {
	t.Setenv("PAUSES_HELPER", "1")
	var out, errOut bytes.Buffer
	code, err := Wrap(t.Context(), "127.0.0.1:0",
		[]string{os.Args[0], "-test.run=^TestHelperChild$"}, &out, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if code != 3 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(out.String(), `"debited"`) || !strings.Contains(errOut.String(), "Pause Young") {
		t.Fatalf("stdout %q stderr %q", out.String(), errOut.String())
	}
	if _, err := Wrap(t.Context(), "127.0.0.1:0", nil, &out, &errOut); err == nil {
		t.Fatal("empty command accepted")
	}
	if code, err := Wrap(t.Context(), "127.0.0.1:0", []string{filepath.Join(t.TempDir(), "missing")}, &out, &errOut); err == nil || code == 0 {
		t.Fatal("missing command started")
	}
}

func TestInstallBinary(t *testing.T) {
	dir := t.TempDir()
	dst, err := InstallBinary(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("mode %v is not executable", st.Mode())
	}
	if _, err := InstallBinary(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("installed into a missing directory")
	}
}

func TestInstallFromEnvReplacesStderr(t *testing.T) {
	if os.Getenv("PAUSES_INSTALL_HELPER") == "1" {
		t.Setenv(EnvAddr, os.Getenv("PAUSES_INSTALL_ADDR"))
		InstallFromEnv()
		_, _ = os.Stderr.WriteString(`{"msg":"reserved"}` + "\n")
		time.Sleep(100 * time.Millisecond)
		return
	}
	// Replacing os.Stderr affects the whole process, so it runs in a child.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInstallFromEnvReplacesStderr$")
	cmd.Env = append(os.Environ(), "PAUSES_INSTALL_HELPER=1", "PAUSES_INSTALL_ADDR=127.0.0.1:0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), `{"msg":"reserved"}`) {
		t.Fatalf("log did not reach stderr: %q", stderr.String())
	}

	t.Setenv(EnvAddr, "")
	before := os.Stderr
	InstallFromEnv()
	if os.Stderr != before {
		t.Fatal("stderr replaced without the variable")
	}
}
