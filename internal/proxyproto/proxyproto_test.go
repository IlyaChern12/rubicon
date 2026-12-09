package proxyproto

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

// v2 builds a PROXY v2 header.
func v2(cmd, fam byte, addrs, tlvs []byte) []byte {
	b := append([]byte{}, v2Signature...)
	b = append(b, 0x20|cmd, fam)
	b = binary.BigEndian.AppendUint16(b, uint16(len(addrs)+len(tlvs)))
	b = append(b, addrs...)
	return append(b, tlvs...)
}

func ipv4Block(src, dst string, sp, dp uint16) []byte {
	s := netip.MustParseAddr(src).As4()
	d := netip.MustParseAddr(dst).As4()
	b := append([]byte{}, s[:]...)
	b = append(b, d[:]...)
	b = binary.BigEndian.AppendUint16(b, sp)
	return binary.BigEndian.AppendUint16(b, dp)
}

func ipv6Block(src, dst string, sp, dp uint16) []byte {
	s := netip.MustParseAddr(src).As16()
	d := netip.MustParseAddr(dst).As16()
	b := append([]byte{}, s[:]...)
	b = append(b, d[:]...)
	b = binary.BigEndian.AppendUint16(b, sp)
	return binary.BigEndian.AppendUint16(b, dp)
}

func TestRead(t *testing.T) {
	tests := []struct {
		name    string
		in      []byte
		want    Header
		wantErr error
	}{
		{
			name: "v2 tcp4",
			in:   v2(1, 0x11, ipv4Block("10.0.0.7", "10.0.0.1", 40000, 6433), nil),
			want: Header{
				Version:     2,
				Source:      netip.MustParseAddrPort("10.0.0.7:40000"),
				Destination: netip.MustParseAddrPort("10.0.0.1:6433"),
			},
		},
		{
			name: "v2 tcp6 with tlv",
			in:   v2(1, 0x21, ipv6Block("fd00::7", "fd00::1", 1, 2), []byte{0x04, 0x00, 0x01, 0xaa}),
			want: Header{
				Version:     2,
				Source:      netip.MustParseAddrPort("[fd00::7]:1"),
				Destination: netip.MustParseAddrPort("[fd00::1]:2"),
			},
		},
		{
			name: "v2 v4-mapped address is unmapped",
			in:   v2(1, 0x21, ipv6Block("::ffff:10.1.2.3", "::ffff:10.0.0.1", 5, 6), nil),
			want: Header{
				Version:     2,
				Source:      netip.MustParseAddrPort("10.1.2.3:5"),
				Destination: netip.MustParseAddrPort("10.0.0.1:6"),
			},
		},
		{name: "v2 local", in: v2(0, 0x00, nil, nil), want: Header{Version: 2, Local: true}},
		{name: "v2 unix", in: v2(1, 0x31, make([]byte, 216), nil), want: Header{Version: 2, Local: true}},
		{name: "v2 bad command", in: v2(7, 0x11, ipv4Block("1.1.1.1", "2.2.2.2", 1, 2), nil), wantErr: ErrInvalid},
		{name: "v2 short ipv4", in: v2(1, 0x11, make([]byte, 6), nil), wantErr: ErrInvalid},
		{name: "v2 short ipv6", in: v2(1, 0x21, make([]byte, 12), nil), wantErr: ErrInvalid},
		{name: "v2 truncated payload", in: v2(1, 0x11, ipv4Block("1.1.1.1", "2.2.2.2", 1, 2), nil)[:20], wantErr: ErrInvalid},
		{
			name: "v2 bad version",
			in: func() []byte {
				b := v2(1, 0x11, ipv4Block("1.1.1.1", "2.2.2.2", 1, 2), nil)
				b[12] = 0x11
				return b
			}(),
			wantErr: ErrInvalid,
		},
		{
			name: "v2 payload over limit",
			in: func() []byte {
				b := append([]byte{}, v2Signature...)
				b = append(b, 0x21, 0x11)
				return binary.BigEndian.AppendUint16(b, MaxV2Payload+1)
			}(),
			wantErr: ErrInvalid,
		},
		{
			name: "v1 tcp4",
			in:   []byte("PROXY TCP4 192.168.0.5 10.0.0.1 56324 6433\r\n"),
			want: Header{
				Version:     1,
				Source:      netip.MustParseAddrPort("192.168.0.5:56324"),
				Destination: netip.MustParseAddrPort("10.0.0.1:6433"),
			},
		},
		{
			name: "v1 tcp6",
			in:   []byte("PROXY TCP6 fd00::5 fd00::1 1 65535\r\n"),
			want: Header{
				Version:     1,
				Source:      netip.MustParseAddrPort("[fd00::5]:1"),
				Destination: netip.MustParseAddrPort("[fd00::1]:65535"),
			},
		},
		{name: "v1 unknown", in: []byte("PROXY UNKNOWN\r\n"), want: Header{Version: 1, Local: true}},
		{name: "v1 family mismatch", in: []byte("PROXY TCP6 1.2.3.4 1.2.3.5 1 2\r\n"), wantErr: ErrInvalid},
		{name: "v1 bad port", in: []byte("PROXY TCP4 1.2.3.4 1.2.3.5 01 2\r\n"), wantErr: ErrInvalid},
		{name: "v1 port overflow", in: []byte("PROXY TCP4 1.2.3.4 1.2.3.5 70000 2\r\n"), wantErr: ErrInvalid},
		{name: "v1 bad address", in: []byte("PROXY TCP4 1.2.3 1.2.3.5 1 2\r\n"), wantErr: ErrInvalid},
		{name: "v1 bad destination", in: []byte("PROXY TCP4 1.2.3.4 x 1 2\r\n"), wantErr: ErrInvalid},
		{name: "v1 field count", in: []byte("PROXY TCP4 1.2.3.4\r\n"), wantErr: ErrInvalid},
		{name: "v1 no crlf", in: append([]byte("PROXY TCP4 "), bytes.Repeat([]byte("1"), 120)...), wantErr: ErrInvalid},
		{name: "v1 eof", in: []byte("PROXY TCP4 1.2.3.4"), wantErr: ErrInvalid},
		{name: "not proxy", in: []byte("\x00\x00\x00\x08\x04\xd2\x16\x2f"), wantErr: ErrNoHeader},
		{name: "empty", in: nil, wantErr: ErrNoHeader},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := bufio.NewReader(bytes.NewReader(append(tt.in, "rest"...)))
			got, err := Read(r)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			rest, _ := io.ReadAll(r)
			if string(rest) != "rest" {
				t.Errorf("header consumed too much or too little: rest %q", rest)
			}
		})
	}
}

