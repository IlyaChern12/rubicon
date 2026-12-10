package pgproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/IlyaChern12/rubicon/internal/sqlinfo"
)

// fakePG is a scripted PostgreSQL backend for unit tests. It understands
// just enough of the protocol and of SQL to answer the proxy: transaction
// blocks, error recovery in the extended protocol and fence.enter calls.
// Every frontend message it receives is recorded.
type fakePG struct {
	mu       sync.Mutex
	received []string
	// enterError makes fence.enter fail with a fence violation.
	enterError bool
	cancels    int
}

func (f *fakePG) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.received...)
}

// Connect implements Connector.
func (f *fakePG) Connect(_ context.Context, user, _ string, _ map[string]string) (*Upstream, error) {
	if user == "refused" {
		return nil, errors.New("upstream refused")
	}
	client, server := net.Pipe()
	go f.serve(server)
	return &Upstream{
		Conn:      client,
		PID:       4242,
		SecretKey: []byte{1, 2, 3, 4},
		ParameterStatuses: map[string]string{
			"server_version":              "17.0",
			"standard_conforming_strings": "on",
		},
		TxStatus: 'I',
	}, nil
}

// Cancel implements Connector.
func (f *fakePG) Cancel(context.Context, uint32, []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	return nil
}

type fakeConn struct {
	f       *fakePG
	be      *pgproto3.Backend
	status  byte
	stmts   map[string]string
	portals map[string]string
	skip    bool
}

func (f *fakePG) serve(conn net.Conn) {
	defer conn.Close()
	c := &fakeConn{
		f:       f,
		be:      pgproto3.NewBackend(conn, conn),
		status:  'I',
		stmts:   map[string]string{},
		portals: map[string]string{},
	}
	for {
		msg, err := c.be.Receive()
		if err != nil {
			return
		}
		b, _ := json.Marshal(msg)
		f.mu.Lock()
		f.received = append(f.received, string(b))
		f.mu.Unlock()
		if _, ok := msg.(*pgproto3.Terminate); ok {
			return
		}
		c.handle(msg)
		if err := c.be.Flush(); err != nil {
			return
		}
	}
}

func pgErr(code, msg, detail string) *pgproto3.ErrorResponse {
	return &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: code, Message: msg, Detail: detail}
}

func (c *fakeConn) handle(msg pgproto3.FrontendMessage) {
	if c.skip {
		if _, ok := msg.(*pgproto3.Sync); !ok {
			return
		}
	}
	switch m := msg.(type) {
	case *pgproto3.Query:
		c.simple(m.String)
	case *pgproto3.Parse:
		c.stmts[m.Name] = m.Query
		c.be.Send(&pgproto3.ParseComplete{})
	case *pgproto3.Bind:
		q, ok := c.stmts[m.PreparedStatement]
		if !ok {
			c.fail(pgErr("26000", "prepared statement does not exist", ""))
			return
		}
		c.portals[m.DestinationPortal] = q
		c.be.Send(&pgproto3.BindComplete{})
	case *pgproto3.Describe:
		q := c.portals[m.Name]
		if m.ObjectType == 'S' {
			q = c.stmts[m.Name]
			c.be.Send(&pgproto3.ParameterDescription{})
		}
		if returnsRows(q) {
			c.be.Send(rowDesc())
		} else {
			c.be.Send(&pgproto3.NoData{})
		}
	case *pgproto3.Close:
		if m.ObjectType == 'S' {
			delete(c.stmts, m.Name)
		} else {
			delete(c.portals, m.Name)
		}
		c.be.Send(&pgproto3.CloseComplete{})
	case *pgproto3.Execute:
		q, ok := c.portals[m.Portal]
		if !ok {
			c.fail(pgErr("34000", "portal does not exist", ""))
			return
		}
		out, e := c.run(q, false)
		for _, o := range out {
			c.be.Send(o)
		}
		if e != nil {
			c.fail(e)
		}
	case *pgproto3.Sync:
		c.skip = false
		c.be.Send(&pgproto3.ReadyForQuery{TxStatus: c.status})
	case *pgproto3.FunctionCall:
		c.be.Send(&pgproto3.FunctionCallResponse{Result: []byte("1")})
		c.be.Send(&pgproto3.ReadyForQuery{TxStatus: c.status})
	}
}

func (c *fakeConn) fail(e *pgproto3.ErrorResponse) {
	c.be.Send(e)
	c.skip = true
	if c.status == 'T' {
		c.status = 'E'
	}
}

