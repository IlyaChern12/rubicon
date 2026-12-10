package pgproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/proxyproto"
)

func TestMsgReaderLimits(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{'Q', 0, 0, 0, 100})
	if _, _, err := newMsgReader(&buf, 10).next(); !errors.Is(err, errMessageTooLarge) {
		t.Errorf("too large: %v", err)
	}
	buf.Reset()
	buf.Write([]byte{'Q', 0, 0, 0, 2})
	if _, _, err := newMsgReader(&buf, 10).next(); !errors.Is(err, errBadLength) {
		t.Errorf("bad length: %v", err)
	}
	buf.Reset()
	buf.Write([]byte{'Q', 0, 0, 0, 10, 'a'})
	if _, _, err := newMsgReader(&buf, 0).next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("short body: %v", err)
	}
	buf.Reset()
	buf.Write([]byte{0, 0, 0, 3})
	if _, err := newMsgReader(&buf, 0).startup(); !errors.Is(err, errBadLength) {
		t.Errorf("short startup: %v", err)
	}
	buf.Reset()
	buf.Write([]byte{0, 0, 0, 20, 0, 3})
	if _, err := newMsgReader(&buf, 0).startup(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated startup: %v", err)
	}
	if _, ok := cstrings([]byte("abc"), 1); ok {
		t.Error("unterminated cstring accepted")
	}
}

func TestParseStartup(t *testing.T) {
	body := []byte("user\x00app\x00_pq_.x\x001\x00database\x00db\x00\x00")
	params, unrec, err := parseStartup(body)
	if err != nil || params["user"] != "app" || params["database"] != "db" || len(unrec) != 1 {
		t.Errorf("params %v unrecognized %v err %v", params, unrec, err)
	}
	for _, bad := range [][]byte{[]byte("user\x00app"), []byte("user\x00app\x00"), []byte("user\x00app\x00\x00x")} {
		if _, _, err := parseStartup(bad); err == nil {
			t.Errorf("parseStartup(%q) succeeded", bad)
		}
	}
}

// rawStartup opens a TCP connection and runs fn against the raw protocol.
func rawStartup(t *testing.T, e *unitEnv, fn func(c net.Conn, r *rawReader)) {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	br := bufio.NewReader(c)
	fn(c, &rawReader{Reader: br, fe: pgproto3.NewFrontend(br, io.Discard)})
}

// rawReader reads single bytes (SSL answers) before switching to typed
// messages; one Frontend is kept because it buffers ahead.
type rawReader struct {
	*bufio.Reader
	fe *pgproto3.Frontend
}

