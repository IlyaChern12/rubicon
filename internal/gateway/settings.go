package gateway

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/IlyaChern12/rubicon/internal/config"
	"github.com/IlyaChern12/rubicon/internal/pgproxy"
)

// Environment variables of the gateway process that rubicon.yaml does not
// cover: credentials, which only ever come from the environment or from
// mounted files, and refresh periods of the caches read from PostgreSQL.
//
//nolint:gosec // G101: names of variables, not their values
const (
	EnvClientUserlist      = "RUBICON_POSTGRES_CLIENT_USERLIST"
	EnvClientPasswordPfx   = "RUBICON_POSTGRES_CLIENT_PASSWORD_"
	EnvBackendCredentials  = "RUBICON_POSTGRES_BACKEND_CREDENTIALS"
	EnvBackendPasswordPfx  = "RUBICON_POSTGRES_BACKEND_PASSWORD_"
	EnvRedisClientUsername = "RUBICON_REDIS_CLIENT_USERNAME"
	EnvRedisClientPassword = "RUBICON_REDIS_CLIENT_PASSWORD"
	EnvViaSecret           = "RUBICON_VIA_SECRET"
	EnvPolicyRefresh       = "RUBICON_POLICY_REFRESH_INTERVAL"
	EnvTTLRefresh          = "RUBICON_TTL_REFRESH_INTERVAL"
	EnvDrainDelay          = "RUBICON_DRAIN_DELAY"
	EnvRedisAddrMap        = "RUBICON_REDIS_ADDR_MAP"
	EnvReleaseReplay       = "RUBICON_RELEASE_REPLAY_WINDOW"
)

// verifierIterations is what PostgreSQL uses for scram_iterations by default.
const verifierIterations = 4096

// Settings complement config.Config.
type Settings struct {
	// ClientAuth holds the SCRAM verifiers services log in to the
	// PostgreSQL listener with.
	ClientAuth pgproxy.Userlist
	// Backend holds the passwords the gateway logs in to PgBouncer with.
	// Services never see them, so they cannot bypass the gateway (FR-13).
	Backend pgproxy.StaticCredentials
	// RedisClientUsername and RedisClientPassword are what services send in
	// AUTH to the Redis listener.
	RedisClientUsername string
	RedisClientPassword config.Secret
	// ViaSecret signs fence.via. A random one is generated when unset: the
	// mark only has to be verifiable by the gateway that issued it.
	ViaSecret []byte
	// PolicyRefresh is the period of reading protected tables and the
	// active config_version.
	PolicyRefresh time.Duration
	// TTLRefresh is the period of reading fence.ttl_recommendation.
	TTLRefresh time.Duration
	// DrainDelay keeps the process running with /readyz failing before the
	// listeners close, so that load balancers stop sending connections.
	DrainDelay time.Duration
	// ReleaseReplay is how long releases are remembered to be completed on
	// a new master after a failover; zero turns that off.
	ReleaseReplay time.Duration
	// RedisAddrMap rewrites Redis addresses announced by Sentinel before the
	// gateway dials them: "redis-master:6379=toxiproxy:6379". It is meant for
	// NAT and for fault injection on the stand.
	RedisAddrMap map[string]string
}

