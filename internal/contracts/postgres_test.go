package contracts

import (
	"strings"
	"testing"
)

func TestMappingValidate(t *testing.T) {
	valid := Mapping{
		Name:           "account-balance",
		LockKeyPattern: "lock:account:{id}",
		Tables:         []TableMapping{{Table: "public.accounts", KeyExpr: "'lock:account:' || {row}.id"}},
		Mode:           ModeProtect,
		LockStrategy:   LockStrategyRow,
	}
	tests := []struct {
		name    string
		mutate  func(*Mapping)
		wantErr string
	}{
		{"valid", func(*Mapping) {}, ""},
		{"no name", func(m *Mapping) { m.Name = "" }, "name is empty"},
		{"no pattern", func(m *Mapping) { m.LockKeyPattern = "" }, "lock_key_pattern is empty"},
		{"no tables", func(m *Mapping) { m.Tables = nil }, "tables is empty"},
		{"no table name", func(m *Mapping) { m.Tables = []TableMapping{{KeyExpr: "{row}.id"}} }, "tables[0].table is empty"},
		{"no row ref", func(m *Mapping) { m.Tables = []TableMapping{{Table: "t", KeyExpr: "id"}} }, "must reference {row}"},
		{"bad mode", func(m *Mapping) { m.Mode = "enforce" }, `mode "enforce"`},
		{"bad strategy", func(m *Mapping) { m.LockStrategy = "table" }, `lock_strategy "table"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := valid
			m.Tables = append([]TableMapping(nil), valid.Tables...)
			tt.mutate(&m)
			err := m.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}
