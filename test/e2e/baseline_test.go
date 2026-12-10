//go:build integration

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The baseline runs with a short lock TTL so the three scenarios take about a
// minute; make demo-violation runs the same scenario with 30s and 60s.
const (
	baselineProject = "rubicon-e2e-baseline"
	baselineTTL     = "5s"
	baselinePause   = "10s"
)

type scenarioOutcome struct {
	A struct {
		Status int `json:"status"`
	} `json:"a"`
	B struct {
		Status int `json:"status"`
	} `json:"b"`
	Report struct {
		Violations  int64            `json:"violations"`
		ByInvariant map[string]int64 `json:"by_invariant"`
	} `json:"report"`
	OK bool `json:"ok"`
}

// stand runs docker compose against deploy/compose/compose.yaml under its
// own project name, so it does not touch a stand started by make.
type stand struct {
	t    *testing.T
	file string
	env  []string
}

func newStand(t *testing.T) *stand {
	t.Helper()
	_, self, _, _ := runtime.Caller(0)
	file := filepath.Join(filepath.Dir(self), "..", "..", "deploy", "compose", "compose.yaml")
	env := append(os.Environ(),
		"COMPOSE_PROJECT_NAME="+baselineProject,
		"DEMO_LOCK_TTL="+baselineTTL,
		"DEMO_LOCK_WAIT=20s",
	)
	// Port 0 lets Docker pick free host ports, so a running dev stand does
	// not collide with the test.
	for _, p := range []string{
		"MINIO_CONSOLE_PORT", "TOXIPROXY_API_PORT", "INVENTORY_A_PORT", "INVENTORY_B_PORT",
		"MANUAL_A_PORT", "MANUAL_B_PORT", "BILLING_A_PORT", "BILLING_B_PORT",
	} {
		env = append(env, p+"=0")
	}
	return &stand{t: t, file: file, env: env}
}

func (s *stand) compose(ctx context.Context, args ...string) (stdout, stderr string, err error) {
	full := append([]string{"compose", "-f", s.file}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Env = s.env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func (s *stand) up(ctx context.Context) {
	s.t.Helper()
	s.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		if _, stderr, err := s.compose(ctx, "--profile", "base", "--profile", "tools", "down", "-v", "--remove-orphans"); err != nil {
			s.t.Logf("compose down: %v\n%s", err, stderr)
		}
	})
	if _, stderr, err := s.compose(ctx, "--profile", "base", "up", "-d", "--build", "--wait"); err != nil {
		logs, _, _ := s.compose(ctx, "--profile", "base", "logs", "--tail", "50")
		s.t.Fatalf("compose up: %v\n%s\n%s", err, stderr, logs)
	}
}

func (s *stand) scenario(ctx context.Context, t *testing.T, kind, a, b, expect string) scenarioOutcome {
	t.Helper()
	stdout, stderr, err := s.compose(ctx, "--profile", "base", "run", "--rm", "scenario",
		"-kind", kind, "-a", a, "-b", b, "-pause", baselinePause, "-b-delay", "1s", "-expect", expect)
	var out scenarioOutcome
	start := max(strings.Index(stdout, "{"), 0)
	if jerr := json.Unmarshal([]byte(stdout[start:]), &out); jerr != nil {
		t.Fatalf("scenario %s: %v (run error %v)\nstdout: %s\nstderr: %s", kind, jerr, err, stdout, stderr)
	}
	if err != nil {
		t.Errorf("scenario %s exited with %v; outcome %+v\nstderr: %s", kind, err, out, stderr)
	}
	return out
}

// TestBaselineStaleWrite reproduces the integrity violation that Rubicon is
// meant to prevent: without fencing, an owner paused past the lock TTL
// overwrites the next owner (redsync and Redisson); the manual fencing token
// reference rejects that write and stays consistent.
func TestBaselineStaleWrite(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	s := newStand(t)
	s.up(ctx)

	tests := []struct {
		name, kind, a, b, expect string
		check                    func(t *testing.T, out scenarioOutcome)
	}{
		{
			name: "redsync", kind: "inventory", a: "http://inventory-a:8080", b: "http://inventory-b:8080", expect: "violations",
			check: func(t *testing.T, out scenarioOutcome) {
				if out.Report.ByInvariant["stock_conservation"] < 1 || out.Report.ByInvariant["serial_reservations"] < 1 {
					t.Errorf("want a lost update and overlapping sections, got %v", out.Report.ByInvariant)
				}
				if out.A.Status != 200 || out.B.Status != 200 {
					t.Errorf("both stale and fresh writes should succeed without fencing: a=%d b=%d", out.A.Status, out.B.Status)
				}
			},
		},
		{
			name: "redisson", kind: "billing", a: "http://billing-a:8080", b: "http://billing-b:8080", expect: "violations",
			check: func(t *testing.T, out scenarioOutcome) {
				if out.Report.ByInvariant["balance_conservation"] < 1 {
					t.Errorf("want a lost debit, got %v", out.Report.ByInvariant)
				}
			},
		},
		{
			name: "manual fencing", kind: "inventory", a: "http://manual-a:8080", b: "http://manual-b:8080", expect: "clean",
			check: func(t *testing.T, out scenarioOutcome) {
				if out.A.Status != 409 || out.B.Status != 200 {
					t.Errorf("stale write should be rejected: a=%d b=%d", out.A.Status, out.B.Status)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := s.scenario(ctx, t, tt.kind, tt.a, tt.b, tt.expect)
			if !out.OK {
				t.Fatalf("expected %s, got %d violations: %v", tt.expect, out.Report.Violations, out.Report.ByInvariant)
			}
			tt.check(t, out)
			t.Logf("violations=%d", out.Report.Violations)
		})
	}
}
