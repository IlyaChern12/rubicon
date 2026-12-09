// Command checker resets the demo data to a known baseline and verifies the
// integrity invariants after a run, printing the number of violations as
// JSON.
//
//	checker reset -inventory sku-1=10 -accounts 42=1000
//	checker verify -expect violations
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/demo/internal/check"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv("DATABASE_URL"), os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

const usage = `usage: checker reset [-inventory sku=qty,...] [-accounts id=balance,...]
       checker verify [-expect any|violations|clean]
DATABASE_URL must point at the primary as demo_admin.`

func run(ctx context.Context, args []string, dsn string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	if dsn == "" {
		_, _ = fmt.Fprintln(stderr, "DATABASE_URL is required")
		return 2
	}
	switch args[0] {
	case "reset":
		return reset(ctx, args[1:], dsn, stderr)
	case "verify":
		return verify(ctx, args[1:], dsn, stdout, stderr)
	default:
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
}

func reset(ctx context.Context, args []string, dsn string, stderr io.Writer) int {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	fs.SetOutput(stderr)
	inv := fs.String("inventory", "", "initial stock, sku=qty,...")
	acc := fs.String("accounts", "", "initial balances, id=balance,...")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var b check.Baseline
	var err error
	if b.Inventory, err = check.ParseInventory(*inv); err != nil {
		_, _ = fmt.Fprintln(stderr, "-inventory:", err)
		return 2
	}
	if b.Accounts, err = check.ParseAccounts(*acc); err != nil {
		_, _ = fmt.Fprintln(stderr, "-accounts:", err)
		return 2
	}
	err = withConn(ctx, dsn, func(conn *pgx.Conn) error { return check.Reset(ctx, conn, b) })
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func verify(ctx context.Context, args []string, dsn string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	expect := fs.String("expect", check.ExpectAny, "exit 1 unless the result matches: any, violations or clean")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := check.ValidateExpect(*expect); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	var report check.Report
	err := withConn(ctx, dsn, func(conn *pgx.Conn) error {
		state, err := check.Load(ctx, conn)
		report = check.Evaluate(state)
		return err
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
	if !check.Meets(report, *expect) {
		_, _ = fmt.Fprintf(stderr, "expected %s, got %d violations\n", *expect, report.Violations)
		return 1
	}
	return 0
}

func withConn(ctx context.Context, dsn string, f func(*pgx.Conn) error) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	return errors.Join(f(conn), conn.Close(context.WithoutCancel(ctx)))
}
