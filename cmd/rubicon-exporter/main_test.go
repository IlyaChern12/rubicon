package main

import (
	"bytes"
	"context"
	"flag"
	"strings"
	"testing"
	"time"
)

func noEnv(string) (string, bool) { return "", false }

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

var required = []string{"--pg-dsn", "postgres://x@127.0.0.1:1/db", "--s3-endpoint", "127.0.0.1:1"}

func TestRunFlags(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{"version", []string{"--version"}, nil, 0, name + " ", ""},
		{"help", []string{"-h"}, nil, 0, "", "-pg-dsn"},
		{"unknown flag", []string{"--nope"}, nil, 2, "", "flag provided but not defined"},
		{"bad log level", []string{"--log-level", "loud"}, nil, 2, "", "log-level"},
		{"zero shutdown timeout", []string{"--shutdown-timeout", "0s"}, nil, 2, "", "-shutdown-timeout must be positive"},
		{"healthcheck fails without server", []string{"--healthcheck", "--ops-addr", "127.0.0.1:1"}, nil, 1, "", "probe"},
		{"missing dsn and endpoint", nil, nil, 2, "", "-pg-dsn is required"},
		{"bad env value", nil, map[string]string{"RUBICON_BATCH_SIZE": "many"}, 2, "", "RUBICON_BATCH_SIZE"},
		{"bad conditional", append([]string{"--s3-conditional", "maybe"}, required...), nil, 2, "", "conditional mode"},
		{"bad ops addr", append([]string{"--ops-addr", "nowhere"}, required...), nil, 1, "", "listen ops"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, &stdout, &stderr, envOf(tt.env))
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

// Without PostgreSQL and S3 the exporter keeps waiting, stays not ready and
// still stops cleanly on shutdown.
func TestRunWaitsForStoresAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var stderr bytes.Buffer
	done := make(chan int, 1)
	args := append([]string{"--ops-addr", "127.0.0.1:0", "--shutdown-timeout", "1s", "--max-backoff", "50ms"}, required...)
	go func() {
		done <- run(ctx, args, &bytes.Buffer{}, &stderr, noEnv)
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("code = %d; stderr: %s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
	log := stderr.String()
	if !strings.Contains(log, `"loop":"connect"`) || !strings.Contains(log, `"msg":"stopped"`) {
		t.Fatalf("log lacks retry or stop records: %s", log)
	}
}

func TestApplyEnv(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	var c config
	c.register(fs)
	if err := fs.Parse([]string{"--s3-bucket", "from-flag"}); err != nil {
		t.Fatal(err)
	}
	err := applyEnv(fs, envOf(map[string]string{
		"RUBICON_PG_DSN":                "postgres://env",
		"RUBICON_S3_BUCKET":             "from-env",
		"RUBICON_MAX_EVENTS_PER_SECOND": "100",
		"RUBICON_S3_SECURE":             "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.pgDSN != "postgres://env" || c.s3.Bucket != "from-flag" || c.eventsPerSecond != 100 || !c.s3.Secure {
		t.Fatalf("config %+v", c)
	}
}

func TestConfigValidate(t *testing.T) {
	base := func() config {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		var c config
		c.register(fs)
		c.pgDSN, c.s3.Endpoint = "postgres://x", "localhost:9000"
		return c
	}
	tests := []struct {
		name   string
		mutate func(*config)
		want   string
	}{
		{"ok", func(*config) {}, ""},
		{"batch", func(c *config) { c.outbox.BatchSize = 0 }, "-batch-size"},
		{"image batch", func(c *config) { c.imageBatch = 100000 }, "-image-batch-size"},
		{"interval", func(c *config) { c.pollInterval = 0 }, "-poll-interval"},
		{"rate", func(c *config) { c.eventsPerSecond = -1 }, "-max-events-per-second"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.mutate(&c)
			err := c.validate()
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}

	c := base()
	if c.loopConfig(time.Second).Limiter != nil {
		t.Fatal("no limit by default")
	}
	c.eventsPerSecond = 50
	lc := c.loopConfig(time.Second)
	if lc.Limiter == nil || lc.Limiter.Burst() != c.outbox.BatchSize || lc.StepTimeout != time.Second {
		t.Fatalf("loop config %+v", lc)
	}
}
