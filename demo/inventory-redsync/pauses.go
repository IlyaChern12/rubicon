package main

import "github.com/IlyaChern12/rubicon/demo/internal/pauses"

// Pause telemetry for the observability profile of the stand. It stays off
// unless PAUSES_METRICS_ADDR is set and does not touch the service logic:
// it only reads the log the service already writes.
func init() {
	pauses.InstallFromEnv()
}
