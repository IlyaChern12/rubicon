package proxyproto

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Errors returned by Read and Accept.
var (
	// ErrNoHeader means the stream does not start with a PROXY header.
	ErrNoHeader = errors.New("proxyproto: no PROXY header")
	// ErrInvalid means the header is malformed or exceeds the limits.
	ErrInvalid = errors.New("proxyproto: invalid header")
	// ErrUntrusted means the peer is not allowed to send PROXY headers.
	ErrUntrusted = errors.New("proxyproto: peer is not a trusted proxy")
)

// v2Signature starts every PROXY protocol v2 header.
var v2Signature = []byte("\r\n\r\n\x00\r\nQUIT\n")

const (
	v1MaxLen = 107
	// MaxV2Payload bounds the address block and TLVs of a v2 header.
	// HAProxy sends well under 1 KiB even with TLS TLVs.
	MaxV2Payload = 4096
)

// Header is a parsed PROXY header.
type Header struct {
	Version int
	// Local is set for the v2 LOCAL command and the v1 UNKNOWN family: the
	// connection was opened by the proxy itself (health checks) and carries
	// no client address.
	Local       bool
	Source      netip.AddrPort
	Destination netip.AddrPort
}

// Read parses a v1 or v2 header from r. It consumes exactly the header.
func Read(r *bufio.Reader) (Header, error) {
	sig, err := r.Peek(len(v2Signature))
	if err == nil && bytes.Equal(sig, v2Signature) {
		return readV2(r)
	}
	pfx, err := r.Peek(6)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, bufio.ErrBufferFull) {
			return Header{}, ErrNoHeader
		}
		return Header{}, fmt.Errorf("proxyproto: read: %w", err)
	}
	if string(pfx) == "PROXY " {
		return readV1(r)
	}
	return Header{}, ErrNoHeader
}

func readV2(r *bufio.Reader) (Header, error) {
	var fixed [16]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return Header{}, fmt.Errorf("%w: short v2 header: %w", ErrInvalid, err)
	}
	verCmd, fam := fixed[12], fixed[13]
	if verCmd>>4 != 2 {
		return Header{}, fmt.Errorf("%w: version %d", ErrInvalid, verCmd>>4)
	}
	n := int(binary.BigEndian.Uint16(fixed[14:16]))
	if n > MaxV2Payload {
		return Header{}, fmt.Errorf("%w: payload %d bytes exceeds %d", ErrInvalid, n, MaxV2Payload)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return Header{}, fmt.Errorf("%w: short v2 payload: %w", ErrInvalid, err)
	}
	h := Header{Version: 2}
	switch verCmd & 0x0f {
	case 0x0:
		h.Local = true
		return h, nil
	case 0x1:
	default:
		return Header{}, fmt.Errorf("%w: command %d", ErrInvalid, verCmd&0x0f)
	}
	switch fam >> 4 {
	case 0x1:
		if len(payload) < 12 {
			return Header{}, fmt.Errorf("%w: short IPv4 address block", ErrInvalid)
		}
		src := netip.AddrFrom4([4]byte(payload[0:4]))
		dst := netip.AddrFrom4([4]byte(payload[4:8]))
		h.Source = netip.AddrPortFrom(src, binary.BigEndian.Uint16(payload[8:10]))
		h.Destination = netip.AddrPortFrom(dst, binary.BigEndian.Uint16(payload[10:12]))
	case 0x2:
		if len(payload) < 36 {
			return Header{}, fmt.Errorf("%w: short IPv6 address block", ErrInvalid)
		}
		src := netip.AddrFrom16([16]byte(payload[0:16])).Unmap()
		dst := netip.AddrFrom16([16]byte(payload[16:32])).Unmap()
		h.Source = netip.AddrPortFrom(src, binary.BigEndian.Uint16(payload[32:34]))
		h.Destination = netip.AddrPortFrom(dst, binary.BigEndian.Uint16(payload[34:36]))
	default:
		// AF_UNSPEC and AF_UNIX carry no address usable as a client identity.
		h.Local = true
	}
	return h, nil
}

