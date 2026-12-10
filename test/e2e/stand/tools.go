package stand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Report is the checker output (demo/internal/check.Report).
type Report struct {
	Violations  int64            `json:"violations"`
	ByInvariant map[string]int64 `json:"by_invariant"`
}

// Call is one request of the scenario driver.
type Call struct {
	Status    int             `json:"status"`
	ElapsedMS int64           `json:"elapsed_ms"`
	Body      json.RawMessage `json:"body"`
	Error     string          `json:"error"`
}

// Code returns the "code" field of a failed call, such as write_rejected.
func (c Call) Code() string {
	var b struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(c.Body, &b)
	return b.Code
}

// Message returns the "error" field of a failed call.
func (c Call) Message() string {
	var b struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(c.Body, &b)
	if b.Error != "" {
		return b.Error
	}
	if b.Message != "" {
		return b.Message
	}
	return c.Error
}

// Outcome is what the scenario driver prints.
type Outcome struct {
	A      Call   `json:"a"`
	B      Call   `json:"b"`
	Report Report `json:"report"`
	Expect string `json:"expect"`
	OK     bool   `json:"ok"`
}

// Kinds of demo services.
const (
	KindInventory = "inventory"
	KindBilling   = "billing"
)

// Scenario runs demo/scenario inside the network: A takes the lock and
// stalls for pause, B takes it after A's lease and writes, A writes last.
// a and b are base URLs as seen from the network, e.g. http://pod-inventory-a:8080.
func (s *Stand) Scenario(ctx context.Context, kind, a, b string, pause time.Duration, expect string) (Outcome, error) {
	out, err := s.Compose(ctx, "run", "--rm", "--no-deps", "scenario",
		"-kind", kind, "-a", a, "-b", b, "-pause", pause.String(), "-b-delay", "1s",
		"-ready-wait", "2m", "-expect", expect)
	var o Outcome
	start := strings.Index(out, "{")
	if start < 0 {
		return o, fmt.Errorf("stand: scenario printed no result: %w", err)
	}
	if jerr := json.Unmarshal([]byte(out[start:]), &o); jerr != nil {
		return o, fmt.Errorf("stand: scenario result: %w (run: %w)", jerr, err)
	}
	// A non-zero exit only means the expectation failed; the caller looks
	// at OK.
	var se *Error
	if err != nil && !errors.As(err, &se) {
		return o, err
	}
	return o, nil
}

// ResetData sets the demo rows the tests use to a known state.
func (s *Stand) ResetData(ctx context.Context) error {
	_, err := s.Compose(ctx, "run", "--rm", "--no-deps", "checker", "reset",
		"-inventory", "sku-1=10,sku-2=1000000", "-accounts", "42=1000,43=100000")
	return err
}

// Verify runs the checker over the rows reset by ResetData.
func (s *Stand) Verify(ctx context.Context) (Report, error) {
	out, err := s.Compose(ctx, "run", "--rm", "--no-deps", "checker", "verify")
	var r Report
	start := strings.Index(out, "{")
	if start < 0 {
		return r, fmt.Errorf("stand: checker printed no report: %w", err)
	}
	if jerr := json.Unmarshal([]byte(out[start:]), &r); jerr != nil {
		return r, fmt.Errorf("stand: checker report: %w", jerr)
	}
	return r, nil
}

// Request calls a demo service from the host: POST /reserve for inventory,
// POST /debit for billing. pause overrides the sampled pause of the call.
func Request(ctx context.Context, base, kind, key string, pause time.Duration) Call {
	q := url.Values{}
	q.Set("pause", pause.String())
	target := base + "/reserve"
	if kind == KindBilling {
		q.Set("account", key)
		q.Set("amount", "100")
		target = base + "/debit"
	} else {
		q.Set("sku", key)
	}
	start := time.Now()
	c := Call{}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target+"?"+q.Encode(), http.NoBody)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	resp, err := http.DefaultClient.Do(req)
	c.ElapsedMS = time.Since(start).Milliseconds()
	if err != nil {
		c.Error = err.Error()
		return c
	}
	defer resp.Body.Close() //nolint:errcheck // read below
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	c.Status = resp.StatusCode
	if json.Valid(body) {
		c.Body = bytes.TrimSpace(body)
	} else {
		c.Error = string(body)
	}
	return c
}
