package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Epoch is the ownership epoch of a lock: a generation that grows on every
// Redis master change and a counter that grows on every acquisition within a
// generation. Epochs are compared lexicographically.
//
// The zero value 0:0 means "no epoch".
type Epoch struct {
	Generation int64
	Counter    int64
}

// ErrInvalidEpoch is returned when a textual epoch cannot be parsed.
var ErrInvalidEpoch = errors.New("invalid epoch")

// IsZero reports whether e is the "no epoch" value 0:0.
func (e Epoch) IsZero() bool {
	return e.Generation == 0 && e.Counter == 0
}

// Compare returns -1 if e < o, 0 if e == o and +1 if e > o, comparing the
// generation first and the counter second.
func (e Epoch) Compare(o Epoch) int {
	switch {
	case e.Generation < o.Generation:
		return -1
	case e.Generation > o.Generation:
		return 1
	case e.Counter < o.Counter:
		return -1
	case e.Counter > o.Counter:
		return 1
	default:
		return 0
	}
}

// String returns the textual form "g:c", for example "3:7".
func (e Epoch) String() string {
	return strconv.FormatInt(e.Generation, 10) + ":" + strconv.FormatInt(e.Counter, 10)
}

// ParseEpoch parses the textual form "g:c". Both parts must be non-negative
// decimal integers.
func ParseEpoch(s string) (Epoch, error) {
	g, c, ok := strings.Cut(s, ":")
	if !ok {
		return Epoch{}, fmt.Errorf("%w %q: missing ':'", ErrInvalidEpoch, s)
	}
	gen, err := parseEpochPart(g)
	if err != nil {
		return Epoch{}, fmt.Errorf("%w %q: generation: %w", ErrInvalidEpoch, s, err)
	}
	cnt, err := parseEpochPart(c)
	if err != nil {
		return Epoch{}, fmt.Errorf("%w %q: counter: %w", ErrInvalidEpoch, s, err)
	}
	return Epoch{Generation: gen, Counter: cnt}, nil
}

func parseEpochPart(s string) (int64, error) {
	// strconv.ParseInt accepts a sign, which the textual form does not allow.
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, errors.New("not a non-negative integer")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse: %w", err)
	}
	return v, nil
}

// MarshalText implements encoding.TextMarshaler.
func (e Epoch) MarshalText() ([]byte, error) {
	return []byte(e.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (e *Epoch) UnmarshalText(b []byte) error {
	v, err := ParseEpoch(string(b))
	if err != nil {
		return err
	}
	*e = v
	return nil
}

// MarshalJSON encodes the epoch as a JSON string "g:c".
func (e Epoch) MarshalJSON() ([]byte, error) {
	return json.Marshal(e.String())
}

// UnmarshalJSON decodes a JSON string "g:c".
func (e *Epoch) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%w: expected JSON string: %w", ErrInvalidEpoch, err)
	}
	return e.UnmarshalText([]byte(s))
}

// EpochSet maps lock keys to the epochs a client holds. Its JSON form is the
// p_epochs argument of fence.enter, for example {"lock:account:42":"3:8"}.
type EpochSet map[LockKey]Epoch