func startupPacket(code uint32, params ...string) []byte {
	b := binary.BigEndian.AppendUint32(make([]byte, 4), code)
	for _, p := range params {
		b = append(append(b, p...), 0)
	}
	if len(params) > 0 {
		b = append(b, 0)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}

func readBackend(t *testing.T, r *rawReader) pgproto3.BackendMessage {
	t.Helper()
	msg, err := r.fe.Receive()
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return msg
}

func TestStartupEdgeCases(t *testing.T) {
	e := startUnit(t)

	t.Run("ssl and gss refused, then fatal for missing user", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			for _, code := range []uint32{codeSSL, codeGSSENC} {
				_, _ = c.Write(startupPacket(code))
				b, err := r.ReadByte()
				if err != nil || b != 'N' {
					t.Fatalf("answer to %d: %q %v", code, b, err)
				}
			}
			_, _ = c.Write(startupPacket(protocolV3_0, "database", "app"))
			if er, ok := readBackend(t, r).(*pgproto3.ErrorResponse); !ok || er.Code != "28000" {
				t.Errorf("missing user: %#v", er)
			}
		})
	})

	t.Run("newer minor version is negotiated down", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			_, _ = c.Write(startupPacket(protocolV3_0|2, "user", "app", "_pq_.ext", "1"))
			if n, ok := readBackend(t, r).(*pgproto3.NegotiateProtocolVersion); !ok || n.NewestMinorProtocol != 0 || len(n.UnrecognizedOptions) != 1 {
				t.Errorf("negotiate: %#v", n)
			}
			if _, ok := readBackend(t, r).(*pgproto3.AuthenticationSASL); !ok {
				t.Error("no SASL request after negotiation")
			}
		})
	})

	t.Run("replication refused", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			_, _ = c.Write(startupPacket(protocolV3_0, "user", "app", "replication", "database"))
			if er, ok := readBackend(t, r).(*pgproto3.ErrorResponse); !ok || er.Code != "0A000" {
				t.Errorf("replication: %#v", er)
			}
		})
	})

	t.Run("unknown protocol", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			_, _ = c.Write(startupPacket(2 << 16))
			if er, ok := readBackend(t, r).(*pgproto3.ErrorResponse); !ok || er.Code != "0A000" {
				t.Errorf("protocol 2: %#v", er)
			}
		})
	})

	t.Run("data after SSLRequest", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			_, _ = c.Write(append(startupPacket(codeSSL), startupPacket(protocolV3_0, "user", "app")...))
			if _, err := r.ReadByte(); err == nil {
				t.Error("gateway answered an SSLRequest followed by plain data")
			}
		})
	})

	t.Run("wrong SASL mechanism", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			_, _ = c.Write(startupPacket(protocolV3_0, "user", "app"))
			readBackend(t, r)
			msg, _ := (&pgproto3.SASLInitialResponse{AuthMechanism: "PLAIN", Data: []byte("x")}).Encode(nil)
			_, _ = c.Write(msg)
			if er, ok := readBackend(t, r).(*pgproto3.ErrorResponse); !ok || er.Code != "28P01" {
				t.Errorf("mechanism: %#v", er)
			}
		})
	})

	t.Run("cancel for unknown key is ignored", func(t *testing.T) {
		rawStartup(t, e, func(c net.Conn, r *rawReader) {
			msg, _ := (&pgproto3.CancelRequest{ProcessID: 1, SecretKey: []byte{9, 9, 9, 9}}).Encode(nil)
			_, _ = c.Write(msg)
			if _, err := r.ReadByte(); err == nil {
				t.Error("cancel request got an answer")
			}
		})
	})
}

func TestTLSToClient(t *testing.T) {
	cert := selfSigned(t)
	e := startUnit(t, func(c *Config) {
		c.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	})
	c, err := e.dialDSN("postgres://app:secret@" + e.addr + "/app?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	if _, err := c.Exec(ctxShort(t), "SELECT 1").ReadAll(); err != nil {
		t.Fatal(err)
	}
}

func TestProxyProtocolListener(t *testing.T) {
	trusted, _ := proxyproto.ParsePrefixes([]string{"127.0.0.1"})
	e := startUnit(t, func(c *Config) {
		c.ProxyProtocol = &proxyproto.Config{Trusted: trusted, Timeout: time.Second}
		c.ClientID = SourceIPClientID{}
	})
	e.epochs.set("10.9.8.7", contracts.EpochSet{"lock:x": {Generation: 1, Counter: 1}})
	cfg, err := pgconnConfig("postgres://app:secret@" + e.addr + "/app?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		_, err = conn.Write([]byte("PROXY TCP4 10.9.8.7 127.0.0.1 40000 6433\r\n"))
		return conn, err
	}
	c, err := connectConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	if _, err := c.Exec(ctxShort(t), "SELECT 1").ReadAll(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range e.fake.log() {
		if strings.Contains(m, `fence.enter('10.9.8.7','{\"lock:x\":\"1:1\"}'`) {
			found = true
		}
	}
	if !found {
		t.Errorf("client id from PROXY header not used: %v", e.fake.log())
	}
	if _, err := e.dial("app", "secret"); err == nil {
		t.Error("connection without PROXY header accepted")
	}
}

func TestDesyncEndsSession(t *testing.T) {
	s := &session{}
	if err := s.desync(&slot{kind: slotParse}, 'D'); !errors.Is(err, errUnexpected) {
		t.Errorf("desync: %v", err)
	}
	if !expect('1', slotParse) || expect('1', slotBind) || expect('3', slotExecute) {
		t.Error("expect")
	}
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "rubicon-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func pgconnConfig(dsn string) (*pgconn.Config, error) {
	return pgconn.ParseConfig(dsn)
}

func connectConfig(cfg *pgconn.Config) (*pgconn.PgConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pgconn.ConnectConfig(ctx, cfg)
}

func (e *unitEnv) dialDSN(dsn string) (*pgconn.PgConn, error) {
	cfg, err := pgconnConfig(dsn)
	if err != nil {
		return nil, err
	}
	return connectConfig(cfg)
}
