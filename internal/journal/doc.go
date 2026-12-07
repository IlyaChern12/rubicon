// Package journal defines the audit journal sink. Components emit
// contracts.Event values through a Sink; the durable implementation writes
// them to the outbox table, the slog implementation here is used in tests,
// in development and as a fallback trace in logs.
package journal
