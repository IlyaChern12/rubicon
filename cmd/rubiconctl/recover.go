package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

// envAuditDSN is the default connection string of recover and audit tail,
// normally of the rubicon_auditor role.
const envAuditDSN = "RUBICON_AUDIT_DSN"

// timeRange is the --from, --to and --since flags.
type timeRange struct {
	from, to string
	since    time.Duration
}

func (r *timeRange) register(cmd *cobra.Command, since time.Duration) {
	cmd.Flags().StringVar(&r.from, "from", "", "start of the interval, RFC 3339 (default: --to minus --since)")
	cmd.Flags().StringVar(&r.to, "to", "", "end of the interval, RFC 3339 (default: now)")
	cmd.Flags().DurationVar(&r.since, "since", since, "length of the interval when --from is not given")
}

func (r *timeRange) resolve(now time.Time) (from, to time.Time, err error) {
	to = now
	if r.to != "" {
		if to, err = time.Parse(time.RFC3339, r.to); err != nil {
			return from, to, fmt.Errorf("--to: %w", err)
		}
	}
	from = to.Add(-r.since)
	if r.from != "" {
		if from, err = time.Parse(time.RFC3339, r.from); err != nil {
			return from, to, fmt.Errorf("--from: %w", err)
		}
	}
	if !from.Before(to) {
		return from, to, errors.New("--from must be before --to")
	}
	return from, to, nil
}

func dsnFlag(cmd *cobra.Command, dsn *string) {
	cmd.Flags().StringVar(dsn, "dsn", os.Getenv(envAuditDSN), "PostgreSQL connection string (env "+envAuditDSN+")")
}

type recoverResult struct {
	Windows []snapshot.Window `json:"windows"`
	Script  string            `json:"script"`
}

func (r recoverResult) header() []string {
	return []string{"EPOCH", "CLIENT", "START", "END", "STATUS", "SUPERSEDED_BY", "TABLE", "BEFORE", "CURRENT"}
}

func (r recoverResult) rows() [][]string {
	var out [][]string
	for i := range r.Windows {
		w := &r.Windows[i]
		status := "complete"
		if len(w.Partial) > 0 {
			status = strings.Join(w.Partial, ",")
		}
		base := []string{
			w.Epoch, dash(w.ClientID), w.Start.UTC().Format(time.RFC3339), w.End.UTC().Format(time.RFC3339),
			status, dash(w.SupersededBy),
		}
		if len(w.Tables) == 0 {
			out = append(out, append(base, "-", "-", strconv.Itoa(len(w.Accepted))+" accepted"))
			continue
		}
		for _, t := range w.Tables {
			current := make([]string, len(t.Current))
			for j, c := range t.Current {
				current[j] = string(c)
			}
			out = append(out, append(append([]string(nil), base...), t.Table, dash(string(t.Before)), dash(strings.Join(current, " "))))
		}
	}
	return out
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func newRecoverCmd(opts *globalOptions) *cobra.Command {
	var (
		dsn, lockKey, out string
		force             bool
		tr                timeRange
	)
	cmd := &cobra.Command{
		Use:   "recover",
		Short: "Find interrupted ownership windows of a lock key and write compensation SQL",
		Long: `recover reads the audit journal of one lock key, finds ownership windows that
look interrupted (a write of the owner was rejected or rolled back at commit, or
the lock was never released after accepted writes), shows the before-images and
the current rows, and writes a compensation script to --out.

The script is never applied: it ends with ROLLBACK and has to be reviewed and
run by hand. Windows that a later owner wrote over are commented out.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if lockKey == "" || out == "" || dsn == "" {
				return errors.New("--lock-key, --out and --dsn are required")
			}
			from, to, err := tr.resolve(time.Now())
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				return fmt.Errorf("connect: %w", err)
			}
			defer func() { _ = conn.Close(ctx) }()
			wins, err := snapshot.FindWindows(ctx, conn, lockKey, from, to)
			if err != nil {
				return err
			}
			if err := createFile(out, force, func(w io.Writer) error { return snapshot.RenderSQL(w, lockKey, wins) }); err != nil {
				return err
			}
			if err := opts.printer(cmd.OutOrStdout()).print(recoverResult{Windows: wins, Script: out}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "compensation script written to %s, nothing was applied\n", out)
			return nil
		},
	}
	dsnFlag(cmd, &dsn)
	cmd.Flags().StringVar(&lockKey, "lock-key", "", "lock key to inspect")
	cmd.Flags().StringVar(&out, "out", "", "file for the compensation script")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite --out if it exists")
	tr.register(cmd, 24*time.Hour)
	return cmd
}

func createFile(path string, force bool, render func(io.Writer) error) (err error) {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600) //nolint:gosec // the operator names the file
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", path, cerr)
		}
	}()
	return render(f)
}
