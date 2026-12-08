package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func envMap(m map[string]string) LookupEnv {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func writeFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rubicon.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const minimalYAML = `
gateway_id: gw-test
upstream:
  redis:
    addrs: [sentinel:26379]
  postgres:
    addr: pgbouncer:6432
    database: app
client_identity:
  client_id: billing-0
`

func TestLoadExample(t *testing.T) {
	cfg, err := Load("../../configs/rubicon.example.yaml", envMap(map[string]string{contracts.EnvClientID: "billing-7d9f"}))
	if err != nil {
		t.Fatalf("example config must load: %v", err)
	}
	if cfg.ClientIdentity.ClientID != "billing-7d9f" {
		t.Fatalf("client id = %q", cfg.ClientIdentity.ClientID)
	}
	if len(cfg.Upstream.Redis.Addrs) != 3 || cfg.Limits.PrecommitDeadline != 50*time.Millisecond {
		t.Fatalf("unexpected values: %+v", cfg)
	}
}

func TestLoadMinimalKeepsDefaults(t *testing.T) {
	cfg, err := Load(writeFile(t, minimalYAML), nil)
	if err != nil {
		t.Fatal(err)
	}
	def := Default()
	if cfg.Limits != def.Limits || cfg.Defaults != def.Defaults || cfg.Listeners != def.Listeners {
		t.Fatalf("defaults lost: %+v", cfg)
	}
	if cfg.GatewayID != "gw-test" {
		t.Fatalf("gateway id = %q", cfg.GatewayID)
	}
}

func TestLoadEnvOverrides(t *testing.T) {
	env := map[string]string{
		"RUBICON_GATEWAY_ID":                        "gw-env",
		"RUBICON_LISTENERS_REDIS_PROXY_PROTOCOL":    "true",
		"RUBICON_LISTENERS_POSTGRES_PROXY_PROTOCOL": "1",
		"RUBICON_UPSTREAM_REDIS_ADDRS":              "s1:26379, s2:26379,,",
		"RUBICON_UPSTREAM_REDIS_PASSWORD":           "hunter2",
		"RUBICON_UPSTREAM_REDIS_DIAL_TIMEOUT":       "750ms",
		"RUBICON_CLIENT_IDENTITY_MODE":              "proxy-protocol",
		"RUBICON_CLIENT_IDENTITY_TRUSTED_PROXIES":   "10.0.0.0/8",
		"RUBICON_DEFAULTS_MODE":                     "protect",
		"RUBICON_DEFAULTS_TTL_EPSILON":              "0.01",
		"RUBICON_LIMITS_MAX_CONNECTIONS":            "64",
		"RUBICON_TELEMETRY_LOG_LEVEL":               "debug",
	}
	cfg, err := Load(writeFile(t, minimalYAML), envMap(env))
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"gateway_id", cfg.GatewayID, "gw-env"},
		{"proxy_protocol", cfg.Listeners.Redis.ProxyProtocol, true},
		{"addrs", strings.Join(cfg.Upstream.Redis.Addrs, ","), "s1:26379,s2:26379"},
		{"password", cfg.Upstream.Redis.Password.Value(), "hunter2"},
		{"dial_timeout", cfg.Upstream.Redis.DialTimeout, 750 * time.Millisecond},
		{"identity", cfg.ClientIdentity.Mode, IdentityProxyProtocol},
		{"mode", cfg.Defaults.Mode, contracts.ModeProtect},
		{"epsilon", cfg.Defaults.TTL.Epsilon, 0.01},
		{"max_connections", cfg.Limits.MaxConnections, 64},
		{"log_level", cfg.Telemetry.LogLevel, slog.LevelDebug},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestLoadEnvErrors(t *testing.T) {
	tests := []struct {
		name, key, value, want string
	}{
		{"bad bool", "RUBICON_LISTENERS_REDIS_PROXY_PROTOCOL", "maybe", "RUBICON_LISTENERS_REDIS_PROXY_PROTOCOL"},
		{"bad duration", "RUBICON_LIMITS_IDLE_TIMEOUT", "5 minutes", "parse duration"},
		{"bad int", "RUBICON_LIMITS_MAX_CONNECTIONS", "many", "parse integer"},
		{"bad float", "RUBICON_DEFAULTS_TTL_EPSILON", "tiny", "parse number"},
		{"bad level", "RUBICON_TELEMETRY_LOG_LEVEL", "loud", "parse"},
		{"plain value echoed", "RUBICON_LIMITS_MAX_CONNECTIONS", "hunter2x", "hunter2x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeFile(t, minimalYAML), envMap(map[string]string{tt.key: tt.value}))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestSecretNotPrinted(t *testing.T) {
	s := Secret("hunter2")
	for _, out := range []string{s.String(), fmt.Sprintf("password=%v", s), s.LogValue().String()} {
		if strings.Contains(out, "hunter2") {
			t.Fatalf("secret leaked: %q", out)
		}
	}
	if Secret("").String() != "" {
		t.Fatal("empty secret must print empty")
	}
	_, err := Load(writeFile(t, minimalYAML), envMap(map[string]string{"RUBICON_UPSTREAM_REDIS_PASSWORD": "hunter2"}))
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadFileErrors(t *testing.T) {
	big := writeFile(t, "# "+strings.Repeat("x", maxFileBytes+10))
	tests := []struct {
		name, path, want string
	}{
		{"missing", filepath.Join(t.TempDir(), "nope.yaml"), "open"},
		{"unknown field", writeFile(t, minimalYAML+"listener: {}\n"), "field listener not found"},
		{"bad yaml", writeFile(t, "gateway_id: [\n"), "decode yaml"},
		{"two documents", writeFile(t, minimalYAML+"---\ngateway_id: other\n"), "more than one document"},
		{"bad duration", writeFile(t, minimalYAML+"limits:\n  idle_timeout: soon\n"), "decode yaml"},
		{"too large", big, "larger than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(tt.path, nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestLoadEmptyPathUsesEnv(t *testing.T) {
	env := map[string]string{
		"RUBICON_UPSTREAM_REDIS_ADDRS":       "sentinel:26379",
		"RUBICON_UPSTREAM_POSTGRES_ADDR":     "pgbouncer:6432",
		"RUBICON_UPSTREAM_POSTGRES_DATABASE": "app",
		contracts.EnvClientID:                "inventory-1",
	}
	cfg, err := Load("", envMap(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GatewayID == "" {
		t.Fatal("gateway id must default to the host name")
	}
}

func validConfig() Config {
	c := Default()
	c.GatewayID = "gw"
	c.Upstream.Redis.Addrs = []string{"sentinel:26379"}
	c.Upstream.Postgres.Addr = "pgbouncer:6432"
	c.Upstream.Postgres.Database = "app"
	c.ClientIdentity.ClientID = "billing-0"
	return c
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"valid", func(*Config) {}, ""},
		{"no gateway id", func(c *Config) { c.GatewayID = "" }, "gateway_id: must not be empty"},
		{"bad listener", func(c *Config) { c.Listeners.Redis.Addr = "6380" }, "listeners.redis.addr"},
		{"listener port not a number", func(c *Config) { c.Listeners.Redis.Addr = ":redis" }, "listeners.redis.addr"},
		{"listener port too large", func(c *Config) { c.Listeners.Ops.Addr = ":70000" }, "listeners.ops.addr"},
		{"listeners share an address", func(c *Config) { c.Listeners.Ops.Addr = c.Listeners.Redis.Addr }, "different addresses"},
		{"proxy protocol on ops", func(c *Config) { c.Listeners.Ops.ProxyProtocol = true }, "listeners.ops.proxy_protocol"},
		{"proxy protocol in sidecar mode", func(c *Config) { c.Listeners.Redis.ProxyProtocol = true }, "false in sidecar mode"},
		{"upstream port zero", func(c *Config) { c.Upstream.Postgres.Addr = "pgbouncer:0" }, "upstream.postgres.addr"},
		{"direct needs one addr", func(c *Config) {
			c.Upstream.Redis.Mode = RedisModeDirect
			c.Upstream.Redis.Addrs = []string{"a:1", "b:2"}
		}, "exactly one address"},
		{"sentinel needs addrs", func(c *Config) { c.Upstream.Redis.Addrs = nil }, "at least one Sentinel"},
		{"sentinel needs master", func(c *Config) { c.Upstream.Redis.MasterName = "" }, "master_name"},
		{"bad redis mode", func(c *Config) { c.Upstream.Redis.Mode = "cluster" }, `"cluster" is not direct or sentinel`},
		{"redis addr without host", func(c *Config) { c.Upstream.Redis.Addrs = []string{":26379"} }, "upstream.redis.addrs[0]"},
		{"zero poll", func(c *Config) { c.Upstream.Redis.GenerationPollInterval = 0 }, "generation_poll_interval"},
		{"no pg addr", func(c *Config) { c.Upstream.Postgres.Addr = "" }, "upstream.postgres.addr"},
		{"no database", func(c *Config) { c.Upstream.Postgres.Database = "" }, "upstream.postgres.database"},
		{"no service user", func(c *Config) { c.Upstream.Postgres.ServiceUser = "" }, "service_user"},
		{"bad tls", func(c *Config) { c.Upstream.Postgres.TLSMode = "prefer" }, "tls_mode"},
		{"sidecar without id", func(c *Config) { c.ClientIdentity.ClientID = "" }, contracts.EnvClientID},
		{"proxy without cidrs", func(c *Config) {
			c.ClientIdentity.Mode = IdentityProxyProtocol
			c.Listeners.Redis.ProxyProtocol = true
			c.Listeners.Postgres.ProxyProtocol = true
		}, "trusted CIDR"},
		{"proxy without listener flag", func(c *Config) {
			c.ClientIdentity.Mode = IdentityProxyProtocol
			c.ClientIdentity.TrustedProxies = []string{"10.0.0.0/8"}
		}, "proxy_protocol: true"},
		{"bad cidr", func(c *Config) { c.ClientIdentity.TrustedProxies = []string{"10.0.0.0"} }, "is not a CIDR"},
		{"bad identity", func(c *Config) { c.ClientIdentity.Mode = "header" }, "client_identity.mode"},
		{"bad default mode", func(c *Config) { c.Defaults.Mode = "enforce" }, "defaults.mode"},
		{"bad strategy", func(c *Config) { c.Defaults.LockStrategy = "table" }, "defaults.lock_strategy"},
		{"epsilon one", func(c *Config) { c.Defaults.TTL.Epsilon = 1 }, "defaults.ttl.epsilon"},
		{"max below min", func(c *Config) { c.Defaults.TTL.MaxTTL = time.Millisecond }, "defaults.ttl.max_ttl"},
		{"no connections", func(c *Config) { c.Limits.MaxConnections = 0 }, "limits.max_connections"},
		{"tiny messages", func(c *Config) { c.Limits.MaxMessageBytes = 10 }, "limits.max_message_bytes"},
		{"no pipeline", func(c *Config) { c.Limits.MaxPipeline = 0 }, "limits.max_pipeline"},
		{"zero shutdown", func(c *Config) { c.Limits.ShutdownTimeout = 0 }, "limits.shutdown_timeout"},
		{"bad log format", func(c *Config) { c.Telemetry.LogFormat = "xml" }, "telemetry.log_format"},
		{"bad ratio", func(c *Config) { c.Telemetry.TraceSampleRatio = 2 }, "trace_sample_ratio"},
		{"no service name", func(c *Config) { c.Telemetry.ServiceName = "" }, "service_name"},
		{"bad otlp", func(c *Config) { c.Telemetry.OTLPEndpoint = "collector" }, "otlp_endpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
			tt.mutate(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestValidateReportsAllProblems(t *testing.T) {
	c := validConfig()
	c.GatewayID = ""
	c.Limits.MaxConnections = 0
	err := c.Validate()
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"gateway_id", "limits.max_connections"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestEnvVars(t *testing.T) {
	names := EnvVars()
	for _, want := range []string{
		"RUBICON_GATEWAY_ID",
		"RUBICON_LISTENERS_REDIS_ADDR",
		"RUBICON_UPSTREAM_REDIS_GENERATION_POLL_INTERVAL",
		"RUBICON_UPSTREAM_POSTGRES_SERVICE_PASSWORD",
		"RUBICON_CLIENT_IDENTITY_TRUSTED_PROXIES",
		"RUBICON_DEFAULTS_TTL_EPSILON",
		"RUBICON_TELEMETRY_LOG_LEVEL",
		contracts.EnvClientID,
	} {
		if !slices.Contains(names, want) {
			t.Errorf("EnvVars() lacks %s", want)
		}
	}
}
