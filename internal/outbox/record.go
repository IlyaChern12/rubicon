package outbox

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

// DefaultPrefix is the key prefix of exported event batches.
const DefaultPrefix = "events/"

// DetailBeforeImage is the details field of a write_accepted record that
// holds the key of its before-image object.
const DetailBeforeImage = "before_image"

// Record is one exported event in the form of api/schemas/event.v1.json.
// The field order is fixed, so the same outbox rows always encode to the
// same bytes.
type Record struct {
	ID        string          `json:"id"`
	TS        string          `json:"ts"`
	Type      string          `json:"type"`
	GatewayID string          `json:"gateway_id"`
	ClientID  string          `json:"client_id,omitempty"`
	LockKey   string          `json:"lock_key,omitempty"`
	Epoch     string          `json:"epoch,omitempty"`
	Table     string          `json:"table,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	TraceID   string          `json:"trace_id,omitempty"`
	Details   json.RawMessage `json:"details,omitempty"`
}

// Event converts the record back to the contracts form.
func (r Record) Event() (contracts.Event, error) {
	ev := contracts.Event{
		ID:        r.ID,
		Type:      contracts.EventType(r.Type),
		GatewayID: r.GatewayID,
		ClientID:  contracts.ClientID(r.ClientID),
		LockKey:   contracts.LockKey(r.LockKey),
		Table:     r.Table,
		Mode:      contracts.Mode(r.Mode),
		TraceID:   r.TraceID,
	}
	ts, err := time.Parse(time.RFC3339Nano, r.TS)
	if err != nil {
		return contracts.Event{}, fmt.Errorf("outbox: record %s: ts: %w", r.ID, err)
	}
	ev.TS = ts
	if r.Epoch != "" {
		if ev.Epoch, err = contracts.ParseEpoch(r.Epoch); err != nil {
			return contracts.Event{}, fmt.Errorf("outbox: record %s: %w", r.ID, err)
		}
	}
	if len(r.Details) > 0 {
		if err := json.Unmarshal(r.Details, &ev.Details); err != nil {
			return contracts.Event{}, fmt.Errorf("outbox: record %s: details: %w", r.ID, err)
		}
	}
	return ev, nil
}

// normalizeDetails returns details with keys sorted and values compacted,
// plus the extra fields; empty details become nil and are left out.
func normalizeDetails(raw []byte, extra map[string]string) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("details are not a JSON object: %w", err)
		}
	}
	for k, v := range extra {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("encode detail %s: %w", k, err)
		}
		fields[k] = b
	}
	if len(fields) == 0 {
		return nil, nil
	}
	// encoding/json sorts map keys and compacts raw values.
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode details: %w", err)
	}
	return b, nil
}

// EncodeBatch returns the records as JSON Lines.
func EncodeBatch(records []Record) ([]byte, error) {
	var buf bytes.Buffer
	for i := range records {
		b, err := json.Marshal(&records[i])
		if err != nil {
			return nil, fmt.Errorf("outbox: encode record %s: %w", records[i].ID, err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// DecodeBatch parses a compressed batch object.
func DecodeBatch(object []byte) ([]Record, error) {
	plain, err := s3store.Decompress(object, s3store.DefaultMaxObjectSize)
	if err != nil {
		return nil, err
	}
	var out []Record
	sc := bufio.NewScanner(bytes.NewReader(plain))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("outbox: decode record %d: %w", len(out)+1, err)
		}
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("outbox: read batch: %w", err)
	}
	return out, nil
}

// BatchKey names the object of a batch by its first and last event id:
// prefix/YYYY/MM/DD/HH/first_last.jsonl.zst, the hour taken from the UUIDv7
// time of the first id. Claimed batches never share ids, so two batches
// never get one key, and listing a prefix walks the journal in time order.
func BatchKey(prefix string, first, last uuid.UUID) string {
	return prefix + uuidTime(first).Format("2006/01/02/15") + "/" + first.String() + "_" + last.String() + ".jsonl.zst"
}

// uuidTime reads the millisecond Unix time of a UUIDv7.
func uuidTime(id uuid.UUID) time.Time {
	var b [8]byte
	copy(b[2:], id[:6])
	ms := binary.BigEndian.Uint64(b[:])
	return time.UnixMilli(int64(ms)).UTC() //nolint:gosec // 48-bit value, cannot overflow int64
}
