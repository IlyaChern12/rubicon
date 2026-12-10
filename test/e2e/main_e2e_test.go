//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	compose "github.com/IlyaChern12/rubicon/test/e2e/stand"
)

// Durations of the target scenario: A stalls for 60 s while its lease is
// 41 s. E2E_LOCK_TTL and E2E_PAUSE shorten them for local runs.
var (
	lockTTL = durationEnv("E2E_LOCK_TTL", 41*time.Second)
	pause   = durationEnv("E2E_PAUSE", 60*time.Second)
)

// gw is the stand shared by all tests of the package: the sidecar topology
// (profile gateway) and the pool (profile pool) side by side.
var gw *compose.Stand

func durationEnv(name string, def time.Duration) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		panic(fmt.Sprintf("%s=%q: %v", name, v, err))
	}
	return d
}

// TestMain starts the stand once. E2E_KEEP=1 leaves it running after the
// tests; E2E_PROJECT reuses a running one.
func TestMain(m *testing.M) {
	ctx := context.Background()
	project := os.Getenv("E2E_PROJECT")
	if project == "" {
		project = "rubicon-e2e-gw"
	}
	var err error
	gw, err = compose.New(compose.Options{
		Project:   project,
		LockTTL:   lockTTL,
		LockWait:  lockTTL + 30*time.Second,
		FreePorts: true,
		Log:       logWriter(),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	upCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	err = gw.Up(upCtx, []string{compose.ProfileGateway, compose.ProfilePool})
	if err == nil {
		err = gw.Protect(upCtx, contracts.ModeProtect)
	}
	cancel()
	code := 1
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else {
		code = m.Run()
	}
	if os.Getenv("E2E_KEEP") == "" {
		downCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		if err := gw.Down(downCtx); err != nil {
			fmt.Fprintln(os.Stderr, "stand down:", err)
		}
		cancel()
	}
	os.Exit(code)
}

// logWriter prints the docker commands with E2E_VERBOSE=1.
func logWriter() io.Writer {
	if os.Getenv("E2E_VERBOSE") != "" {
		return os.Stderr
	}
	return nil
}

// protect publishes the mappings in mode for one test and restores protect
// mode afterwards.
func protect(t *testing.T, mode contracts.Mode) {
	t.Helper()
	if err := gw.Protect(t.Context(), mode); err != nil {
		t.Fatal(err)
	}
	if mode != contracts.ModeProtect {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := gw.Protect(ctx, contracts.ModeProtect); err != nil {
				t.Errorf("restore protect mode: %v", err)
			}
		})
	}
	// The gateways read protected tables every 2 s; fail-closed decisions
	// depend on them.
	time.Sleep(3 * time.Second)
}

func reset(t *testing.T) {
	t.Helper()
	if err := gw.ResetData(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func verifyClean(t *testing.T) {
	t.Helper()
	r, err := gw.Verify(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if r.Violations != 0 {
		t.Fatalf("checker found %d violations: %v", r.Violations, r.ByInvariant)
	}
}

func lastViolation(t *testing.T) int64 {
	t.Helper()
	id, err := gw.LastViolationID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// waitViolation waits for a fence_violation row newer than after. In
// protect mode the gateway stores it asynchronously after the rejection.
func waitViolation(t *testing.T, after int64) compose.ViolationRow {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		rows, err := gw.Violations(t.Context(), after)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) > 0 {
			return rows[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("no new row in fence.fence_violation")
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func url(t *testing.T, service string) string {
	t.Helper()
	u, err := gw.URL(t.Context(), service)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
