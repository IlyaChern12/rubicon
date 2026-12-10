// Command rubicon is the Rubicon gateway: the data plane that proxies RESP
// and the PostgreSQL protocol between services and the storages.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/IlyaChern12/rubicon/internal/buildinfo"
	"github.com/IlyaChern12/rubicon/internal/config"
	"github.com/IlyaChern12/rubicon/internal/gateway"
	"github.com/IlyaChern12/rubicon/internal/ops"
	"github.com/IlyaChern12/rubicon/internal/pgproxy"
	"github.com/IlyaChern12/rubicon/internal/telemetry"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Environ(), os.LookupEnv))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, environ []string, lookup config.LookupEnv) int {
	fs := flag.NewFlagSet("rubicon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to rubicon.yaml (default $"+config.EnvConfigPath+")")
	defaultOps := config.Default().Listeners.Ops.Addr
	if v, ok := lookup("RUBICON_LISTENERS_OPS_ADDR"); ok {
		defaultOps = v
	}
	opsAddr := fs.String("ops-addr", defaultOps, "ops address probed by --healthcheck")
	scram := fs.Bool("scram-verifier", false, "read a password from stdin, print its SCRAM-SHA-256 verifier for the client userlist and exit")
	var f ops.Flags
	f.RegisterProbe(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	switch {
	case f.Version:
		_, _ = fmt.Fprintln(stdout, "rubicon", buildinfo.Read())
		return 0
	case f.Healthcheck:
		return ops.RunProbe(ctx, *opsAddr, stderr)
	case *scram:
		return printVerifier(stdin, stdout, stderr)
	}

	path := *configPath
	if path == "" {
		path, _ = lookup(config.EnvConfigPath)
	}
	cfg, err := config.Load(path, lookup)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	set, err := gateway.LoadSettings(environ, lookup)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	logger := telemetry.NewLogger(cfg.Telemetry, stderr).
		With(slog.String("service", "rubicon"), slog.String("gateway_id", cfg.GatewayID))

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	version := buildinfo.Read().String()
	tracing, err := telemetry.SetupTracing(ctx, cfg.Telemetry, telemetry.Resource{Version: version, GatewayID: cfg.GatewayID})
	if err != nil {
		logger.ErrorContext(ctx, "set up tracing", slog.Any("error", err))
		return 1
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := tracing.Shutdown(sctx); err != nil {
			logger.Warn("flush traces", slog.Any("error", err))
		}
	}()
	gw, err := gateway.New(ctx, cfg, set, gateway.Options{
		Logger:   logger,
		Registry: ops.NewRegistry(),
		Version:  version,
		Persist:  true,
	})
	if err != nil {
		logger.ErrorContext(ctx, "build gateway", slog.Any("error", err))
		return 1
	}
	var lc net.ListenConfig
	opsLn, err := lc.Listen(ctx, "tcp", cfg.Listeners.Ops.Addr)
	if err != nil {
		logger.ErrorContext(ctx, "listen ops", slog.String("addr", cfg.Listeners.Ops.Addr), slog.Any("error", err))
		return 1
	}
	logger.InfoContext(ctx, "starting",
		slog.String("version", version),
		slog.String("identity_mode", string(cfg.ClientIdentity.Mode)),
		slog.String("redis_mode", string(cfg.Upstream.Redis.Mode)),
		slog.String("ops", opsLn.Addr().String()),
	)
	if err := gw.Run(ctx, opsLn); err != nil {
		logger.ErrorContext(ctx, "stopped with error", slog.Any("error", err))
		return 1
	}
	logger.InfoContext(ctx, "stopped")
	return 0
}

// printVerifier turns a password into the verifier format of
// RUBICON_POSTGRES_CLIENT_USERLIST, so the file never has to hold the
// password itself.
func printVerifier(stdin io.Reader, stdout, stderr io.Writer) int {
	line, err := bufio.NewReader(io.LimitReader(stdin, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		_, _ = fmt.Fprintln(stderr, "read password:", err)
		return 1
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		_, _ = fmt.Fprintln(stderr, "empty password")
		return 1
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		_, _ = fmt.Fprintln(stderr, "salt:", err)
		return 1
	}
	v, err := pgproxy.NewVerifier(password, salt, 4096)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, v.String())
	return 0
}
