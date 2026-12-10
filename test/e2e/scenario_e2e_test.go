//go:build e2e

package e2e

import (
	"net/http"
	"strings"
	"testing"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	compose "github.com/IlyaChern12/rubicon/test/e2e/stand"
)

type pair struct {
	name, kind, a, b, key string
}

// Instances with a sidecar gateway; the URLs are as seen from the network.
var pairs = []pair{
	{"redsync", compose.KindInventory, "http://pod-inventory-a:8080", "http://pod-inventory-b:8080", "lock:sku:sku-1"},
	{"redisson", compose.KindBilling, "http://pod-billing-a:8080", "http://pod-billing-b:8080", "lock:account:42"},
}

// TestE2E_TargetScenario is the main scenario of the method (FR-04,
// NFR-02): A takes the lock and stalls past its lease, B takes the lock and
// writes, A wakes up and writes. Through the gateway A's write is refused
// with 40001, the data stay consistent and the violation is on record.
func TestE2E_TargetScenario(t *testing.T) {
	protect(t, contracts.ModeProtect)
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			before := lastViolation(t)
			out, err := gw.Scenario(t.Context(), p.kind, p.a, p.b, pause, "clean")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("A: %d %s; B: %d; checker: %d violations", out.A.Status, out.A.Message(), out.B.Status, out.Report.Violations)
			if out.B.Status != http.StatusOK {
				t.Fatalf("B must write under its lock: %d %s", out.B.Status, out.B.Message())
			}
			if out.A.Status != http.StatusConflict || out.A.Code() != "write_rejected" {
				t.Fatalf("A's stale write must be rejected: %d %s %s", out.A.Status, out.A.Code(), out.A.Message())
			}
			if !strings.Contains(out.A.Message(), contracts.ErrorMessagePrefix) {
				t.Errorf("rejection should come from Rubicon: %s", out.A.Message())
			}
			if !out.OK || out.Report.Violations != 0 {
				t.Fatalf("checker: %d violations %v", out.Report.Violations, out.Report.ByInvariant)
			}
			v := waitViolation(t, before)
			if v.Mode != string(contracts.ModeProtect) || v.LockKey != p.key {
				t.Fatalf("violation row %+v", v)
			}
			t.Logf("fence_violation: reason=%s stage=%s client=%s", v.Reason, v.Stage, v.ClientID)
		})
	}
}

// TestE2E_ObserveMode runs the same scenario with the mappings in observe
// mode (FR-07): the write goes through and the violation is recorded.
func TestE2E_ObserveMode(t *testing.T) {
	protect(t, contracts.ModeObserve)
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			before := lastViolation(t)
			out, err := gw.Scenario(t.Context(), p.kind, p.a, p.b, pause, "violations")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("A: %d; B: %d; checker: %d violations", out.A.Status, out.B.Status, out.Report.Violations)
			if out.A.Status != http.StatusOK || out.B.Status != http.StatusOK {
				t.Fatalf("observe mode must accept both writes: a=%d %s b=%d", out.A.Status, out.A.Message(), out.B.Status)
			}
			v := waitViolation(t, before)
			if v.Mode != string(contracts.ModeObserve) || v.LockKey != p.key {
				t.Fatalf("violation row %+v", v)
			}
		})
	}
}
