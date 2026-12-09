package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

func TestRunUsageErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		dsn  string
		want string
	}{
		{name: "no command", args: nil, dsn: "postgres://x", want: "usage"},
		{name: "no dsn", args: []string{"verify"}, dsn: "", want: "DATABASE_URL"},
		{name: "unknown command", args: []string{"repair"}, dsn: "postgres://x", want: "usage"},
		{name: "bad inventory", args: []string{"reset", "-inventory", "sku"}, dsn: "postgres://x", want: "-inventory"},
		{name: "bad accounts", args: []string{"reset", "-accounts", "x=1"}, dsn: "postgres://x", want: "-accounts"},
		{name: "bad expect", args: []string{"verify", "-expect", "maybe"}, dsn: "postgres://x", want: "unknown expectation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := run(context.Background(), tt.args, tt.dsn, io.Discard, &stderr); code != 2 {
				t.Fatalf("code = %d, stderr %s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Fatalf("stderr %q does not contain %q", stderr.String(), tt.want)
			}
		})
	}
}

func TestRunConnectError(t *testing.T) {
	var stderr bytes.Buffer
	dsn := "postgres://u:p@127.0.0.1:1/demo?connect_timeout=1"
	if code := run(context.Background(), []string{"verify"}, dsn, io.Discard, &stderr); code != 1 {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(stderr.String(), "connect") {
		t.Fatalf("stderr = %s", stderr.String())
	}
}
