package journal

import (
	"context"
	"errors"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Sink accepts audit events. Emit must not block longer than ctx allows and
// must be safe for concurrent use.
type Sink interface {
	Emit(ctx context.Context, ev contracts.Event) error
}

// Discard drops every event.
type Discard struct{}

// Emit implements Sink.
func (Discard) Emit(context.Context, contracts.Event) error { return nil }

// Multi sends every event to all sinks and joins their errors.
type Multi []Sink

// Emit implements Sink.
func (m Multi) Emit(ctx context.Context, ev contracts.Event) error {
	var errs []error
	for _, s := range m {
		if err := s.Emit(ctx, ev); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