// LoadSettings reads Settings from the environment. environ lists all
// variables (os.Environ), lookup reads one of them.
func LoadSettings(environ []string, lookup config.LookupEnv) (Settings, error) {
	s := Settings{
		ClientAuth:    pgproxy.Userlist{},
		Backend:       pgproxy.StaticCredentials{},
		PolicyRefresh: 5 * time.Second,
		TTLRefresh:    30 * time.Second,
	}
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	var errs []error
	if path, ok := lookup(EnvClientUserlist); ok && path != "" {
		u, err := pgproxy.LoadUserlist(path)
		if err != nil {
			errs = append(errs, err)
		}
		maps.Copy(s.ClientAuth, u)
	}
	if path, ok := lookup(EnvBackendCredentials); ok && path != "" {
		c, err := pgproxy.LoadCredentials(path)
		if err != nil {
			errs = append(errs, err)
		}
		maps.Copy(s.Backend, c)
	}
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		value, _ := lookup(name)
		switch {
		case strings.HasPrefix(name, EnvClientPasswordPfx):
			role := roleFromEnv(name, EnvClientPasswordPfx)
			v, err := verifierFor(value)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				continue
			}
			s.ClientAuth[role] = v
		case strings.HasPrefix(name, EnvBackendPasswordPfx):
			s.Backend[roleFromEnv(name, EnvBackendPasswordPfx)] = value
		}
	}
	s.RedisClientUsername, _ = lookup(EnvRedisClientUsername)
	if p, ok := lookup(EnvRedisClientPassword); ok {
		s.RedisClientPassword = config.Secret(p)
	}
	if v, ok := lookup(EnvViaSecret); ok && v != "" {
		s.ViaSecret = []byte(v)
	} else {
		s.ViaSecret = make([]byte, 32)
		if _, err := rand.Read(s.ViaSecret); err != nil {
			errs = append(errs, fmt.Errorf("via secret: %w", err))
		}
	}
	for _, d := range []struct {
		name string
		dst  *time.Duration
		min  time.Duration
	}{
		{EnvPolicyRefresh, &s.PolicyRefresh, 100 * time.Millisecond},
		{EnvTTLRefresh, &s.TTLRefresh, 100 * time.Millisecond},
		{EnvDrainDelay, &s.DrainDelay, 0},
		{EnvReleaseReplay, &s.ReleaseReplay, 0},
	} {
		v, ok := lookup(d.name)
		if !ok {
			continue
		}
		parsed, err := time.ParseDuration(v)
		if err != nil || parsed < d.min {
			errs = append(errs, fmt.Errorf("%s=%q: want a duration of at least %s", d.name, v, d.min))
			continue
		}
		*d.dst = parsed
	}
	if v, ok := lookup(EnvRedisAddrMap); ok && strings.TrimSpace(v) != "" {
		m, err := parseAddrMap(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", EnvRedisAddrMap, err))
		}
		s.RedisAddrMap = m
	}
	if len(s.ClientAuth) == 0 {
		errs = append(errs, fmt.Errorf("no client credentials: set %s or %s<ROLE>", EnvClientUserlist, EnvClientPasswordPfx))
	}
	for _, role := range slices.Sorted(maps.Keys(s.ClientAuth)) {
		if _, ok := s.Backend[role]; !ok {
			errs = append(errs, fmt.Errorf("role %s has client credentials but no backend password", role))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Settings{}, fmt.Errorf("gateway settings: %w", err)
	}
	return s, nil
}

func parseAddrMap(v string) (map[string]string, error) {
	m := map[string]string{}
	for item := range strings.SplitSeq(v, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		from, to, ok := strings.Cut(item, "=")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if !ok || !validHostPort(from) || !validHostPort(to) {
			return nil, fmt.Errorf("%q is not host:port=host:port", item)
		}
		m[from] = to
	}
	return m, nil
}

func validHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	return err == nil && host != "" && port != ""
}

// mapAddr applies RedisAddrMap; unknown addresses pass unchanged.
func (s Settings) mapAddr(addr string) string {
	if to, ok := s.RedisAddrMap[addr]; ok {
		return to
	}
	return addr
}

// roleFromEnv maps RUBICON_..._APP_INVENTORY to app_inventory. PostgreSQL
// folds unquoted role names to lower case, so the mapping is unambiguous for
// every role a service would use.
func roleFromEnv(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}

func verifierFor(password string) (pgproxy.Verifier, error) {
	if password == "" {
		return pgproxy.Verifier{}, errors.New("empty password")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return pgproxy.Verifier{}, fmt.Errorf("salt: %w", err)
	}
	return pgproxy.NewVerifier(password, salt, verifierIterations)
}
