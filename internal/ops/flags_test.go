package ops

import (
	"bytes"
	"context"
	"flag"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFlagsRegister(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want Flags
	}{
		{"defaults", nil, Flags{OpsAddr: ":9091", LogLevel: slog.LevelInfo, ShutdownTimeout: 30 * time.Second}},
		{
			"all set",
			[]string{"--ops-addr", "127.0.0.1:1", "--log-level", "debug", "--log-text", "--drain-delay", "2s", "--shutdown-timeout", "5s", "--healthcheck", "--version"},
			Flags{OpsAddr: "127.0.0.1:1", LogLevel: slog.LevelDebug, LogText: true, DrainDelay: 2 * time.Second, ShutdownTimeout: 5 * time.Second, Healthcheck: true, Version: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			var f Flags
			f.Register(fs, ":9091")
			if err := fs.Parse(tt.args); err != nil {
				t.Fatal(err)
			}
			if f != tt.want {
				t.Fatalf("flags = %+v, want %+v", f, tt.want)
			}
		})
	}
}

func TestFlagsValidate(t *testing.T) {
	tests := []struct {
		name    string
		f       Flags
		wantErr string
	}{
		{"ok", Flags{ShutdownTimeout: time.Second}, ""},
		{"zero shutdown", Flags{}, "-shutdown-timeout"},
		{"negative drain", Flags{ShutdownTimeout: time.Second, DrainDelay: -time.Second}, "-drain-delay"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.f.Validate()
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

func TestRunProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	tests := []struct {
		name     string
		addr     string
		wantCode int
	}{
		{"healthy", addr, 0},
		{"refused", "127.0.0.1:1", 1},
		{"bad addr", "nowhere", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := RunProbe(context.Background(), tt.addr, &stderr); code != tt.wantCode {
				t.Fatalf("code = %d, want %d; stderr: %s", code, tt.wantCode, stderr.String())
			}
			if tt.wantCode != 0 && stderr.Len() == 0 {
				t.Fatal("failure must be reported on stderr")
			}
		})
	}
}
