package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lookupMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

const testConfig = `
gateway_id: gw-test
listeners:
  ops:
    addr: "127.0.0.1:0"
upstream:
  redis:
    addrs: [sentinel:26379]
  postgres:
    addr: pgbouncer:6432
    database: app
client_identity:
  client_id: billing-0
limits:
  shutdown_timeout: 1s
`

func TestRunFlags(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{"version", []string{"--version"}, nil, 0, "rubicon ", ""},
		{"help", []string{"-h"}, nil, 0, "", "-config"},
		{"unknown flag", []string{"--nope"}, nil, 2, "", "flag provided but not defined"},
		{"healthcheck fails without server", []string{"--healthcheck", "--ops-addr", "127.0.0.1:1"}, nil, 1, "", "probe"},
		{"healthcheck addr from env", []string{"--healthcheck"}, map[string]string{"RUBICON_LISTENERS_OPS_ADDR": "127.0.0.1:1"}, 1, "", "127.0.0.1:1"},
		{"invalid config", []string{"--config", filepath.Join(t.TempDir(), "missing.yaml")}, nil, 1, "", "config: open"},
		{"config from env fails validation", nil, map[string]string{"RUBICON_CONFIG": "", "RUBICON_GATEWAY_ID": "gw"}, 1, "", "upstream.redis.addrs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, &stdout, &stderr, lookupMap(tt.env))
			if code != tt.wantCode {
				t.Fatalf("code = %d, want %d; stderr: %s", code, tt.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.wantOut) {
				t.Fatalf("stdout %q does not contain %q", stdout.String(), tt.wantOut)
			}
			if !strings.Contains(stderr.String(), tt.wantErr) {
				t.Fatalf("stderr %q does not contain %q", stderr.String(), tt.wantErr)
			}
		})
	}
}

func TestRunStartsAndStops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rubicon.yaml")
	if err := os.WriteFile(path, []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"--config", path}, &bytes.Buffer{}, &stderr, lookupMap(nil))
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("code = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
	// stderr is read only after run returned, so there is no race on the buffer.
	for _, want := range []string{`"msg":"starting"`, `"gateway_id":"gw-test"`, `"msg":"stopped"`} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("log lacks %s: %s", want, stderr.String())
		}
	}
}

func TestRunOpsListenFails(t *testing.T) {
	body := strings.Replace(testConfig, `"127.0.0.1:0"`, `"256.0.0.1:1"`, 1)
	path := filepath.Join(t.TempDir(), "rubicon.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := run(context.Background(), []string{"--config", path}, &bytes.Buffer{}, &stderr, lookupMap(nil)); code != 1 {
		t.Fatalf("code = %d, stderr: %s", code, stderr.String())
	}
}
