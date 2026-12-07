package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestHandler(t *testing.T) {
	reg := NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "rubicon_test_total", Help: "test"})
	reg.MustRegister(c)
	c.Inc()
	ready := &Readiness{}
	h := NewHandler(reg, ready)

	tests := []struct {
		name     string
		method   string
		path     string
		setReady bool
		wantCode int
		wantBody string
	}{
		{"healthz", http.MethodGet, "/healthz", false, http.StatusOK, "ok"},
		{"readyz before ready", http.MethodGet, "/readyz", false, http.StatusServiceUnavailable, "not ready"},
		{"readyz after ready", http.MethodGet, "/readyz", true, http.StatusOK, "ready"},
		{"metrics", http.MethodGet, "/metrics", true, http.StatusOK, "rubicon_test_total 1"},
		{"metrics has runtime", http.MethodGet, "/metrics", true, http.StatusOK, "go_goroutines"},
		{"post not allowed", http.MethodPost, "/healthz", true, http.StatusMethodNotAllowed, ""},
		{"unknown path", http.MethodGet, "/debug/pprof/", true, http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready.Set(tt.setReady)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), tt.method, tt.path, http.NoBody))
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tt.wantCode)
			}
			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("body %q does not contain %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}

func TestServeGracefulShutdown(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := &Readiness{}
	ready.Set(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, ServerOptions{
			Logger:          discardLogger(),
			Handler:         NewHandler(NewRegistry(), ready),
			Ready:           ready,
			DrainDelay:      10 * time.Millisecond,
			ShutdownTimeout: time.Second,
		})
	}()

	url := "http://" + ln.Addr().String() + "/healthz"
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := Probe(context.Background(), url, time.Second); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	if ready.Ready() {
		t.Fatal("must not be ready after shutdown")
	}
}

func TestServeForcesCloseAfterShutdownTimeout(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	slow := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, ServerOptions{
			Logger: discardLogger(), Handler: slow, Ready: &Readiness{}, ShutdownTimeout: 50 * time.Millisecond,
		})
	}()
	go func() {
		_ = Probe(context.Background(), "http://"+ln.Addr().String()+"/", 5*time.Second)
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "shutdown") {
			t.Fatalf("Serve error = %v, want shutdown timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the shutdown timeout")
	}
}

func TestServeListenerError(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	ready := &Readiness{}
	err = Serve(context.Background(), ln, ServerOptions{
		Logger: discardLogger(), Handler: http.NotFoundHandler(), Ready: ready, ShutdownTimeout: time.Second,
	})
	if err == nil {
		t.Fatal("expected error from closed listener")
	}
	if ready.Ready() {
		t.Fatal("must not be ready after failure")
	}
}

func TestListenAndServeBadAddr(t *testing.T) {
	err := ListenAndServe(context.Background(), "not-an-addr", ServerOptions{Logger: discardLogger(), Ready: &Readiness{}})
	if err == nil || !strings.Contains(err.Error(), "listen ops") {
		t.Fatalf("error = %v", err)
	}
}

func TestHealthURL(t *testing.T) {
	tests := []struct {
		addr, want string
		wantErr    bool
	}{
		{":9090", "http://127.0.0.1:9090/healthz", false},
		{"0.0.0.0:9091", "http://127.0.0.1:9091/healthz", false},
		{"[::]:9092", "http://127.0.0.1:9092/healthz", false},
		{"10.0.0.5:9090", "http://10.0.0.5:9090/healthz", false},
		{"[::1]:9090", "http://[::1]:9090/healthz", false},
		{"9090", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			got, err := HealthURL(tt.addr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("HealthURL(%q) = %q, want %q", tt.addr, got, tt.want)
			}
		})
	}
}

func TestProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = io.WriteString(w, "ok")
			return
		case "/redirect":
			http.Redirect(w, r, "/healthz", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	tests := []struct {
		name    string
		url     string
		wantErr string
	}{
		{"healthy", srv.URL + "/healthz", ""},
		{"redirect is not healthy", srv.URL + "/redirect", "status 302"},
		{"unhealthy", srv.URL + "/other", "status 503"},
		{"bad url", "http://[::1", "probe"},
		{"refused", "http://127.0.0.1:1/healthz", "probe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Probe(context.Background(), tt.url, time.Second)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestNewLogger(t *testing.T) {
	tests := []struct {
		name   string
		text   bool
		isJSON bool
	}{
		{"json", false, true},
		{"text", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			l := NewLogger(&buf, slog.LevelInfo, tt.text)
			l.Debug("hidden")
			l.Info("shown", slog.String("k", "v"))
			out := buf.String()
			if strings.Contains(out, "hidden") {
				t.Fatal("debug record must be filtered")
			}
			if json.Valid(bytes.TrimSpace(buf.Bytes())) != tt.isJSON {
				t.Fatalf("unexpected format: %s", out)
			}
		})
	}
}
