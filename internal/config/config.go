package config

import (
	"log/slog"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Config is the gateway configuration.
type Config struct {
	// GatewayID identifies the gateway replica in journal events. Defaults
	// to the host name.
	GatewayID      string         `yaml:"gateway_id"`
	Listeners      Listeners      `yaml:"listeners"`
	Upstream       Upstream       `yaml:"upstream"`
	ClientIdentity ClientIdentity `yaml:"client_identity"`
	Defaults       Defaults       `yaml:"defaults"`
	Limits         Limits         `yaml:"limits"`
	Telemetry      Telemetry      `yaml:"telemetry"`
}

// Listeners are the addresses the gateway accepts connections on.
type Listeners struct {
	Redis    Listener `yaml:"redis"`
	Postgres Listener `yaml:"postgres"`
	// Ops serves /healthz, /readyz and /metrics.
	Ops Listener `yaml:"ops"`
}

// Listener is one listening socket.
type Listener struct {
	Addr string `yaml:"addr"`
	// ProxyProtocol requires a PROXY protocol v2 header on every connection.
	ProxyProtocol bool `yaml:"proxy_protocol"`
}

// Upstream groups the storages the gateway forwards to.
type Upstream struct {
	Redis    RedisUpstream    `yaml:"redis"`
	Postgres PostgresUpstream `yaml:"postgres"`
}

// RedisMode selects how the gateway finds the Redis master.
type RedisMode string

// Redis modes.
const (
	RedisModeDirect   RedisMode = "direct"
	RedisModeSentinel RedisMode = "sentinel"
)

// RedisUpstream describes Redis or a Sentinel group.
type RedisUpstream struct {
	Mode RedisMode `yaml:"mode"`
	// Addrs are Redis addresses in direct mode and Sentinel addresses in
	// sentinel mode.
	Addrs      []string `yaml:"addrs"`
	MasterName string   `yaml:"master_name"`
	Username   string   `yaml:"username"`
	Password   Secret   `yaml:"password"`
	// SentinelPassword authenticates against Sentinel itself.
	SentinelPassword Secret        `yaml:"sentinel_password"`
	DialTimeout      time.Duration `yaml:"dial_timeout"`
	// GenerationPollInterval is how often open connections re-read
	// INFO replication. It only supplements the check of role and
	// master_replid that every new connection passes before a Lua acquire.
	GenerationPollInterval time.Duration `yaml:"generation_poll_interval"`
}

// PostgresUpstream describes PgBouncer in transaction mode and the
// credentials the gateway uses for its own service calls.
type PostgresUpstream struct {
	Addr     string `yaml:"addr"`
	Database string `yaml:"database"`
	// ServiceUser and ServicePassword are the rubicon_gateway credentials
	// for fence.next_generation.
	ServiceUser     string        `yaml:"service_user"`
	ServicePassword Secret        `yaml:"service_password"`
	DialTimeout     time.Duration `yaml:"dial_timeout"`
	// TLSMode is passed to the upstream as sslmode.
	TLSMode string `yaml:"tls_mode"`
}

// IdentityMode selects how the gateway learns the ClientID.
type IdentityMode string

// Identity modes.
const (
	IdentitySidecar       IdentityMode = "sidecar"
	IdentityProxyProtocol IdentityMode = "proxy-protocol"
)

// ClientIdentity configures the source of contracts.ClientID.
type ClientIdentity struct {
	Mode IdentityMode `yaml:"mode"`
	// ClientID is required in sidecar mode. RUBICON_CLIENT_ID overrides it.
	ClientID string `yaml:"client_id"`
	// TrustedProxies are CIDRs allowed to send PROXY protocol headers.
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// Defaults apply to mappings that do not set their own values.
type Defaults struct {
	Mode         contracts.Mode         `yaml:"mode"`
	LockStrategy contracts.LockStrategy `yaml:"lock_strategy"`
	TTL          TTL                    `yaml:"ttl"`
}

// TTL bounds the lock lease computed by the model. The gateway only ever
// increases PX, so MinTTL is a floor and MaxTTL caps the increase.
type TTL struct {
	// Epsilon is the target probability of a premature expiry.
	Epsilon float64       `yaml:"epsilon"`
	MinTTL  time.Duration `yaml:"min_ttl"`
	MaxTTL  time.Duration `yaml:"max_ttl"`
}

// Limits bound resource usage per gateway.
type Limits struct {
	MaxConnections    int           `yaml:"max_connections"`
	MaxMessageBytes   int           `yaml:"max_message_bytes"`
	MaxPipeline       int           `yaml:"max_pipeline"`
	HandshakeTimeout  time.Duration `yaml:"handshake_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	UpstreamTimeout   time.Duration `yaml:"upstream_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
	PrecommitDeadline time.Duration `yaml:"precommit_deadline"`
}

// LogFormat is the log encoding.
type LogFormat string

// Log formats.
const (
	LogJSON LogFormat = "json"
	LogText LogFormat = "text"
)

// Telemetry configures logs, metrics and traces.
type Telemetry struct {
	LogLevel  slog.Level `yaml:"log_level"`
	LogFormat LogFormat  `yaml:"log_format"`
	// OTLPEndpoint is the OTLP/gRPC collector address; empty disables traces.
	OTLPEndpoint     string  `yaml:"otlp_endpoint"`
	ServiceName      string  `yaml:"service_name"`
	TraceSampleRatio float64 `yaml:"trace_sample_ratio"`
}

// Secret is a string that is never printed in logs or error messages.
type Secret string

// String implements fmt.Stringer.
func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return "[redacted]"
}

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(s.String())
}

// Value returns the secret itself.
func (s Secret) Value() string {
	return string(s)
}

// Default returns the configuration with all defaults filled in.
func Default() Config {
	return Config{
		Listeners: Listeners{
			Redis:    Listener{Addr: ":6380"},
			Postgres: Listener{Addr: ":6433"},
			Ops:      Listener{Addr: ":9090"},
		},
		Upstream: Upstream{
			Redis: RedisUpstream{
				Mode:                   RedisModeSentinel,
				MasterName:             "mymaster",
				DialTimeout:            2 * time.Second,
				GenerationPollInterval: time.Second,
			},
			Postgres: PostgresUpstream{
				ServiceUser: contracts.RoleGateway,
				DialTimeout: 2 * time.Second,
				TLSMode:     "disable",
			},
		},
		ClientIdentity: ClientIdentity{Mode: IdentitySidecar},
		Defaults: Defaults{
			Mode:         contracts.ModeObserve,
			LockStrategy: contracts.LockStrategyRow,
			TTL: TTL{
				Epsilon: 1e-3,
				MinTTL:  time.Second,
				MaxTTL:  time.Minute,
			},
		},
		Limits: Limits{
			MaxConnections:    1024,
			MaxMessageBytes:   16 << 20,
			MaxPipeline:       1024,
			HandshakeTimeout:  5 * time.Second,
			IdleTimeout:       5 * time.Minute,
			UpstreamTimeout:   5 * time.Second,
			ShutdownTimeout:   30 * time.Second,
			PrecommitDeadline: 50 * time.Millisecond,
		},
		Telemetry: Telemetry{
			LogLevel:         slog.LevelInfo,
			LogFormat:        LogJSON,
			ServiceName:      "rubicon",
			TraceSampleRatio: 1,
		},
	}
}
