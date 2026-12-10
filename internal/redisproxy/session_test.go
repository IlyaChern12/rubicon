package redisproxy

import (
	"testing"

	"github.com/IlyaChern12/rubicon/internal/resp"
)

func TestParseReplication(t *testing.T) {
	text := "# Replication\r\nrole:master\r\nconnected_slaves:1\r\nmaster_replid:8f2c\r\nmaster_replid2:0000\r\n"
	tests := []struct {
		name       string
		v          resp.Value
		role, repl string
	}{
		{"bulk", resp.BulkString([]byte(text)), "master", "8f2c"},
		{"verbatim", resp.Value{Kind: resp.KindVerbatim, Str: []byte("txt:" + text)}, "master", "8f2c"},
		{"replica", resp.BulkString([]byte("role:slave\nmaster_replid:aa\n")), "slave", "aa"},
		{"error", resp.ErrorValue("NOPERM"), "", ""},
		{"short verbatim", resp.Value{Kind: resp.KindVerbatim, Str: []byte("tx")}, "", ""},
	}
	for _, tt := range tests {
		role, repl := parseReplication(tt.v)
		if role != tt.role || repl != tt.repl {
			t.Errorf("%s: %q %q", tt.name, role, repl)
		}
	}
}

func TestScriptResult(t *testing.T) {
	i := resp.Integer
	tests := []struct {
		v    resp.Value
		ok   bool
		code int64
	}{
		{resp.ArrayOf(i(1), i(3), i(7)), true, 1},
		{resp.ArrayOf(i(0), i(500)), true, 0},
		{resp.ArrayOf(i(1), i(3)), false, 0},
		{resp.ArrayOf(i(1)), false, 0},
		{resp.ArrayOf(i(1), resp.SimpleString("x")), false, 0},
		{i(1), false, 0},
	}
	for _, tt := range tests {
		code, _, _, ok := scriptResult(tt.v)
		if ok != tt.ok || code != tt.code {
			t.Errorf("scriptResult(%v) = %d, %v", tt.v, code, ok)
		}
	}
}
