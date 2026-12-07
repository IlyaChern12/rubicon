package contracts

import "time"

// EventType is the type of an audit journal event.
type EventType string

// Journal event types.
const (
	EventLockAcquired  EventType = "lock_acquired"
	EventLockExtended  EventType = "lock_extended"
	EventLockReleased  EventType = "lock_released"
	EventTxnEntered    EventType = "txn_entered"
	EventWriteAccepted EventType = "write_accepted"
	EventWriteRejected EventType = "write_rejected"
	// EventWriteWithoutEpoch is a write the trigger let through although the
	// client sent no epoch for the key: the fence_state row is missing, names
	// no owner or names this client. A write without epoch against another
	// owner is a violation with reason missing_epoch instead.
	EventWriteWithoutEpoch EventType = "write_without_epoch"
	EventPrecommitRollback EventType = "precommit_rollback"
	EventGenerationChanged EventType = "generation_changed"
	EventFailClosed        EventType = "fail_closed"
	EventConfigApplied     EventType = "config_applied"
)

// EventTypes lists all event types in the order of api/schemas/event.v1.json.
func EventTypes() []EventType {
	return []EventType{
		EventLockAcquired,
		EventLockExtended,
		EventLockReleased,
		EventTxnEntered,
		EventWriteAccepted,
		EventWriteRejected,
		EventWriteWithoutEpoch,
		EventPrecommitRollback,
		EventGenerationChanged,
		EventFailClosed,
		EventConfigApplied,
	}
}

// Valid reports whether t is a known event type.
func (t EventType) Valid() bool {
	for _, known := range EventTypes() {
		if t == known {
			return true
		}
	}
	return false
}

// EventSchemaID is the identifier of the event JSON schema.
const EventSchemaID = "https://github.com/IlyaChern12/rubicon/api/schemas/event.v1.json"

// Event is an audit journal record. Its JSON form is described by
// api/schemas/event.v1.json. ID is a UUIDv7, so events sort by creation time.
type Event struct {
	ID        string         `json:"id"`
	TS        time.Time      `json:"ts"`
	Type      EventType      `json:"type"`
	GatewayID string         `json:"gateway_id"`
	ClientID  ClientID       `json:"client_id,omitempty"`
	LockKey   LockKey        `json:"lock_key,omitempty"`
	Epoch     Epoch          `json:"epoch,omitzero"`
	Table     string         `json:"table,omitempty"`
	Mode      Mode           `json:"mode,omitempty"`
	TraceID   string         `json:"trace_id,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}
