package inventory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/demo/internal/env"
	"github.com/IlyaChern12/rubicon/demo/internal/pause"
)

func TestLoadConfig(t *testing.T) {
	lookup := env.FromMap(map[string]string{
		EnvRedisAddr:     "toxiproxy:6379",
		EnvRedisUser:     "app",
		EnvDatabaseURL:   "postgres://app_inventory@toxiproxy:5432/demo",
		EnvLockTTL:       "5s",
		EnvLockWait:      "10s",
		pause.EnvDist:    "fixed",
		pause.EnvFixed:   "60s",
		pause.EnvSeed:    "11",
		EnvLockRetry:     "250ms",
		EnvInstance:      "inventory-a",
		EnvOpTimeout:     "1m",
		EnvRedisPassword: "secret",
	})
	cfg, err := LoadConfig(lookup, "host-1", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Instance != "inventory-a" || cfg.HTTPAddr != ":8080" || cfg.LockTTL != 5*time.Second ||
		cfg.Pause.Fixed != time.Minute || cfg.Pause.Seed != 11 || cfg.RedisPassword != "secret" {
		t.Fatalf("config = %+v", cfg)
	}
	if got := cfg.Tries(); got != 41 {
		t.Errorf("Tries() = %d, want 41", got)
	}
	cfg.LockWait = 0
	if got := cfg.Tries(); got != 1 {
		t.Errorf("Tries() without wait = %d, want 1", got)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	_, err := LoadConfig(env.FromMap(map[string]string{EnvLockTTL: "0s"}), "h", time.Now)
	if err == nil {
		t.Fatal("LoadConfig() accepted an empty environment")
	}
	for _, want := range []string{EnvRedisAddr, EnvDatabaseURL, "must be positive"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestAppMainHealthcheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	app := App{Name: "test", NewLocker: func(Config, *redis.Client) Locker { return nil }}

	var stderr bytes.Buffer
	lookup := env.FromMap(map[string]string{EnvHTTPAddr: ":" + port})
	if code := app.Main(context.Background(), []string{"-healthcheck"}, lookup, "h", &stderr); code != 0 {
		t.Fatalf("healthcheck code = %d, stderr %s", code, stderr.String())
	}
	srv.Close()
	if code := app.Main(context.Background(), []string{"-healthcheck"}, lookup, "h", &stderr); code != 1 {
		t.Fatalf("healthcheck of a stopped server = %d", code)
	}
}

func TestAppMainUsage(t *testing.T) {
	app := App{Name: "test"}
	var stderr bytes.Buffer
	if code := app.Main(context.Background(), []string{"-h"}, env.FromMap(nil), "h", &stderr); code != 0 {
		t.Errorf("-h code = %d", code)
	}
	if code := app.Main(context.Background(), []string{"-bogus"}, env.FromMap(nil), "h", &stderr); code != 2 {
		t.Errorf("bad flag code = %d", code)
	}
	stderr.Reset()
	if code := app.Main(context.Background(), nil, env.FromMap(nil), "h", &stderr); code != 2 {
		t.Errorf("missing config code = %d", code)
	}
	if !strings.Contains(stderr.String(), "config:") {
		t.Errorf("stderr = %s", stderr.String())
	}
}

func TestAppServeBadDatabaseURL(t *testing.T) {
	app := App{Name: "test", NewLocker: func(Config, *redis.Client) Locker { return nil }}
	lookup := env.FromMap(map[string]string{
		EnvRedisAddr:   "127.0.0.1:1",
		EnvDatabaseURL: "postgres://%zz",
		EnvHTTPAddr:    "127.0.0.1:0",
	})
	var stderr bytes.Buffer
	if code := app.Main(context.Background(), nil, lookup, "h", &stderr); code != 1 {
		t.Fatalf("code = %d, stderr %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "postgres pool") {
		t.Fatalf("stderr = %s", stderr.String())
	}
}

func TestClassifyStoreErrors(t *testing.T) {
	rejected := classify(fmt.Errorf("update: %w", &pgconn.PgError{Code: "40001", Message: "rubicon: stale epoch"}))
	if !errors.Is(rejected, ErrWriteRejected) || !strings.Contains(rejected.Error(), "stale epoch") {
		t.Fatalf("classify(40001) = %v", rejected)
	}
	other := &pgconn.PgError{Code: "23505"}
	if got := classify(other); !errors.Is(got, other) || errors.Is(got, ErrWriteRejected) {
		t.Fatalf("classify(23505) = %v", got)
	}
	if classify(nil) != nil {
		t.Fatal("classify(nil) != nil")
	}
}
