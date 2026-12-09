package fenceschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// LogViolationQuery stores a violation reported in the DETAIL of a 40001.
// The gateway runs it as rubicon_gateway on its own connection, outside the
// rolled back transaction, before it answers the client.
const LogViolationQuery = "SELECT fence.log_violation($1::jsonb)"

// Stages at which a violation is detected.
const (
	StageEnter     = "enter"
	StageTrigger   = "trigger"
	StagePrecommit = "precommit"
)

// Violation is the JSON that fence.enter, the protection triggers and the
// pre-commit check put into the DETAIL of a 40001 in protect mode, and the
// argument of fence.log_violation.
type Violation struct {
	// Type is write_rejected, or precommit_rollback for StagePrecommit.
	Type            contracts.EventType `json:"type"`
	Reason          string              `json:"reason"`
	Stage           string              `json:"stage"`
	Mode            contracts.Mode      `json:"mode"`
	GatewayID       string              `json:"gateway_id,omitempty"`
	ClientID        string              `json:"client_id,omitempty"`
	LockKey         string              `json:"lock_key,omitempty"`
	Epoch           string              `json:"epoch,omitempty"`
	RegisteredEpoch string              `json:"registered_epoch,omitempty"`
	RegisteredOwner string              `json:"registered_owner,omitempty"`
	Table           string              `json:"table,omitempty"`
	Operation       string              `json:"operation,omitempty"`
	Details         map[string]any      `json:"details,omitempty"`
}

// ParseViolation decodes the DETAIL of a rejection.
func ParseViolation(detail string) (Violation, error) {
	var v Violation
	if err := json.Unmarshal([]byte(detail), &v); err != nil {
		return Violation{}, fmt.Errorf("fenceschema: decode violation detail: %w", err)
	}
	if v.Reason == "" || v.Stage == "" {
		return Violation{}, fmt.Errorf("fenceschema: violation detail lacks reason or stage: %s", detail)
	}
	return v, nil
}

// ViolationFromError extracts the violation from a rejection raised by the
// fence schema: SQLSTATE 40001 with a message starting with "rubicon:". Other
// errors, including ordinary serialization failures, give false.
func ViolationFromError(err error) (Violation, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != contracts.SQLStateSerializationFailure ||
		!strings.HasPrefix(pgErr.Message, contracts.ErrorMessagePrefix) {
		return Violation{}, false
	}
	v, perr := ParseViolation(pgErr.Detail)
	if perr != nil {
		return Violation{}, false
	}
	return v, true
}
