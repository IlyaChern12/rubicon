package clientid

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func TestNew(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want string
	}{
		{"sidecar", Options{Mode: ModeSidecar, ID: "billing-7d9f"}, ""},
		{"sidecar trims", Options{Mode: ModeSidecar, ID: "  billing-0 \n"}, ""},
		{"sidecar without id", Options{Mode: ModeSidecar}, contracts.EnvClientID},
		{"sidecar with space", Options{Mode: ModeSidecar, ID: "pod a"}, "printable"},
		{"sidecar with pipe", Options{Mode: ModeSidecar, ID: "a|b"}, "printable"},
		{"sidecar non-ascii", Options{Mode: ModeSidecar, ID: "под"}, "printable"},
		{"sidecar too long", Options{Mode: ModeSidecar, ID: strings.Repeat("a", 129)}, "longer"},
		{"proxy", Options{Mode: ModeProxyProtocol, TrustedProxies: []string{"10.0.0.0/8", "127.0.0.1"}}, ""},
		{"proxy without networks", Options{Mode: ModeProxyProtocol}, "trusted proxies"},
		{"proxy bad network", Options{Mode: ModeProxyProtocol, TrustedProxies: []string{"10.0.0.0/33"}}, "trusted proxy"},
		{"unknown mode", Options{Mode: "header"}, "unknown mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := New(tt.opts)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if r.Mode() != tt.opts.Mode {
					t.Fatalf("mode = %q", r.Mode())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestFromAddr(t *testing.T) {
	tests := []struct {
		name string
		addr net.Addr
		want contracts.ClientID
		err  bool
	}{
		{"ipv4", &net.TCPAddr{IP: net.ParseIP("10.0.0.7"), Port: 5432}, "10.0.0.7", false},
		{"mapped ipv4", net.TCPAddrFromAddrPort(netip.MustParseAddrPort("[::ffff:10.0.0.7]:6379")), "10.0.0.7", false},
		{"ipv6 canonical", &net.TCPAddr{IP: net.ParseIP("2001:DB8:0:0:0:0:0:1"), Port: 1}, "2001:db8::1", false},
		{"ipv6 zone dropped", &net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 1, Zone: "eth0"}, "fe80::1", false},
		{"generic addr", fakeAddr("172.18.0.5:41000"), "172.18.0.5", false},
		{"generic ip only", fakeAddr("172.18.0.5"), "172.18.0.5", false},
		{"unix socket", fakeAddr("/tmp/sock"), "", true},
		{"nil", nil, "", true},
		{"tcp without ip", &net.TCPAddr{}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromAddr(tt.addr)
			if tt.err {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("FromAddr = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

type fakeAddr string

func (fakeAddr) Network() string  { return "tcp" }
func (a fakeAddr) String() string { return string(a) }

// pipeConn is one side of net.Pipe with a chosen remote address, so the
// trust check of the PROXY header sees a loopback peer.
type pipeConn struct {
	net.Conn
	remote net.Addr
}

func (c pipeConn) RemoteAddr() net.Addr { return c.remote }

var v2sig = []byte("\r\n\r\n\x00\r\nQUIT\n")

func proxyV2(src, dst netip.AddrPort, local bool) []byte {
	var b bytes.Buffer
	b.Write(v2sig)
	cmd := byte(0x21)
	if local {
		cmd = 0x20
	}
	b.WriteByte(cmd)
	if src.Addr().Is4() {
		b.WriteByte(0x11)
		_ = binary.Write(&b, binary.BigEndian, uint16(12))
		s, d := src.Addr().As4(), dst.Addr().As4()
		b.Write(s[:])
		b.Write(d[:])
	} else {
		b.WriteByte(0x21)
		_ = binary.Write(&b, binary.BigEndian, uint16(36))
		s, d := src.Addr().As16(), dst.Addr().As16()
		b.Write(s[:])
		b.Write(d[:])
	}
	_ = binary.Write(&b, binary.BigEndian, src.Port())
	_ = binary.Write(&b, binary.BigEndian, dst.Port())
	return b.Bytes()
}

// identify sends header followed by payload through a pipe and runs
// Identify on the server side.
func identify(t *testing.T, r *Resolver, header []byte, payload string) (contracts.ClientID, string, error) {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		_, _ = client.Write(append(header, payload...))
	}()
	conn := pipeConn{Conn: server, remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}}
	id, wrapped, err := r.Identify(conn)
	defer wrapped.Close()
	if err != nil {
		return id, "", err
	}
	_ = wrapped.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(wrapped, buf); err != nil {
		t.Fatalf("read payload after header: %v", err)
	}
	return id, string(buf), nil
}

func TestIdentifyProxyProtocol(t *testing.T) {
	r, err := New(Options{Mode: ModeProxyProtocol, TrustedProxies: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	dst := netip.MustParseAddrPort("172.18.0.2:6380")
	tests := []struct {
		name   string
		header []byte
		want   contracts.ClientID
		err    string
	}{
		{"ipv4", proxyV2(netip.MustParseAddrPort("172.18.0.9:41234"), dst, false), "172.18.0.9", ""},
		{"ipv6", proxyV2(netip.MustParseAddrPort("[2001:db8::7]:41234"), netip.MustParseAddrPort("[2001:db8::1]:6380"), false), "2001:db8::7", ""},
		{"v1", []byte("PROXY TCP4 172.18.0.9 172.18.0.2 41234 6380\r\n"), "172.18.0.9", ""},
		{"local", proxyV2(netip.MustParseAddrPort("172.18.0.9:41234"), dst, true), "", "LOCAL"},
		{"no header", []byte("*1\r\n$4\r\nPING\r\n"), "", "clientid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, rest, err := identify(t, r, tt.header, "*1\r\n$4\r\nPING\r\n")
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("error = %v, want containing %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if id != tt.want {
				t.Fatalf("id = %q, want %q", id, tt.want)
			}
			if rest != "*1\r\n$4\r\nPING\r\n" {
				t.Fatalf("payload after header = %q", rest)
			}
		})
	}
}

func TestIdentifyUntrustedPeer(t *testing.T) {
	r, err := New(Options{Mode: ModeProxyProtocol, TrustedProxies: []string{"10.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	header := proxyV2(netip.MustParseAddrPort("10.1.1.1:1"), netip.MustParseAddrPort("10.0.0.1:6380"), false)
	if _, _, err := identify(t, r, header, "x"); err == nil || !strings.Contains(err.Error(), "not a trusted proxy") {
		t.Fatalf("error = %v", err)
	}
}

// TestSameIDOnBothListeners checks the contract that the Redis listener
// (Identify) and the PostgreSQL listener (ClientID on a connection whose
// header pgproxy consumed) agree for one source.
func TestSameIDOnBothListeners(t *testing.T) {
	r, err := New(Options{Mode: ModeProxyProtocol, TrustedProxies: []string{"127.0.0.0/8"}})
	if err != nil {
		t.Fatal(err)
	}
	src := netip.MustParseAddrPort("[::ffff:172.18.0.9]:41234")
	redisID, _, err := identify(t, r, proxyV2(netip.MustParseAddrPort("172.18.0.9:41234"), netip.MustParseAddrPort("172.18.0.2:6380"), false), "x")
	if err != nil {
		t.Fatal(err)
	}
	pgID, err := r.ClientID(pipeConn{remote: net.TCPAddrFromAddrPort(src)})
	if err != nil {
		t.Fatal(err)
	}
	if redisID != pgID {
		t.Fatalf("redis %q != postgres %q", redisID, pgID)
	}
	if r.ProxyProtocol() == nil || len(r.ProxyProtocol().Trusted) != 1 {
		t.Fatal("proxy protocol settings must be exposed for pgproxy")
	}
}

func TestSidecar(t *testing.T) {
	r, err := New(Options{Mode: ModeSidecar, ID: "inventory-a"})
	if err != nil {
		t.Fatal(err)
	}
	if r.ProxyProtocol() != nil {
		t.Fatal("sidecar mode reads no PROXY header")
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	id, conn, err := r.Identify(server)
	if err != nil || id != "inventory-a" || conn != server {
		t.Fatalf("Identify = %q, %v, %v", id, conn, err)
	}
	if id, err := r.ClientID(server); err != nil || id != "inventory-a" {
		t.Fatalf("ClientID = %q, %v", id, err)
	}
}
