// Package contracts holds the shared contracts of Rubicon: the epoch type,
// Redis key layout, PostgreSQL function and GUC names, SQLSTATE codes,
// audit event types and metric names.
//
// Every component depends on these definitions, so changes here must be
// mirrored in docs/contracts.md and in api/schemas/event.v1.json. The tests
// in this package check that the three stay in sync.
package contracts
