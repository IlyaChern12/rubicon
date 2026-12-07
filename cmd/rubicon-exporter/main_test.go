package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunFlags(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{"version", []string{"--version"}, 0, name + " ", ""},
		{"help", []string{"-h"}, 0, "", "-ops-addr"},
		{"unknown flag", []string{"--nope"}, 2, "", "flag provided but not defined"},
		{"bad log level", []string{"--log-level", "loud"}, 2, "", "log-level"},
		{"zero shutdown timeout", []string{"--shutdown-timeout", "0s"}, 2, "", "-shutdown-timeout must be positive"},
		{"healthcheck fails without server", []string{"--healthcheck", "--ops-addr", "127.0.0.1:1"}, 1, "", "probe"},
		{"bad ops addr", []string{"--ops-addr", "nowhere"}, 1, "", "listen ops"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tt.args, &stdout, &stderr)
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
	ctx, cancel := context.WithCancel(context.Background())
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"--ops-addr", "127.0.0.1:0", "--shutdown-timeout", "1s"}, &bytes.Buffer{}, &stderr)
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
	if !strings.Contains(stderr.String(), `"msg":"stopped"`) {
		t.Fatalf("log lacks stop record: %s", stderr.String())
	}
}
