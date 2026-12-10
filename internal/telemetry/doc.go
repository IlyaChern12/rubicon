// Package telemetry holds the gateway's observability plumbing: the
// aggregator of lock hold times that feeds the lease TTL model through
// fence.hold_histogram and rubicon_lock_hold_seconds, the OpenTelemetry
// tracer provider, and the slog handler that ties log lines to traces.
package telemetry
