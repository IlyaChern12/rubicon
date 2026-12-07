package contracts

import (
	"fmt"
	"strings"
)

// Schema and objects of the fence schema in PostgreSQL.
const (
	FenceSchema         = "fence"
	TableFenceState     = "fence.fence_state"
	TableFenceViolation = "fence.fence_violation"
	TableMeta           = "fence.meta"
	TableLockMapping    = "fence.lock_mapping"
	TableConfigVersion  = "fence.config_version"
	TableOutboxEvent    = "fence.outbox_event"
	SequenceGeneration  = "fence.generation_seq"
)

// Transaction-local settings (GUC) that fence.enter sets with
// set_config(..., true) and that the protection triggers read.
const (
	GUCClient = "fence.client"
	GUCEpochs = "fence.epochs"
	GUCVia    = "fence.via"
)

// Functions of the fence schema.
const (
	FuncEnter          = "fence.enter"
	FuncNextGeneration = "fence.next_generation"

	// FenceEnterSignature is the SQL signature of fence.enter. The function
	// is SECURITY DEFINER with a pinned search_path.
	FenceEnterSignature = "fence.enter(p_client text, p_epochs jsonb, p_via text) returns void"

	// NextGenerationSignature is the SQL signature of fence.next_generation.
	// It is idempotent for one replid and records it in fence.meta.
	NextGenerationSignature = "fence.next_generation(replid text) returns bigint"

	// FenceEnterQuery is the parameterized call the gateway sends in the same
	// batch as the first statement of every application transaction.
	FenceEnterQuery = "SELECT fence.enter($1, $2::jsonb, $3)"

	// NextGenerationQuery is the parameterized call made on a master change.
	NextGenerationQuery = "SELECT fence.next_generation($1)"
)

// SQLSTATE codes and error conventions returned to clients.
const (
	// SQLStateSerializationFailure is returned for rejected writes and for
	// fail-closed refusals.
	SQLStateSerializationFailure = "40001"

	// ErrorMessagePrefix starts every error message produced by Rubicon.
	ErrorMessagePrefix = "rubicon:"
)

// Reason values used in error details, journal events and the reason label
// of rubicon_fence_violations_total.
const (
	ReasonStaleEpoch      = "stale_epoch"
	ReasonForeignOwner    = "foreign_owner"
	ReasonStaleGeneration = "stale_generation"
	ReasonMissingVia      = "missing_via"
	// ReasonMissingEpoch is a write without epoch for a key whose fence_state
	// row names another owner.
	ReasonMissingEpoch           = "missing_epoch"
	ReasonLockServiceUnavailable = "lock_service_unavailable"
)

// PostgreSQL roles.
const (
	RoleOwner    = "rubicon_owner"
	RoleGateway  = "rubicon_gateway"
	RoleControl  = "rubicon_control"
	RoleExporter = "rubicon_exporter"
	RoleAuditor  = "rubicon_auditor"
)

// Mode is the protection mode of a mapping.
type Mode string

// Protection modes.
const (
	// ModeObserve records violations in fence_violation and lets the
	// transaction continue.
	ModeObserve Mode = "observe"
	// ModeProtect rejects violating writes with SQLSTATE 40001.
	ModeProtect Mode = "protect"
)

// Valid reports whether m is a known mode.
func (m Mode) Valid() bool {
	return m == ModeObserve || m == ModeProtect
}

// LockStrategy selects how fence.enter serializes registrations of one key.
type LockStrategy string

// Lock strategies.
const (
	// LockStrategyRow locks the fence_state row of the key.
	LockStrategyRow LockStrategy = "row"
	// LockStrategyAdvisory uses pg_advisory_xact_lock(hashtextextended(key, 0)).
	LockStrategyAdvisory LockStrategy = "advisory"
)

// Valid reports whether s is a known strategy.
func (s LockStrategy) Valid() bool {
	return s == LockStrategyRow || s == LockStrategyAdvisory
}

// Mapping binds a lock key pattern to the tables it protects. Mappings are
// stored in fence.lock_mapping and versioned in fence.config_version.
type Mapping struct {
	Name           string         `json:"name" yaml:"name"`
	LockKeyPattern string         `json:"lock_key_pattern" yaml:"lock_key_pattern"`
	Tables         []TableMapping `json:"tables" yaml:"tables"`
	Mode           Mode           `json:"mode" yaml:"mode"`
	LockStrategy   LockStrategy   `json:"lock_strategy" yaml:"lock_strategy"`
}

// TableMapping describes how the lock key is built from a row of a table.
// KeyExpr is an SQL expression where {row} stands for NEW or OLD.
type TableMapping struct {
	Table   string `json:"table" yaml:"table"`
	KeyExpr string `json:"key_expr" yaml:"key_expr"`
}

// RowPlaceholder is the placeholder for NEW or OLD in TableMapping.KeyExpr.
const RowPlaceholder = "{row}"

// Validate checks that the mapping is complete. It does not parse SQL.
func (m Mapping) Validate() error {
	var problems []string
	if m.Name == "" {
		problems = append(problems, "name is empty")
	}
	if m.LockKeyPattern == "" {
		problems = append(problems, "lock_key_pattern is empty")
	}
	if len(m.Tables) == 0 {
		problems = append(problems, "tables is empty")
	}
	for i, t := range m.Tables {
		if t.Table == "" {
			problems = append(problems, fmt.Sprintf("tables[%d].table is empty", i))
		}
		if !strings.Contains(t.KeyExpr, RowPlaceholder) {
			problems = append(problems, fmt.Sprintf("tables[%d].key_expr must reference %s", i, RowPlaceholder))
		}
	}
	if !m.Mode.Valid() {
		problems = append(problems, fmt.Sprintf("mode %q is not observe or protect", m.Mode))
	}
	if !m.LockStrategy.Valid() {
		problems = append(problems, fmt.Sprintf("lock_strategy %q is not row or advisory", m.LockStrategy))
	}
	if len(problems) > 0 {
		return fmt.Errorf("mapping %q: %s", m.Name, strings.Join(problems, "; "))
	}
	return nil
}