func readV1(r *bufio.Reader) (Header, error) {
	var line []byte
	for len(line) < v1MaxLen {
		b, err := r.ReadByte()
		if err != nil {
			return Header{}, fmt.Errorf("%w: short v1 header: %w", ErrInvalid, err)
		}
		line = append(line, b)
		if b == '\n' {
			break
		}
	}
	if !bytes.HasSuffix(line, []byte("\r\n")) {
		return Header{}, fmt.Errorf("%w: v1 header longer than %d bytes", ErrInvalid, v1MaxLen)
	}
	fields := strings.Split(string(line[:len(line)-2]), " ")
	if len(fields) >= 2 && fields[1] == "UNKNOWN" {
		return Header{Version: 1, Local: true}, nil
	}
	if len(fields) != 6 {
		return Header{}, fmt.Errorf("%w: v1 header has %d fields", ErrInvalid, len(fields))
	}
	src, err := parseV1Addr(fields[1], fields[2], fields[4])
	if err != nil {
		return Header{}, err
	}
	dst, err := parseV1Addr(fields[1], fields[3], fields[5])
	if err != nil {
		return Header{}, err
	}
	return Header{Version: 1, Source: src, Destination: dst}, nil
}

func parseV1Addr(family, addr, port string) (netip.AddrPort, error) {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: address %q", ErrInvalid, addr)
	}
	switch {
	case family == "TCP4" && ip.Is4():
	case family == "TCP6" && ip.Is6():
	default:
		return netip.AddrPort{}, fmt.Errorf("%w: address %q does not match %s", ErrInvalid, addr, family)
	}
	// Leading zeros and signs are not allowed by the spec.
	if port == "" || (len(port) > 1 && port[0] == '0') || port[0] < '0' || port[0] > '9' {
		return netip.AddrPort{}, fmt.Errorf("%w: port %q", ErrInvalid, port)
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: port %q", ErrInvalid, port)
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(p)), nil
}

// Config controls Accept.
type Config struct {
	// Trusted are the networks allowed to send PROXY headers. Connections
	// from other peers are refused.
	Trusted []netip.Prefix
	// Timeout bounds reading the header. Zero means 5 seconds.
	Timeout time.Duration
}

// ParsePrefixes parses CIDRs or single addresses.
func ParsePrefixes(cidrs []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, s := range cidrs {
		if !strings.Contains(s, "/") {
			ip, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("proxyproto: trusted proxy %q: %w", s, err)
			}
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("proxyproto: trusted proxy %q: %w", s, err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// trusted reports whether addr belongs to one of the trusted networks.
func (c Config) trusted(addr net.Addr) bool {
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	for _, p := range c.Trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Accept reads the PROXY header from a freshly accepted connection. The
// returned connection reports the client address from the header as its
// RemoteAddr. A LOCAL header keeps the proxy's own address.
func (c Config) Accept(conn net.Conn) (*Conn, Header, error) {
	if !c.trusted(conn.RemoteAddr()) {
		return nil, Header{}, fmt.Errorf("%w: %s", ErrUntrusted, conn.RemoteAddr())
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, Header{}, fmt.Errorf("proxyproto: set deadline: %w", err)
	}
	br := bufio.NewReaderSize(conn, 512)
	h, err := Read(br)
	if err != nil {
		return nil, Header{}, err
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, Header{}, fmt.Errorf("proxyproto: clear deadline: %w", err)
	}
	wrapped := &Conn{Conn: conn, r: br, remote: conn.RemoteAddr()}
	if !h.Local {
		wrapped.remote = net.TCPAddrFromAddrPort(h.Source)
	}
	return wrapped, h, nil
}

// Conn is a connection whose PROXY header has been consumed.
type Conn struct {
	net.Conn
	r      *bufio.Reader
	remote net.Addr
}

// Read reads from the bytes that followed the header.
func (c *Conn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// RemoteAddr returns the client address from the header.
func (c *Conn) RemoteAddr() net.Addr {
	return c.remote
}
