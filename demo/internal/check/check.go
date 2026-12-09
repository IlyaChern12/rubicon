// Package check verifies the integrity invariants of the demo data after a
// run. The services keep a journal of what they did (reservations, orders),
// and the checker compares it with the state the run started from and the
// state it ended in.
package check

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Invariant names, also used as keys of Report.ByInvariant.
const (
	// StockConservation: initial qty minus the number of journalled
	// reservations equals the final qty. A gap is a lost update.
	StockConservation = "stock_conservation"
	// NonNegativeStock: qty never drops below zero.
	NonNegativeStock = "non_negative_stock"
	// SerialReservations: no two reservations of a SKU started from the same
	// qty; two equal qty_before values mean two critical sections overlapped.
	SerialReservations = "serial_reservations"
	// BalanceConservation: initial balance minus the sum of journalled orders
	// equals the final balance.
	BalanceConservation = "balance_conservation"
	// NonNegativeBalance: balance never drops below zero.
	NonNegativeBalance = "non_negative_balance"
)

// Baseline is the state a run starts from.
type Baseline struct {
	Inventory map[string]int64 `json:"inventory,omitempty"`
	Accounts  map[int64]int64  `json:"accounts,omitempty"`
}

// ParseInventory parses "sku-1=10,sku-2=5".
func ParseInventory(s string) (map[string]int64, error) {
	out := map[string]int64{}
	err := parsePairs(s, func(k string, v int64) error {
		if k == "" {
			return errors.New("empty sku")
		}
		out[k] = v
		return nil
	})
	return out, err
}

// ParseAccounts parses "42=1000,43=500".
func ParseAccounts(s string) (map[int64]int64, error) {
	out := map[int64]int64{}
	err := parsePairs(s, func(k string, v int64) error {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return fmt.Errorf("account id %q: %w", k, err)
		}
		out[id] = v
		return nil
	})
	return out, err
}

func parsePairs(s string, put func(string, int64) error) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	for item := range strings.SplitSeq(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			return fmt.Errorf("%q is not key=value", item)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return fmt.Errorf("value of %q: %w", k, err)
		}
		if n < 0 {
			return fmt.Errorf("value of %q is negative", k)
		}
		if err := put(strings.TrimSpace(k), n); err != nil {
			return err
		}
	}
	return nil
}

// StockRow is the state of one SKU after a run.
type StockRow struct {
	SKU          string
	Initial      int64
	Qty          int64
	Reservations int64
}

// DuplicateRead is a qty_before value journalled more than once for a SKU.
type DuplicateRead struct {
	SKU       string
	QtyBefore int64
	Count     int64
}

// AccountRow is the state of one account after a run.
type AccountRow struct {
	ID      int64
	Initial int64
	Balance int64
	Debited int64
	Orders  int64
}

// State is everything Evaluate needs; Load fills it from PostgreSQL.
type State struct {
	Stock      []StockRow
	Duplicates []DuplicateRead
	Accounts   []AccountRow
}

// Violation is one broken invariant instance.
type Violation struct {
	Invariant string `json:"invariant"`
	Key       string `json:"key"`
	Expected  int64  `json:"expected"`
	Actual    int64  `json:"actual"`
	// Count is how many anomalies this instance accounts for, for example
	// the number of lost updates.
	Count int64 `json:"count"`
}

// Report is the checker output.
type Report struct {
	Violations  int64            `json:"violations"`
	ByInvariant map[string]int64 `json:"by_invariant"`
	SKUs        int              `json:"skus"`
	Accounts    int              `json:"accounts"`
	Items       []Violation      `json:"items"`
}

// Evaluate applies the invariants to s. Violations is the sum of all counts,
// so one lost update in the stale-write scenario shows up twice: as a
// conservation gap and as a duplicate read.
func Evaluate(s State) Report {
	r := Report{
		ByInvariant: map[string]int64{
			StockConservation: 0, NonNegativeStock: 0, SerialReservations: 0,
			BalanceConservation: 0, NonNegativeBalance: 0,
		},
		SKUs:     len(s.Stock),
		Accounts: len(s.Accounts),
		Items:    []Violation{},
	}
	add := func(v Violation) {
		r.Items = append(r.Items, v)
		r.ByInvariant[v.Invariant] += v.Count
		r.Violations += v.Count
	}
	for _, row := range s.Stock {
		if want := row.Initial - row.Reservations; row.Qty != want {
			add(Violation{Invariant: StockConservation, Key: row.SKU, Expected: want, Actual: row.Qty, Count: abs(row.Qty - want)})
		}
		if row.Qty < 0 {
			add(Violation{Invariant: NonNegativeStock, Key: row.SKU, Expected: 0, Actual: row.Qty, Count: 1})
		}
	}
	for _, d := range s.Duplicates {
		add(Violation{
			Invariant: SerialReservations, Key: fmt.Sprintf("%s@%d", d.SKU, d.QtyBefore),
			Expected: 1, Actual: d.Count, Count: d.Count - 1,
		})
	}
	for _, a := range s.Accounts {
		key := strconv.FormatInt(a.ID, 10)
		if want := a.Initial - a.Debited; a.Balance != want {
			add(Violation{Invariant: BalanceConservation, Key: key, Expected: want, Actual: a.Balance, Count: lostDebits(a, want)})
		}
		if a.Balance < 0 {
			add(Violation{Invariant: NonNegativeBalance, Key: key, Expected: 0, Actual: a.Balance, Count: 1})
		}
	}
	slices.SortStableFunc(r.Items, func(x, y Violation) int {
		if c := strings.Compare(x.Invariant, y.Invariant); c != 0 {
			return c
		}
		return strings.Compare(x.Key, y.Key)
	})
	return r
}

// lostDebits estimates how many debits a balance gap stands for. Orders of one
// scenario usually have the same amount, so the gap divided by the mean
// amount is the number of lost writes; at least one if there is any gap.
func lostDebits(a AccountRow, want int64) int64 {
	gap := abs(a.Balance - want)
	if a.Orders == 0 || a.Debited == 0 {
		return 1
	}
	mean := a.Debited / a.Orders
	if mean == 0 {
		return 1
	}
	return max(1, (gap+mean/2)/mean)
}

func abs(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
