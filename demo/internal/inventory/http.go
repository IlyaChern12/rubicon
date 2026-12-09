package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/IlyaChern12/rubicon/demo/internal/httpserver"
)

var skuPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Pinger reports whether a dependency answers.
type Pinger func(ctx context.Context) error

// Handler serves POST /reserve?sku=<sku>[&pause=<duration>], GET /healthz and
// GET /readyz.
//
// The pause parameter overrides the sampled pause for one request. Scenario
// drivers use it to make one instance stall while the other does not; the
// code path is the same as for a sampled pause.
//
// opTimeout bounds a reservation detached from the request: a stalled owner
// keeps going after the caller gives up, like a worker resumed after a GC
// pause would.
func Handler(s *Service, opTimeout time.Duration, ready ...Pinger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpserver.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		for _, ping := range ready {
			if err := ping(r.Context()); err != nil {
				httpserver.WriteJSON(w, http.StatusServiceUnavailable, httpserver.Error{Error: err.Error()})
				return
			}
		}
		httpserver.WriteJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("POST /reserve", func(w http.ResponseWriter, r *http.Request) {
		sku, override, err := parseReserve(r)
		if err != nil {
			httpserver.WriteJSON(w, http.StatusBadRequest, httpserver.Error{Error: err.Error(), Code: "bad_request"})
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), opTimeout)
		defer cancel()
		res, err := s.Reserve(ctx, sku, override)
		if err != nil {
			status, code := classifyHTTP(err)
			s.Log.WarnContext(ctx, "reservation failed", "sku", sku, "code", code, "error", err)
			httpserver.WriteJSON(w, status, Failure{Error: err.Error(), Code: code, Result: res})
			return
		}
		httpserver.WriteJSON(w, http.StatusOK, res)
	})
	return mux
}

// Failure is the body of a failed reservation; Result shows how far it got.
type Failure struct {
	Error  string `json:"error"`
	Code   string `json:"code"`
	Result Result `json:"result"`
}

// Failure codes.
const (
	CodeWriteRejected = "write_rejected"
	CodeStaleToken    = "stale_token"
	CodeOutOfStock    = "out_of_stock"
	CodeUnknownSKU    = "unknown_sku"
	CodeLockTimeout   = "lock_timeout"
	CodeInternal      = "internal"
)

func classifyHTTP(err error) (int, string) {
	switch {
	case errors.Is(err, ErrWriteRejected):
		return http.StatusConflict, CodeWriteRejected
	case errors.Is(err, ErrStaleToken):
		return http.StatusConflict, CodeStaleToken
	case errors.Is(err, ErrOutOfStock):
		return http.StatusConflict, CodeOutOfStock
	case errors.Is(err, ErrUnknownSKU):
		return http.StatusNotFound, CodeUnknownSKU
	case errors.Is(err, ErrNotAcquired):
		return http.StatusServiceUnavailable, CodeLockTimeout
	default:
		return http.StatusInternalServerError, CodeInternal
	}
}

func parseReserve(r *http.Request) (string, *time.Duration, error) {
	q := r.URL.Query()
	sku := q.Get("sku")
	if !skuPattern.MatchString(sku) {
		return "", nil, fmt.Errorf("sku %q must match %s", sku, skuPattern)
	}
	raw := q.Get("pause")
	if raw == "" {
		return sku, nil, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return "", nil, fmt.Errorf("pause %q is not a non-negative duration", raw)
	}
	return sku, &d, nil
}