func (c *fakeConn) simple(text string) {
	script, err := sqlinfo.Parse(text)
	if err != nil {
		c.be.Send(pgErr("42601", "syntax error", ""))
		c.be.Send(&pgproto3.ReadyForQuery{TxStatus: c.status})
		return
	}
	if len(script.Statements) == 0 {
		c.be.Send(&pgproto3.EmptyQueryResponse{})
	}
	for _, st := range script.Statements {
		out, e := c.run(text[st.Offset:st.Offset+st.Length], true)
		for _, o := range out {
			c.be.Send(o)
		}
		if e != nil {
			c.be.Send(e)
			if c.status == 'T' {
				c.status = 'E'
			}
			break
		}
	}
	c.be.Send(&pgproto3.ReadyForQuery{TxStatus: c.status})
}

// run executes one statement and returns its output messages or an error.
func (c *fakeConn) run(q string, simple bool) ([]pgproto3.BackendMessage, *pgproto3.ErrorResponse) {
	q = strings.TrimSpace(q)
	upper := strings.ToUpper(q)
	if c.status == 'E' && !strings.HasPrefix(upper, "ROLLBACK") {
		return nil, pgErr("25P02", "current transaction is aborted", "")
	}
	row := func(tag string) []pgproto3.BackendMessage {
		var out []pgproto3.BackendMessage
		if simple {
			out = append(out, rowDesc())
		}
		return append(out, &pgproto3.DataRow{Values: [][]byte{[]byte("1")}}, &pgproto3.CommandComplete{CommandTag: []byte(tag)})
	}
	switch {
	case strings.Contains(q, "fence.enter"):
		if c.f.enterError {
			return nil, pgErr("40001", "rubicon: fencing violation", `{"reason":"stale_epoch","lock_key":"lock:a","epoch":"1:1","mode":"protect"}`)
		}
		return row("SELECT 1"), nil
	case strings.Contains(q, "RAISE EXCEPTION"):
		return nil, pgErr("40001", "rubicon: statement rejected by gateway", "")
	case strings.Contains(q, "fail_me"):
		return nil, pgErr("42000", "requested failure", "")
	case strings.HasPrefix(upper, "BEGIN"):
		c.status = 'T'
		return []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")}}, nil
	case strings.HasPrefix(upper, "COMMIT"):
		tag := "COMMIT"
		if c.status == 'E' {
			tag = "ROLLBACK"
		}
		c.status = 'I'
		return []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte(tag)}}, nil
	case strings.HasPrefix(upper, "ROLLBACK"):
		var out []pgproto3.BackendMessage
		if c.status == 'I' {
			out = append(out, &pgproto3.NoticeResponse{Severity: "WARNING", Code: "25P01", Message: "there is no transaction in progress"})
		}
		c.status = 'I'
		return append(out, &pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")}), nil
	case strings.HasPrefix(upper, "UPDATE"), strings.HasPrefix(upper, "INSERT"), strings.HasPrefix(upper, "DELETE"):
		verb := strings.Fields(upper)[0]
		if verb == "INSERT" {
			verb = "INSERT 0"
		}
		return []pgproto3.BackendMessage{&pgproto3.CommandComplete{CommandTag: []byte(verb + " 1")}}, nil
	case strings.HasPrefix(upper, "NOTIFY"):
		return []pgproto3.BackendMessage{
			&pgproto3.NotificationResponse{PID: 1, Channel: "ch", Payload: "p"},
			&pgproto3.CommandComplete{CommandTag: []byte("NOTIFY")},
		}, nil
	case upper == "":
		return []pgproto3.BackendMessage{&pgproto3.EmptyQueryResponse{}}, nil
	default:
		return row("SELECT 1"), nil
	}
}

func rowDesc() *pgproto3.RowDescription {
	return &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("x"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}}}
}

// returnsRows mirrors run: everything except transaction control, DML and
// NOTIFY produces one row.
func returnsRows(q string) bool {
	u := strings.ToUpper(strings.TrimSpace(q))
	if strings.Contains(q, "fence.enter") {
		return true
	}
	for _, p := range []string{"BEGIN", "COMMIT", "ROLLBACK", "UPDATE", "INSERT", "DELETE", "NOTIFY"} {
		if strings.HasPrefix(u, p) {
			return false
		}
	}
	return u != ""
}

func (f *fakePG) String() string {
	return fmt.Sprintf("fakePG(%d messages)", len(f.log()))
}