func TestParsePrefixes(t *testing.T) {
	ps, err := ParsePrefixes([]string{"10.0.0.0/8", "192.168.1.10", "fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.0/8", "192.168.1.10/32", "fd00::/8"}
	for i, p := range ps {
		if p.String() != want[i] {
			t.Errorf("prefix %d = %s, want %s", i, p, want[i])
		}
	}
	for _, bad := range []string{"10.0.0.0/33", "nope"} {
		if _, err := ParsePrefixes([]string{bad}); err == nil {
			t.Errorf("ParsePrefixes(%q) succeeded", bad)
		}
	}
}

// pipeConn serves a fixed byte stream and reports a fixed remote address.
type pipeConn struct {
	net.Conn
	remote net.Addr
}

func (p pipeConn) RemoteAddr() net.Addr { return p.remote }

func newPipe(t *testing.T, remote string, data []byte) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	go func() {
		_, _ = client.Write(data)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return pipeConn{Conn: server, remote: net.TCPAddrFromAddrPort(netip.MustParseAddrPort(remote))}
}

func TestAccept(t *testing.T) {
	trusted, _ := ParsePrefixes([]string{"10.0.0.0/24"})
	cfg := Config{Trusted: trusted, Timeout: time.Second}

	hdr := v2(1, 0x11, ipv4Block("172.16.0.9", "10.0.0.1", 41000, 6433), nil)
	conn, h, err := cfg.Accept(newPipe(t, "10.0.0.2:5000", append(hdr, "payload"...)))
	if err != nil {
		t.Fatal(err)
	}
	if h.Source.String() != "172.16.0.9:41000" || conn.RemoteAddr().String() != "172.16.0.9:41000" {
		t.Errorf("source %s, remote %s", h.Source, conn.RemoteAddr())
	}
	rest := make([]byte, len("payload"))
	if _, err := io.ReadFull(conn, rest); err != nil || string(rest) != "payload" {
		t.Errorf("rest %q, %v", rest, err)
	}

	local, _, err := cfg.Accept(newPipe(t, "10.0.0.2:5001", v2(0, 0, nil, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if local.RemoteAddr().String() != "10.0.0.2:5001" {
		t.Errorf("LOCAL header must keep the peer address, got %s", local.RemoteAddr())
	}

	if _, _, err := cfg.Accept(newPipe(t, "10.0.1.2:5000", hdr)); !errors.Is(err, ErrUntrusted) {
		t.Errorf("untrusted peer: err = %v", err)
	}
	if _, _, err := cfg.Accept(newPipe(t, "10.0.0.2:5000", []byte("hello world, no header at all"))); !errors.Is(err, ErrNoHeader) {
		t.Errorf("no header: err = %v", err)
	}
}

func TestAcceptTimeout(t *testing.T) {
	trusted, _ := ParsePrefixes([]string{"127.0.0.1"})
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	start := time.Now()
	_, _, err = Config{Trusted: trusted, Timeout: 50 * time.Millisecond}.Accept(sc)
	if err == nil {
		t.Fatal("Accept succeeded without a header")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("timeout not applied")
	}
}

func FuzzRead(f *testing.F) {
	f.Add(v2(1, 0x11, ipv4Block("10.0.0.7", "10.0.0.1", 40000, 6433), nil))
	f.Add(v2(1, 0x21, ipv6Block("fd00::7", "fd00::1", 1, 2), []byte{1, 0, 0}))
	f.Add(v2(0, 0, nil, nil))
	f.Add([]byte("PROXY TCP4 192.168.0.5 10.0.0.1 56324 6433\r\n"))
	f.Add([]byte("PROXY UNKNOWN\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := bufio.NewReader(bytes.NewReader(data))
		h, err := Read(r)
		if err != nil {
			return
		}
		if h.Version != 1 && h.Version != 2 {
			t.Fatalf("version %d", h.Version)
		}
		if !h.Local && !h.Source.IsValid() {
			t.Fatal("non-local header without source")
		}
	})
}
