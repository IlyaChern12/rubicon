package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Validate checks the whole configuration and reports every problem at
// once, each prefixed with the YAML path of the field.
func (c Config) Validate() error {
	var v validator

	v.check(c.GatewayID != "", "gateway_id", "must not be empty")

	ls := c.Listeners
	v.addr("listeners.redis.addr", ls.Redis.Addr)
	v.addr("listeners.postgres.addr", ls.Postgres.Addr)
	v.addr("listeners.ops.addr", ls.Ops.Addr)
	v.check(ls.Redis.Addr != ls.Postgres.Addr && ls.Redis.Addr != ls.Ops.Addr && ls.Postgres.Addr != ls.Ops.Addr,
		"listeners", "redis, postgres and ops must listen on different addresses")
	v.check(!ls.Ops.ProxyProtocol, "listeners.ops.proxy_protocol", "is not supported on the ops listener")

	r := c.Upstream.Redis
	switch r.Mode {
	case RedisModeDirect:
		v.check(len(r.Addrs) == 1, "upstream.redis.addrs", "direct mode needs exactly one address")
	case RedisModeSentinel:
		v.check(len(r.Addrs) > 0, "upstream.redis.addrs", "sentinel mode needs at least one Sentinel address")
		v.check(r.MasterName != "", "upstream.redis.master_name", "must not be empty in sentinel mode")
	default:
		v.fail("upstream.redis.mode", fmt.Sprintf("%q is not direct or sentinel", r.Mode))
	}
	for i, a := range r.Addrs {
		v.hostPort(fmt.Sprintf("upstream.redis.addrs[%d]", i), a)
	}
	v.positive("upstream.redis.dial_timeout", r.DialTimeout)
	v.positive("upstream.redis.generation_poll_interval", r.GenerationPollInterval)

	p := c.Upstream.Postgres
	v.hostPort("upstream.postgres.addr", p.Addr)
	v.check(p.Database != "", "upstream.postgres.database", "must not be empty")
	v.check(p.ServiceUser != "", "upstream.postgres.service_user", "must not be empty")
	v.positive("upstream.postgres.dial_timeout", p.DialTimeout)
	switch p.TLSMode {
	case "disable", "require", "verify-ca", "verify-full":
	default:
		v.fail("upstream.postgres.tls_mode", fmt.Sprintf("%q is not disable, require, verify-ca or verify-full", p.TLSMode))
	}

	id := c.ClientIdentity
	switch id.Mode {
	case IdentitySidecar:
		v.check(id.ClientID != "", "client_identity.client_id",
			"must be set in sidecar mode (or set "+contracts.EnvClientID+")")
		// A PROXY header in sidecar mode would let the source address compete
		// with the pod name as the client identity.
		v.check(!ls.Redis.ProxyProtocol && !ls.Postgres.ProxyProtocol, "listeners",
			"proxy_protocol must be false in sidecar mode")
	case IdentityProxyProtocol:
		v.check(len(id.TrustedProxies) > 0, "client_identity.trusted_proxies",
			"proxy-protocol mode needs at least one trusted CIDR")
		v.check(ls.Redis.ProxyProtocol && ls.Postgres.ProxyProtocol, "listeners",
			"proxy-protocol mode needs proxy_protocol: true on the redis and postgres listeners")
	default:
		v.fail("client_identity.mode", fmt.Sprintf("%q is not sidecar or proxy-protocol", id.Mode))
	}
	for i, cidr := range id.TrustedProxies {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			v.fail(fmt.Sprintf("client_identity.trusted_proxies[%d]", i), fmt.Sprintf("%q is not a CIDR", cidr))
		}
	}

	d := c.Defaults
	v.check(d.Mode.Valid(), "defaults.mode", fmt.Sprintf("%q is not observe or protect", d.Mode))
	v.check(d.LockStrategy.Valid(), "defaults.lock_strategy", fmt.Sprintf("%q is not row or advisory", d.LockStrategy))
	v.check(d.TTL.Epsilon > 0 && d.TTL.Epsilon < 1, "defaults.ttl.epsilon", "must be in (0, 1)")
	v.positive("defaults.ttl.min_ttl", d.TTL.MinTTL)
	v.check(d.TTL.MaxTTL >= d.TTL.MinTTL, "defaults.ttl.max_ttl", "must not be less than min_ttl")

	l := c.Limits
	v.check(l.MaxConnections > 0, "limits.max_connections", "must be positive")
	v.check(l.MaxMessageBytes >= 1<<10 && l.MaxMessageBytes <= 1<<30, "limits.max_message_bytes", "must be between 1 KiB and 1 GiB")
	v.check(l.MaxPipeline > 0, "limits.max_pipeline", "must be positive")
	v.positive("limits.handshake_timeout", l.HandshakeTimeout)
	v.positive("limits.idle_timeout", l.IdleTimeout)
	v.positive("limits.upstream_timeout", l.UpstreamTimeout)
	v.positive("limits.shutdown_timeout", l.ShutdownTimeout)
	v.positive("limits.precommit_deadline", l.PrecommitDeadline)

	t := c.Telemetry
	v.check(t.LogFormat == LogJSON || t.LogFormat == LogText, "telemetry.log_format", fmt.Sprintf("%q is not json or text", t.LogFormat))
	v.check(t.TraceSampleRatio >= 0 && t.TraceSampleRatio <= 1, "telemetry.trace_sample_ratio", "must be in [0, 1]")
	v.check(t.ServiceName != "", "telemetry.service_name", "must not be empty")
	if t.OTLPEndpoint != "" {
		v.hostPort("telemetry.otlp_endpoint", t.OTLPEndpoint)
	}

	if len(v.errs) > 0 {
		return fmt.Errorf("config: invalid: %w", errors.Join(v.errs...))
	}
	return nil
}

type validator struct {
	errs []error
}

func (v *validator) fail(field, msg string) {
	v.errs = append(v.errs, fmt.Errorf("%s: %s", field, msg))
}

func (v *validator) check(ok bool, field, msg string) {
	if !ok {
		v.fail(field, msg)
	}
}

func (v *validator) positive(field string, d time.Duration) {
	v.check(d > 0, field, "must be a positive duration")
}

// addr accepts listen addresses: the host may be empty and port 0 picks a
// free port.
func (v *validator) addr(field, a string) {
	_, port, err := net.SplitHostPort(a)
	if err != nil || !validPort(port, 0) {
		v.fail(field, fmt.Sprintf("%q is not host:port", a))
	}
}

// hostPort requires a host and a non-zero port.
func (v *validator) hostPort(field, a string) {
	host, port, err := net.SplitHostPort(a)
	if err != nil || host == "" || !validPort(port, 1) {
		v.fail(field, fmt.Sprintf("%q is not host:port", a))
	}
}

func validPort(s string, minPort uint64) bool {
	n, err := strconv.ParseUint(s, 10, 16)
	return err == nil && n >= minPort
}
