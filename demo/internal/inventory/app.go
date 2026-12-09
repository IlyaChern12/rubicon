package inventory

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/IlyaChern12/rubicon/demo/internal/env"
	"github.com/IlyaChern12/rubicon/demo/internal/httpserver"
	"github.com/IlyaChern12/rubicon/demo/internal/pause"
)

// Config of an inventory service. Every value comes from the environment;
// the services have no notion of whether they talk to the storages directly
// or through the gateway.
type Config struct {
	HTTPAddr      string
	Instance      string
	RedisAddr     string
	RedisUser     string
	RedisPassword string
	DatabaseURL   string
	// LockTTL is the lock expiry (PX).
	LockTTL time.Duration
	// LockWait is how long Acquire keeps retrying a busy lock.
	LockWait time.Duration
	// LockRetry is the delay between attempts.
	LockRetry time.Duration
	// OpTimeout bounds one reservation including its pause.
	OpTimeout time.Duration
	Pause     pause.Config
}

// Environment variable names.
const (
	EnvHTTPAddr      = "HTTP_ADDR"
	EnvInstance      = "INSTANCE_ID"
	EnvRedisAddr     = "REDIS_ADDR"
	EnvRedisUser     = "REDIS_USERNAME"
	EnvRedisPassword = "REDIS_PASSWORD"
	EnvDatabaseURL   = "DATABASE_URL"
	EnvLockTTL       = "LOCK_TTL"
	EnvLockWait      = "LOCK_WAIT"
	EnvLockRetry     = "LOCK_RETRY_DELAY"
	EnvOpTimeout     = "OP_TIMEOUT"
)

// LoadConfig reads Config from the environment.
func LoadConfig(lookup env.Lookup, hostname string, now func() time.Time) (Config, error) {
	r := env.NewReader(lookup)
	cfg := Config{
		HTTPAddr:      r.String(EnvHTTPAddr, ":8080"),
		Instance:      r.String(EnvInstance, hostname),
		RedisAddr:     r.Required(EnvRedisAddr),
		RedisUser:     r.String(EnvRedisUser, ""),
		RedisPassword: r.String(EnvRedisPassword, ""),
		DatabaseURL:   r.Required(EnvDatabaseURL),
		LockTTL:       r.Duration(EnvLockTTL, 30*time.Second),
		LockWait:      r.Duration(EnvLockWait, 45*time.Second),
		LockRetry:     r.Duration(EnvLockRetry, 100*time.Millisecond),
		OpTimeout:     r.Duration(EnvOpTimeout, 10*time.Minute),
		Pause:         pause.FromEnv(r, now),
	}
	if cfg.LockTTL <= 0 || cfg.LockRetry <= 0 || cfg.LockWait < 0 || cfg.OpTimeout <= 0 {
		r.Fail(errors.New("LOCK_TTL, LOCK_RETRY_DELAY and OP_TIMEOUT must be positive, LOCK_WAIT non-negative"))
	}
	return cfg, r.Err()
}

// Tries converts the wait budget into a number of attempts, at least one.
func (c Config) Tries() int {
	return max(1, int(c.LockWait/c.LockRetry)+1)
}

// LockerFactory builds the service's Locker over a Redis client.
type LockerFactory func(cfg Config, rdb *redis.Client) Locker

// App describes one inventory service binary.
type App struct {
	Name      string
	NewLocker LockerFactory
	// Fenced selects conditional writes guarded by the lock's token.
	Fenced bool
}

// Main runs the service and returns the process exit code.
func (a App) Main(ctx context.Context, args []string, lookup env.Lookup, hostname string, stderr io.Writer) int {
	fs := flag.NewFlagSet(a.Name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	healthcheck := fs.Bool("healthcheck", false, "probe /healthz of the running service and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *healthcheck {
		addr := env.NewReader(lookup).String(EnvHTTPAddr, ":8080")
		if err := httpserver.Probe(ctx, addr, 2*time.Second); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}

	cfg, err := LoadConfig(lookup, hostname, time.Now)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "config:", err)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil)).With("service", a.Name, "instance", cfg.Instance)
	if err := a.serve(ctx, cfg, log); err != nil {
		log.Error("exit", "error", err)
		return 1
	}
	return 0
}

func (a App) serve(ctx context.Context, cfg Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sampler, err := pause.NewSampler(cfg.Pause)
	if err != nil {
		return fmt.Errorf("pause config: %w", err)
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("postgres pool: %w", err)
	}
	defer pool.Close()
	rdb := redis.NewClient(&redis.Options{
		Addr:        cfg.RedisAddr,
		Username:    cfg.RedisUser,
		Password:    cfg.RedisPassword,
		DialTimeout: 2 * time.Second,
	})
	defer func() { _ = rdb.Close() }()

	store := NewStore(pool)
	var stock Stock = PlainWrites{store}
	if a.Fenced {
		stock = FencedWrites{store}
	}
	svc := &Service{
		Instance:       cfg.Instance,
		Locker:         a.NewLocker(cfg, rdb),
		Stock:          stock,
		Pauser:         NewPauser(sampler, log, nil),
		Log:            log,
		ReleaseTimeout: 2 * time.Second,
	}
	redisPing := func(ctx context.Context) error { return rdb.Ping(ctx).Err() }
	log.Info("starting",
		"lock_ttl", cfg.LockTTL.String(),
		"lock_wait", cfg.LockWait.String(),
		"pause", cfg.Pause.String(),
		"pause_seed", cfg.Pause.Seed)
	return httpserver.Run(ctx, cfg.HTTPAddr, Handler(svc, cfg.OpTimeout, store.Ping, redisPing), 5*time.Second, log)
}
