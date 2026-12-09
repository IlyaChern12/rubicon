// Package env reads typed settings from environment variables. The demo
// services take every address and parameter from the environment, so that a
// run through the gateway differs from a baseline run only in variables.
package env

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Lookup has the signature of os.LookupEnv; tests pass a map instead.
type Lookup func(key string) (string, bool)

// FromMap builds a Lookup over a fixed map.
func FromMap(m map[string]string) Lookup {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

// Reader collects parse errors so that a service reports every bad variable
// at once instead of failing on the first.
type Reader struct {
	lookup Lookup
	errs   []error
}

// NewReader wraps lookup.
func NewReader(lookup Lookup) *Reader {
	return &Reader{lookup: lookup}
}

func (r *Reader) raw(key string) (string, bool) {
	v, ok := r.lookup(key)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != ""
}

// String returns the value of key or def when it is unset or empty.
func (r *Reader) String(key, def string) string {
	if v, ok := r.raw(key); ok {
		return v
	}
	return def
}

// Required returns the value of key and records an error when it is missing.
func (r *Reader) Required(key string) string {
	v, ok := r.raw(key)
	if !ok {
		r.errs = append(r.errs, fmt.Errorf("%s is required", key))
	}
	return v
}

// Duration parses a Go duration such as "30s".
func (r *Reader) Duration(key string, def time.Duration) time.Duration {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return d
}

// Float parses a floating-point number.
func (r *Reader) Float(key string, def float64) float64 {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return f
}

// Int parses a decimal integer.
func (r *Reader) Int(key string, def int) int {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return n
}

// Uint64 parses an unsigned decimal integer and reports whether it was set.
func (r *Reader) Uint64(key string) (uint64, bool) {
	v, ok := r.raw(key)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %w", key, err))
		return 0, false
	}
	return n, true
}

// Bool parses true/false, 1/0 and the other forms strconv accepts.
func (r *Reader) Bool(key string, def bool) bool {
	v, ok := r.raw(key)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return b
}

// Fail records a validation error found by the caller.
func (r *Reader) Fail(err error) {
	if err != nil {
		r.errs = append(r.errs, err)
	}
}

// Err returns all recorded errors joined, or nil.
func (r *Reader) Err() error {
	return errors.Join(r.errs...)
}
