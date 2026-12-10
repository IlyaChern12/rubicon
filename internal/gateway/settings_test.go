package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type env map[string]string

func (e env) environ() []string {
	out := make([]string, 0, len(e))
	for k, v := range e {
		out = append(out, k+"="+v)
	}
	return out
}

func (e env) lookup(k string) (string, bool) {
	v, ok := e[k]
	return v, ok
}

func baseEnv() env {
	return env{
		EnvClientPasswordPfx + "APP_BILLING":  "client-pass",
		EnvBackendPasswordPfx + "APP_BILLING": "backend-pass",
	}
}

func TestReleaseReplayOffByDefault(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 0, "30s": 30 * time.Second} {
		e := baseEnv()
		if value != "" {
			e[EnvReleaseReplay] = value
		}
		s, err := LoadSettings(e.environ(), e.lookup)
		if err != nil || s.ReleaseReplay != want {
			t.Errorf("%q: %s, %v; want %s", value, s.ReleaseReplay, err, want)
		}
	}
}

func TestLoadSettings(t *testing.T) {
	dir := t.TempDir()
	userlist := filepath.Join(dir, "userlist.txt")
	v, err := verifierFor("inv-pass")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userlist, []byte(`"app_inventory" "`+v.String()+`"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	creds := filepath.Join(dir, "credentials.txt")
	if err := os.WriteFile(creds, []byte(`"app_inventory" "inv-backend"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		mutate func(env)
		check  func(*testing.T, Settings)
		want   string
	}{
		{"env passwords", func(env) {}, func(t *testing.T, s Settings) {
			if _, ok := s.ClientAuth["app_billing"]; !ok || s.Backend["app_billing"] != "backend-pass" {
				t.Fatalf("credentials: %v %v", s.ClientAuth, s.Backend)
			}
			if len(s.ViaSecret) != 32 || s.PolicyRefresh != 5*time.Second || s.TTLRefresh != 30*time.Second || s.DrainDelay != 0 {
				t.Fatalf("defaults: %+v", s)
			}
		}, ""},
		{"files", func(e env) {
			e[EnvClientUserlist] = userlist
			e[EnvBackendCredentials] = creds
		}, func(t *testing.T, s Settings) {
			if len(s.ClientAuth) != 2 || s.Backend["app_inventory"] != "inv-backend" {
				t.Fatalf("credentials: %v %v", s.ClientAuth, s.Backend)
			}
		}, ""},
		{"overrides", func(e env) {
			e[EnvViaSecret] = "via"
			e[EnvRedisClientUsername] = "app"
			e[EnvRedisClientPassword] = "redis-pass"
			e[EnvPolicyRefresh] = "1s"
			e[EnvTTLRefresh] = "10s"
			e[EnvDrainDelay] = "3s"
			e[EnvRedisAddrMap] = "redis-master:6379=toxiproxy:6379, a:1=b:2"
		}, func(t *testing.T, s Settings) {
			if string(s.ViaSecret) != "via" || s.RedisClientUsername != "app" || s.RedisClientPassword.Value() != "redis-pass" {
				t.Fatalf("values: %+v", s)
			}
			if s.PolicyRefresh != time.Second || s.TTLRefresh != 10*time.Second || s.DrainDelay != 3*time.Second {
				t.Fatalf("durations: %+v", s)
			}
			if s.mapAddr("redis-master:6379") != "toxiproxy:6379" || s.mapAddr("a:1") != "b:2" || s.mapAddr("c:3") != "c:3" {
				t.Fatalf("addr map: %v", s.RedisAddrMap)
			}
		}, ""},
		{"no client credentials", func(e env) {
			delete(e, EnvClientPasswordPfx+"APP_BILLING")
		}, nil, "no client credentials"},
		{"client without backend", func(e env) {
			delete(e, EnvBackendPasswordPfx+"APP_BILLING")
		}, nil, "no backend password"},
		{"empty client password", func(e env) {
			e[EnvClientPasswordPfx+"APP_BILLING"] = ""
		}, nil, "empty password"},
		{"missing userlist", func(e env) { e[EnvClientUserlist] = filepath.Join(dir, "nope") }, nil, "open userlist"},
		{"missing credentials", func(e env) { e[EnvBackendCredentials] = filepath.Join(dir, "nope") }, nil, "open credentials"},
		{"bad duration", func(e env) { e[EnvPolicyRefresh] = "soon" }, nil, EnvPolicyRefresh},
		{"too short", func(e env) { e[EnvTTLRefresh] = "1ms" }, nil, EnvTTLRefresh},
		{"bad addr map", func(e env) { e[EnvRedisAddrMap] = "redis-master=toxiproxy" }, nil, EnvRedisAddrMap},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := baseEnv()
			tt.mutate(e)
			s, err := LoadSettings(e.environ(), e.lookup)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %v, want containing %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, s)
		})
	}
}

func TestLoadSettingsNilLookup(t *testing.T) {
	if _, err := LoadSettings(nil, nil); err == nil || !strings.Contains(err.Error(), "no client credentials") {
		t.Fatalf("error = %v", err)
	}
}

func TestSecretsNotInErrors(t *testing.T) {
	e := baseEnv()
	delete(e, EnvBackendPasswordPfx+"APP_BILLING")
	_, err := LoadSettings(e.environ(), e.lookup)
	if err == nil || strings.Contains(err.Error(), "client-pass") {
		t.Fatalf("error leaks the password or is nil: %v", err)
	}
}
