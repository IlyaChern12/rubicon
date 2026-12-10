package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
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

func environ(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// credentials is the smallest gateway environment: one service role.
var credentials = map[string]string{
	"RUBICON_POSTGRES_CLIENT_PASSWORD_APP_BILLING":  "client",
	"RUBICON_POSTGRES_BACKEND_PASSWORD_APP_BILLING": "backend",
}

func call(ctx context.Context, args []string, stdin string, env map[string]string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(ctx, args, strings.NewReader(stdin), &out, &errb, environ(env), lookupMap(env))
	return code, out.String(), errb.String()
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
		{"no credentials", []string{"--config", "CONFIG"}, nil, 1, "", "no client credentials"},
		{"empty scram password", []string{"--scram-verifier"}, nil, 1, "", "empty password"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := slices.Clone(tt.args)
			for i, a := range args {
				if a == "CONFIG" {
					args[i] = writeConfig(t, testConfig)
				}
			}
			code, stdout, stderr := call(context.Background(), args, "", tt.env)
			if code != tt.wantCode {
				t.Fatalf("code = %d, want %d; stderr: %s", code, tt.wantCode, stderr)
			}
			if !strings.Contains(stdout, tt.wantOut) {
				t.Fatalf("stdout %q does not contain %q", stdout, tt.wantOut)
			}
			if !strings.Contains(stderr, tt.wantErr) {
				t.Fatalf("stderr %q does not contain %q", stderr, tt.wantErr)
			}
		})
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rubicon.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScramVerifier(t *testing.T) {
	code, stdout, stderr := call(context.Background(), []string{"--scram-verifier"}, "secret\n", nil)
	if code != 0 || !strings.HasPrefix(stdout, "SCRAM-SHA-256$4096:") {
		t.Fatalf("code %d stdout %q stderr %q", code, stdout, stderr)
	}
	if strings.Contains(stdout, "secret") {
		t.Fatal("verifier must not contain the password")
	}
}

// TestRunStartsAndStops: the storages in the config do not exist, so the
// gateway waits for them with only the ops endpoint open and still stops
// cleanly on cancel.
func TestRunStartsAndStops(t *testing.T) {
	path := writeConfig(t, testConfig)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct {
		code   int
		stderr string
	}, 1)
	go func() {
		code, _, stderr := call(ctx, []string{"--config", path}, "", credentials)
		done <- struct {
			code   int
			stderr string
		}{code, stderr}
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case r := <-done:
		if r.code != 0 {
			t.Fatalf("code = %d: %s", r.code, r.stderr)
		}
		for _, want := range []string{`"msg":"starting"`, `"gateway_id":"gw-test"`, `"msg":"stopped"`} {
			if !strings.Contains(r.stderr, want) {
				t.Errorf("log lacks %s: %s", want, r.stderr)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop")
	}
}

func TestRunOpsListenFails(t *testing.T) {
	path := writeConfig(t, strings.Replace(testConfig, `"127.0.0.1:0"`, `"256.0.0.1:1"`, 1))
	if code, _, stderr := call(context.Background(), []string{"--config", path}, "", credentials); code != 1 {
		t.Fatalf("code = %d, stderr: %s", code, stderr)
	}
}
