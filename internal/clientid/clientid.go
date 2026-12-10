// Package clientid derives the ClientID of a connection (docs/contracts.md,
// section 5). Both listeners of a gateway use the same Resolver, so a
// service gets one ClientID for its Redis and its PostgreSQL sessions.
package clientid

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/proxyproto"
)

// Mode selects where the ClientID comes from.
type Mode string

// Modes.
const (
	// ModeSidecar gives every connection the configured ID: the gateway
	// runs next to one pod and is reachable only from it.
	ModeSidecar Mode = "sidecar"
	// ModeProxyProtocol takes the source address from the PROXY header that
	// HAProxy prepends; the port is dropped, as one client opens many
	// connections.
	ModeProxyProtocol Mode = "proxy-protocol"
)

// maxIDLen bounds a configured ID. fence.enter stores it in fence_state and
// fence.via, so it has to stay short and printable.
const maxIDLen = 128

// Options configure New.
type Options struct {
	Mode Mode
	// ID is the sidecar ClientID, usually the pod name from RUBICON_CLIENT_ID.
	ID string
	// TrustedProxies are the networks allowed to send PROXY headers.
	TrustedProxies []string
	// HeaderTimeout bounds reading the PROXY header. Zero means 5 seconds.
	HeaderTimeout time.Duration
}

// Resolver derives ClientIDs for one gateway process.
type Resolver struct {
	mode  Mode
	id    contracts.ClientID
	proxy proxyproto.Config
}

// New validates opts and returns a Resolver.
func New(opts Options) (*Resolver, error) {
	r := &Resolver{mode: opts.Mode}
	switch opts.Mode {
	case ModeSidecar:
		id, err := Normalize(opts.ID)
		if err != nil {
			return nil, err
		}
		r.id = id
	case ModeProxyProtocol:
		if len(opts.TrustedProxies) == 0 {
			return nil, errors.New("clientid: proxy-protocol mode needs trusted proxies")
		}
		nets, err := proxyproto.ParsePrefixes(opts.TrustedProxies)
		if err != nil {
			return nil, fmt.Errorf("clientid: %w", err)
		}
		r.proxy = proxyproto.Config{Trusted: nets, Timeout: opts.HeaderTimeout}
	default:
		return nil, fmt.Errorf("clientid: unknown mode %q", opts.Mode)
	}
	return r, nil
}

// Mode returns the mode of the resolver.
func (r *Resolver) Mode() Mode { return r.mode }

// ProxyProtocol returns the PROXY header settings, or nil in sidecar mode.
// The PostgreSQL proxy reads the header itself and needs them.
func (r *Resolver) ProxyProtocol() *proxyproto.Config {
	if r.mode != ModeProxyProtocol {
		return nil
	}
	c := r.proxy
	return &c
}

// ClientID returns the ClientID of a connection whose PROXY header, if any,
// has already been consumed: in proxy-protocol mode conn.RemoteAddr is the
// address from the header. It implements pgproxy.ClientIDResolver.
func (r *Resolver) ClientID(conn net.Conn) (contracts.ClientID, error) {
	if r.mode == ModeSidecar {
		return r.id, nil
	}
	return FromAddr(conn.RemoteAddr())
}

// Identify reads the PROXY header in proxy-protocol mode and returns the
// ClientID together with the connection to use from then on. It has the
// signature of redisproxy.ClientIdentifier.
func (r *Resolver) Identify(conn net.Conn) (contracts.ClientID, net.Conn, error) {
	if r.mode == ModeSidecar {
		return r.id, conn, nil
	}
	wrapped, h, err := r.proxy.Accept(conn)
	if err != nil {
		return "", conn, fmt.Errorf("clientid: %w", err)
	}
	if h.Local {
		// HAProxy health checks send LOCAL; they carry no client.
		return "", wrapped, errors.New("clientid: PROXY LOCAL header carries no client address")
	}
	id, err := FromAddr(wrapped.RemoteAddr())
	if err != nil {
		return "", wrapped, err
	}
	return id, wrapped, nil
}

// FromAddr turns a source address into a ClientID: the IP without port and
// zone, IPv4-mapped IPv6 addresses written as IPv4, IPv6 in the canonical
// RFC 5952 form. Every listener uses it, so ::ffff:10.0.0.7 on one and
// 10.0.0.7 on the other give the same ID.
func FromAddr(addr net.Addr) (contracts.ClientID, error) {
	if addr == nil {
		return "", errors.New("clientid: connection has no remote address")
	}
	var ip netip.Addr
	switch a := addr.(type) {
	case *net.TCPAddr:
		ap := a.AddrPort()
		ip = ap.Addr()
	default:
		ap, err := netip.ParseAddrPort(addr.String())
		if err != nil {
			parsed, perr := netip.ParseAddr(addr.String())
			if perr != nil {
				return "", fmt.Errorf("clientid: address %q: %w", addr.String(), err)
			}
			ip = parsed
		} else {
			ip = ap.Addr()
		}
	}
	if !ip.IsValid() {
		return "", fmt.Errorf("clientid: address %q is not an IP", addr.String())
	}
	return contracts.ClientID(ip.Unmap().WithZone("").String()), nil
}

// Normalize checks a configured sidecar ID: non-empty after trimming,
// printable ASCII without spaces, at most 128 bytes. Pod names always pass.
func Normalize(id string) (contracts.ClientID, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("clientid: sidecar mode needs %s", contracts.EnvClientID)
	}
	if len(id) > maxIDLen {
		return "", fmt.Errorf("clientid: id is longer than %d bytes", maxIDLen)
	}
	for i := range len(id) {
		if c := id[i]; c <= ' ' || c > '~' || c == '|' {
			return "", fmt.Errorf("clientid: id %q has a character outside printable ASCII or '|'", id)
		}
	}
	return contracts.ClientID(id), nil
}
