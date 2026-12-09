package check

import (
	"reflect"
	"strings"
	"testing"
)

func TestEvaluateClean(t *testing.T) {
	r := Evaluate(State{
		Stock:    []StockRow{{SKU: "sku-1", Initial: 10, Qty: 8, Reservations: 2}},
		Accounts: []AccountRow{{ID: 42, Initial: 1000, Balance: 800, Debited: 200, Orders: 2}},
	})
	if r.Violations != 0 || len(r.Items) != 0 {
		t.Fatalf("clean state reported %+v", r)
	}
	if r.SKUs != 1 || r.Accounts != 1 {
		t.Fatalf("counts = %d skus, %d accounts", r.SKUs, r.Accounts)
	}
	if len(r.ByInvariant) != 5 {
		t.Fatalf("by_invariant should list every invariant, got %v", r.ByInvariant)
	}
}

// TestEvaluateStaleWrite is the state left by the baseline scenario: A and B
// both read 10, both wrote 9 and both journalled a reservation.
func TestEvaluateStaleWrite(t *testing.T) {
	r := Evaluate(State{
		Stock:      []StockRow{{SKU: "sku-1", Initial: 10, Qty: 9, Reservations: 2}},
		Duplicates: []DuplicateRead{{SKU: "sku-1", QtyBefore: 10, Count: 2}},
	})
	want := []Violation{
		{Invariant: SerialReservations, Key: "sku-1@10", Expected: 1, Actual: 2, Count: 1},
		{Invariant: StockConservation, Key: "sku-1", Expected: 8, Actual: 9, Count: 1},
	}
	if !reflect.DeepEqual(r.Items, want) {
		t.Fatalf("items = %+v, want %+v", r.Items, want)
	}
	if r.Violations != 2 || r.ByInvariant[StockConservation] != 1 || r.ByInvariant[SerialReservations] != 1 {
		t.Fatalf("report = %+v", r)
	}
}

func TestEvaluateNegativesAndBalances(t *testing.T) {
	r := Evaluate(State{
		Stock: []StockRow{{SKU: "s", Initial: 1, Qty: -1, Reservations: 2}},
		Accounts: []AccountRow{
			{ID: 1, Initial: 100, Balance: 50, Debited: 100, Orders: 2},  // one 50 debit lost
			{ID: 2, Initial: 100, Balance: -30, Debited: 130, Orders: 2}, // overdraft, conserved
			{ID: 3, Initial: 100, Balance: 90, Debited: 0, Orders: 0},    // money vanished with no orders
			{ID: 4, Initial: 100, Balance: 100, Debited: 300, Orders: 3}, // none of the three debits stuck
		},
	})
	got := map[string]int64{}
	for _, v := range r.Items {
		got[v.Invariant+"/"+v.Key] = v.Count
	}
	want := map[string]int64{
		NonNegativeStock + "/s":    1,
		BalanceConservation + "/1": 1,
		NonNegativeBalance + "/2":  1,
		BalanceConservation + "/3": 1,
		BalanceConservation + "/4": 3,
		StockConservation + "/s":   0, // 1-2 = -1, qty -1: conserved
	}
	for k, n := range want {
		if n == 0 {
			if _, ok := got[k]; ok {
				t.Errorf("unexpected violation %s", k)
			}
			continue
		}
		if got[k] != n {
			t.Errorf("%s = %d, want %d (all: %v)", k, got[k], n, got)
		}
	}
}

func TestLostDebitsZeroMean(t *testing.T) {
	if n := lostDebits(AccountRow{Balance: 5, Debited: 1, Orders: 3}, 4); n != 1 {
		t.Fatalf("lostDebits = %d, want 1", n)
	}
}

func TestParseInventory(t *testing.T) {
	got, err := ParseInventory(" sku-1=10, sku-2 = 5 ")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]int64{"sku-1": 10, "sku-2": 5}) {
		t.Fatalf("got %v", got)
	}
	empty, err := ParseInventory("")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty: %v %v", empty, err)
	}
	for _, bad := range []string{"sku", "=3", "a=x", "a=-1"} {
		if _, err := ParseInventory(bad); err == nil {
			t.Errorf("ParseInventory(%q) accepted", bad)
		}
	}
}

func TestParseAccounts(t *testing.T) {
	got, err := ParseAccounts("42=1000,7=0")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[int64]int64{42: 1000, 7: 0}) {
		t.Fatalf("got %v", got)
	}
	if _, err := ParseAccounts("abc=1"); err == nil || !strings.Contains(err.Error(), "account id") {
		t.Fatalf("bad id error = %v", err)
	}
}
