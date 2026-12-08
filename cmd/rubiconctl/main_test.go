package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func lookupMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{"version table", []string{"version"}, 0, "VERSION", ""},
		{"version json", []string{"version", "-o", "json"}, 0, `"go_version"`, ""},
		{"bad output", []string{"version", "--output", "yaml"}, 1, "", `unknown output format "yaml"`},
		{"extra args", []string{"version", "x"}, 1, "", "unknown command"},
		{"unknown command", []string{"frobnicate"}, 1, "", "unknown command"},
		{"help", []string{"--help"}, 0, "--admin-url", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := execute(context.Background(), tt.args, &stdout, &stderr, lookupMap(nil))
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

func TestVersionJSONIsValid(t *testing.T) {
	var stdout bytes.Buffer
	if code := execute(context.Background(), []string{"version", "-o", "json"}, &stdout, &bytes.Buffer{}, lookupMap(nil)); code != 0 {
		t.Fatalf("code = %d", code)
	}
	var v map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, stdout.String())
	}
}

func TestGlobalFlagDefaultsFromEnv(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		args         []string
		wantAdminURL string
		wantConfig   string
	}{
		{"defaults", nil, nil, defaultAdminURL, ""},
		{"env", map[string]string{envAdminURL: "https://control:8443", envConfig: "/etc/rubicon.yaml"}, nil, "https://control:8443", "/etc/rubicon.yaml"},
		{"flag wins", map[string]string{envAdminURL: "https://control:8443"}, []string{"--admin-url", "https://other:1"}, "https://other:1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRootCmd(lookupMap(tt.env))
			root.AddCommand(&cobra.Command{Use: "probe", RunE: func(*cobra.Command, []string) error { return nil }})
			got := optionsOf(t, root, append(tt.args, "probe"))
			if got.AdminURL != tt.wantAdminURL || got.ConfigPath != tt.wantConfig {
				t.Fatalf("options = %+v", got)
			}
		})
	}
}

func optionsOf(t *testing.T, root *cobra.Command, args []string) *globalOptions {
	t.Helper()
	root.SetArgs(args)
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	admin, _ := root.PersistentFlags().GetString("admin-url")
	cfg, _ := root.PersistentFlags().GetString("config")
	out, _ := root.PersistentFlags().GetString("output")
	return &globalOptions{AdminURL: admin, ConfigPath: cfg, Output: out}
}

type sample struct{}

func (sample) header() []string { return []string{"NAME", "MODE"} }
func (sample) rows() [][]string {
	return [][]string{{"account-balance", "protect"}, {"stock", "observe"}}
}

func TestPrinter(t *testing.T) {
	tests := []struct {
		name   string
		format outputFormat
		v      any
		want   string
	}{
		{"table", outputTable, sample{}, "NAME             MODE\naccount-balance  protect\nstock            observe\n"},
		{"json for tabular", outputJSON, sample{}, "{}\n"},
		{"non tabular falls back to json", outputTable, map[string]int{"a": 1}, "{\n  \"a\": 1\n}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := (printer{w: &buf, format: tt.format}).print(tt.v); err != nil {
				t.Fatal(err)
			}
			if buf.String() != tt.want {
				t.Fatalf("output =\n%q\nwant\n%q", buf.String(), tt.want)
			}
		})
	}
	if err := (printer{w: &bytes.Buffer{}, format: outputJSON}).print(func() {}); err == nil {
		t.Fatal("encoding a func must fail")
	}
}
