package pgproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// Upstream is an authenticated connection to PgBouncer or PostgreSQL that
// is idle and ready for queries.
type Upstream struct {
	Conn              net.Conn
	PID               uint32
	SecretKey         []byte
	ParameterStatuses map[string]string
	TxStatus          byte
}

// Connector opens upstream connections for client sessions.
type Connector interface {
	// Connect logs in as user to database and passes params as startup
	// parameters.
	Connect(ctx context.Context, user, database string, params map[string]string) (*Upstream, error)
	// Cancel sends a CancelRequest for an upstream backend.
	Cancel(ctx context.Context, pid uint32, secret []byte) error
}

// PGConnector connects with pgconn and hands the raw connection over to
// the session.
type PGConnector struct {
	// Addr is host:port of PgBouncer.
	Addr        string
	Credentials BackendCredentials
	// TLS enables TLS to the upstream; nil means plain TCP.
	TLS         *tls.Config
	DialTimeout time.Duration
}

// ErrNoBackendPassword means the gateway has no backend password for the
// role, so it cannot log in on behalf of the client.
var ErrNoBackendPassword = errors.New("pgproxy: no backend password for role")

// Connect implements Connector.
func (c *PGConnector) Connect(ctx context.Context, user, database string, params map[string]string) (*Upstream, error) {
	password, ok := c.Credentials.Password(user)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrNoBackendPassword, user)
	}
	host, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return nil, fmt.Errorf("upstream address %q: %w", c.Addr, err)
	}
	// ParseConfig would read PG* environment variables for any field left
	// empty; everything that matters is set explicitly below.
	cfg, err := pgconn.ParseConfig("sslmode=disable host=" + host + " port=" + port)
	if err != nil {
		return nil, fmt.Errorf("upstream config: %w", err)
	}
	cfg.User = user
	cfg.Password = password
	cfg.Database = database
	cfg.TLSConfig = c.TLS
	cfg.Fallbacks = nil
	cfg.RuntimeParams = make(map[string]string, len(params))
	for k, v := range params {
		cfg.RuntimeParams[k] = v
	}
	if c.DialTimeout > 0 {
		cfg.ConnectTimeout = c.DialTimeout
	}
	pc, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect upstream: %w", err)
	}
	if err := pc.SyncConn(ctx); err != nil {
		_ = pc.Close(ctx)
		return nil, fmt.Errorf("sync upstream: %w", err)
	}
	hj, err := pc.Hijack()
	if err != nil {
		_ = pc.Close(ctx)
		return nil, fmt.Errorf("hijack upstream: %w", err)
	}
	return &Upstream{
		Conn:              hj.Conn,
		PID:               hj.PID,
		SecretKey:         hj.SecretKey,
		ParameterStatuses: hj.ParameterStatuses,
		TxStatus:          hj.TxStatus,
	}, nil
}

// Cancel implements Connector. The request goes over plain TCP:
// PgBouncer and PostgreSQL accept unencrypted cancel requests.
func (c *PGConnector) Cancel(ctx context.Context, pid uint32, secret []byte) error {
	d := net.Dialer{Timeout: c.DialTimeout}
	conn, err := d.DialContext(ctx, "tcp", c.Addr)
	if err != nil {
		return fmt.Errorf("dial for cancel: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	msg, err := (&pgproto3.CancelRequest{ProcessID: pid, SecretKey: secret}).Encode(nil)
	if err != nil {
		return fmt.Errorf("encode cancel: %w", err)
	}
	if _, err := conn.Write(msg); err != nil {
		return fmt.Errorf("send cancel: %w", err)
	}
	// The server closes the connection after processing the request.
	var b [1]byte
	_, _ = conn.Read(b[:])
	return nil
}
