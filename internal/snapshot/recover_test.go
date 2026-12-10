package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from golden file:\n%s", name, got)
	}
}

func TestRenderSQLCases(t *testing.T) {
	windows := []Window{
		{Epoch: "1:1", ClientID: "pod-a", Accepted: []Write{{Type: "write_accepted"}}, Released: true},
		{Epoch: "1:2", ClientID: "pod-b", Refused: []Write{{Type: "write_rejected"}}, Partial: []string{PartialRejected}},
		{
			Epoch: "1:3", ClientID: "pod-c\n-- injected", Accepted: []Write{{Type: "write_accepted"}}, Partial: []string{PartialNotReleased},
			Tables: []TableState{
				{Table: "public.items", Operation: "DELETE", PrimaryKey: []string{"id"}, Before: json.RawMessage(`{"id":5,"name":"O'Brien"}`)},
				{Table: "public.log", Operation: "UPDATE", Before: json.RawMessage(`{"msg":"x"}`)},
				{
					Table: "public.orders", Operation: "INSERT", PrimaryKey: []string{"id"},
					Current: []json.RawMessage{json.RawMessage(`{"id":"a1","account_id":1}`), json.RawMessage(`{"account_id":1}`)},
				},
				{Table: "public.keys", Operation: "UPDATE", PrimaryKey: []string{"id"}, Before: json.RawMessage(`{"id":1}`)},
				{Table: "public.bad", Operation: "UPDATE", PrimaryKey: []string{"id"}, Before: json.RawMessage(`[1]`)},
				{Table: "Weird.Table", Operation: "UPDATE"},
				{Table: "public.nopk", Operation: "INSERT", Current: []json.RawMessage{json.RawMessage(`{"v":1}`)}},
			},
		},
		{Epoch: "1:4", ClientID: "pod-d", Accepted: []Write{{Type: "write_accepted"}}, Partial: []string{PartialPrecommit}, SupersededBy: "1:5"},
	}
	var buf bytes.Buffer
	if err := RenderSQL(&buf, "lock:account:1", windows); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "\n-- injected") && !strings.Contains(out, "pod-c -- injected") {
		t.Fatal("client id broke out of the comment")
	}
	golden(t, "recover_cases.sql", buf.Bytes())
}

func TestRenderSQLNothing(t *testing.T) {
	var buf bytes.Buffer
	if err := RenderSQL(&buf, "k", []Window{{Epoch: "1:1", Released: true}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "nothing to compensate") || !strings.HasSuffix(buf.String(), "ROLLBACK;\n") {
		t.Fatalf("script:\n%s", buf.String())
	}
}

func TestPartialReasons(t *testing.T) {
	tests := []struct {
		name string
		w    Window
		want string
	}{
		{"complete", Window{Accepted: []Write{{}}, Released: true}, ""},
		{"not released", Window{Accepted: []Write{{}}}, PartialNotReleased},
		{"rejected twice and rollback", Window{
			Refused:  []Write{{Type: "write_rejected"}, {Type: "write_rejected"}, {Type: "precommit_rollback"}},
			Released: true,
		}, PartialRejected + "," + PartialPrecommit},
		{"nothing", Window{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(partialReasons(&tt.w), ","); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// tableRows serves fixed rows through pgx.Rows.
type tableRows struct {
	pgx.Rows
	vals [][]any
	i    int
}

func (r *tableRows) Next() bool { r.i++; return r.i <= len(r.vals) }
func (r *tableRows) Err() error { return nil }
func (r *tableRows) Close()     {}

func (r *tableRows) Scan(dest ...any) error {
	row := r.vals[r.i-1]
	for i := range dest {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(row[i]))
	}
	return nil
}

// fakeQuerier answers by the first statement fragment that matches.
type fakeQuerier map[string][][]any

func (f fakeQuerier) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	for frag, vals := range f {
		if strings.Contains(sql, frag) {
			return &tableRows{vals: vals}, nil
		}
	}
	return nil, errors.New("unexpected query: " + sql)
}

func TestFindWindows(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	q := fakeQuerier{
		"FROM fence.outbox_event": {
			{at(0), "txn_entered", "1:1", "pod-a", "", ""},
			{at(1), "write_accepted", "1:1", "pod-a", "public.accounts", ""},
			{at(2), "lock_acquired", "1:2", "pod-b", "", ""},
			{at(3), "write_accepted", "1:2", "pod-b", "public.accounts", ""},
			{at(4), "write_rejected", "1:1", "pod-a", "public.accounts", "foreign_owner"},
			{at(5), "lock_released", "1:2", "pod-b", "", ""},
			{at(6), "write_without_epoch", "", "pod-x", "public.accounts", ""},
			{at(7), "write_accepted", "1:10", "pod-c", "public.accounts", ""},
		},
		"FROM fence.before_image": {{"public.accounts", "UPDATE", []byte(`{"id": 1, "balance": 100}`)}},
		"FROM pg_index":           {{"id"}},
		"FROM fence.lock_mapping": {{`'lock:account:' || {row}."id"`}},
		"to_jsonb(t)":             {{`{"id": 1, "balance": 20}`}},
	}
	wins, err := FindWindows(context.Background(), q, "lock:account:1", t0, at(60))
	if err != nil {
		t.Fatal(err)
	}
	if len(wins) != 3 {
		t.Fatalf("%d windows: %+v", len(wins), wins)
	}
	a, b, c := wins[0], wins[1], wins[2]
	if a.Epoch != "1:1" || a.ClientID != "pod-a" || a.SupersededBy != "1:2" || strings.Join(a.Partial, ",") != "write_rejected,not_released" {
		t.Fatalf("window A %+v", a)
	}
	if len(a.Tables) != 1 || string(a.Tables[0].Before) != `{"id":1,"balance":100}` || string(a.Tables[0].Current[0]) != `{"id":1,"balance":20}` {
		t.Fatalf("window A tables %+v", a.Tables)
	}
	if b.Epoch != "1:2" || !b.Released || len(b.Partial) != 0 || b.SupersededBy != "1:10" || b.Tables != nil {
		t.Fatalf("window B %+v", b)
	}
	// 1:10 sorts after 1:2 as an epoch, not as text.
	if c.Epoch != "1:10" || c.SupersededBy != "" || !c.End.Equal(at(7)) {
		t.Fatalf("window C %+v", c)
	}

	var buf bytes.Buffer
	if err := RenderSQL(&buf, "lock:account:1", wins); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `UPDATE "public"."accounts" AS t SET "balance" = r."balance"`) {
		t.Fatalf("script:\n%s", buf.String())
	}

	if _, err := FindWindows(context.Background(), fakeQuerier{}, "k", t0, at(1)); err == nil {
		t.Fatal("expected error")
	}
}
