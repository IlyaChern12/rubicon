package pgproxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
)

// fuzzSession is a session without sockets: upstream and client output go
// to io.Discard.
func fuzzSession(t testing.TB) *session {
	srv, err := New(Config{
		GatewayID: "gw", ViaSecret: []byte("k"), Auth: Userlist{},
		Upstream: &fakePG{}, ClientID: StaticClientID("c"),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(srv, nil)
	s.uw = bufio.NewWriter(io.Discard)
	s.cw = bufio.NewWriter(io.Discard)
	s.clientID = "c"
	s.sessCtx = context.Background()
	return s
}

func encodeAll(msgs ...encoder) []byte {
	var out []byte
	for _, m := range msgs {
		out, _ = m.Encode(out)
	}
	return out
}

// FuzzSessionMessages feeds arbitrary frontend messages to the client loop
// and arbitrary backend messages to the upstream loop. Errors are fine;
// panics and hangs are not.
func FuzzSessionMessages(f *testing.F) {
	f.Add(encodeAll(&pgproto3.Query{String: "BEGIN; UPDATE t SET a = 1; COMMIT"}),
		encodeAll(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")}, &pgproto3.ReadyForQuery{TxStatus: 'I'}))
	f.Add(encodeAll(
		&pgproto3.Parse{Query: "UPDATE t SET a = $1"},
		&pgproto3.Bind{Parameters: [][]byte{[]byte("1")}},
		&pgproto3.Describe{ObjectType: 'P'},
		&pgproto3.Execute{},
		&pgproto3.Close{ObjectType: 'S', Name: "x"},
		&pgproto3.Sync{},
	), encodeAll(&pgproto3.ParseComplete{}, &pgproto3.ErrorResponse{Code: "40001", Message: "rubicon: x", Detail: "{}"}, &pgproto3.ReadyForQuery{TxStatus: 'I'}))
	f.Add([]byte{'Q', 0, 0, 0, 4}, []byte{'Z', 0, 0, 0, 5, 'T'})
	f.Fuzz(func(t *testing.T, front, back []byte) {
		s := fuzzSession(t)
		s.cfg.Violations = &fakeViolations{}
		r := newMsgReader(bytes.NewReader(front), 1<<16)
		for {
			typ, body, err := r.next()
			if err != nil {
				break
			}
			if err := s.onFrontend(typ, body); err != nil {
				break
			}
		}
		br := newMsgReader(bytes.NewReader(back), 1<<16)
		for {
			typ, body, err := br.next()
			if err != nil {
				break
			}
			if err := s.onBackend(typ, body); err != nil {
				break
			}
		}
		_, _, _ = parseStartup(front)
	})
}
