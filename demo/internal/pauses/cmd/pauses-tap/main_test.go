package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"install", []string{"-install", dir}, 0},
		{"install into missing dir", []string{"-install", filepath.Join(dir, "nope")}, 1},
		{"bad flag", []string{"-nope"}, 2},
		{"no command", []string{"-addr", "127.0.0.1:0"}, 2},
		{"child exit code", []string{"-addr", "127.0.0.1:0", "--", "/bin/sh", "-c", "exit 4"}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := run(tt.args); got != tt.want {
				t.Fatalf("run(%v) = %d, want %d", tt.args, got, tt.want)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.Base(os.Args[0]))); err != nil {
		t.Fatalf("binary not installed: %v", err)
	}
	t.Setenv("PAUSES_METRICS_ADDR", "127.0.0.1:0")
	if envOr("PAUSES_METRICS_ADDR", ":9101") != "127.0.0.1:0" || envOr("PAUSES_UNSET_FOR_TEST", "x") != "x" {
		t.Fatal("envOr")
	}
}
