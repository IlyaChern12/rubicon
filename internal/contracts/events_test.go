package contracts

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type eventSchema struct {
	ID         string   `json:"$id"`
	Required   []string `json:"required"`
	Properties map[string]struct {
		Enum []string `json:"enum"`
	} `json:"properties"`
}

func loadEventSchema(t *testing.T) eventSchema {
	t.Helper()
	b, err := os.ReadFile("../../api/schemas/event.v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var s eventSchema
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return s
}

func TestEventSchemaMatchesStruct(t *testing.T) {
	s := loadEventSchema(t)
	if s.ID != EventSchemaID {
		t.Fatalf("schema $id = %q, want %q", s.ID, EventSchemaID)
	}

	var fields, required []string
	typ := reflect.TypeFor[Event]()
	for i := range typ.NumField() {
		name, opts, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
		if opts == "" {
			required = append(required, name)
		}
	}
	props := make([]string, 0, len(s.Properties))
	for p := range s.Properties {
		props = append(props, p)
	}
	slices.Sort(fields)
	slices.Sort(props)
	if !slices.Equal(fields, props) {
		t.Fatalf("Event fields %v, schema properties %v", fields, props)
	}
	slices.Sort(required)
	slices.Sort(s.Required)
	if !slices.Equal(required, s.Required) {
		t.Fatalf("required fields %v, schema requires %v", required, s.Required)
	}
}

func TestEventSchemaEnums(t *testing.T) {
	s := loadEventSchema(t)
	var types []string
	for _, et := range EventTypes() {
		types = append(types, string(et))
	}
	if got := s.Properties["type"].Enum; !slices.Equal(got, types) {
		t.Fatalf("schema type enum %v, want %v", got, types)
	}
	modes := []string{string(ModeObserve), string(ModeProtect)}
	if got := s.Properties["mode"].Enum; !slices.Equal(got, modes) {
		t.Fatalf("schema mode enum %v, want %v", got, modes)
	}
}

func TestEventTypeValid(t *testing.T) {
	tests := []struct {
		t    EventType
		want bool
	}{
		{EventLockAcquired, true},
		{EventConfigApplied, true},
		{"lock_stolen", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := tt.t.Valid(); got != tt.want {
			t.Errorf("%q.Valid() = %v, want %v", tt.t, got, tt.want)
		}
	}
}

func TestEventJSON(t *testing.T) {
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		ev   Event
		want string
	}{
		{
			name: "minimal",
			ev:   Event{ID: "0195f0c8-0000-7000-8000-000000000000", TS: ts, Type: EventGenerationChanged, GatewayID: "gw-1"},
			want: `{"id":"0195f0c8-0000-7000-8000-000000000000","ts":"2026-03-01T12:00:00Z","type":"generation_changed","gateway_id":"gw-1"}`,
		},
		{
			name: "rejected write",
			ev: Event{
				ID: "0195f0c8-0000-7000-8000-000000000001", TS: ts, Type: EventWriteRejected, GatewayID: "gw-1",
				ClientID: "billing-7d9f", LockKey: "lock:account:42", Epoch: Epoch{3, 7},
				Table: "public.accounts", Mode: ModeProtect, Details: map[string]any{"reason": ReasonStaleEpoch},
			},
			want: `{"id":"0195f0c8-0000-7000-8000-000000000001","ts":"2026-03-01T12:00:00Z","type":"write_rejected",` +
				`"gateway_id":"gw-1","client_id":"billing-7d9f","lock_key":"lock:account:42","epoch":"3:7",` +
				`"table":"public.accounts","mode":"protect","details":{"reason":"stale_epoch"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := json.Marshal(tt.ev)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tt.want {
				t.Fatalf("Marshal =\n%s\nwant\n%s", b, tt.want)
			}
			var back Event
			if err := json.Unmarshal(b, &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, tt.ev) {
				t.Fatalf("round trip = %+v, want %+v", back, tt.ev)
			}
		})
	}
}
