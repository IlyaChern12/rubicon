package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/IlyaChern12/rubicon/internal/outbox"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

// Environment of audit export, shared with rubicon-exporter.
const (
	envS3Endpoint  = "RUBICON_S3_ENDPOINT"
	envS3Bucket    = "RUBICON_S3_BUCKET"
	envS3AccessKey = "RUBICON_S3_ACCESS_KEY"
	envS3SecretKey = "RUBICON_S3_SECRET_KEY" //nolint:gosec // name of a variable, not a secret
)

type auditEvents []outbox.Record

func (a auditEvents) header() []string {
	return []string{"TS", "TYPE", "GATEWAY", "CLIENT", "LOCK_KEY", "EPOCH", "TABLE", "MODE"}
}

func (a auditEvents) rows() [][]string {
	out := make([][]string, len(a))
	for i := range a {
		r := &a[i]
		out[i] = []string{r.TS, r.Type, r.GatewayID, dash(r.ClientID), dash(r.LockKey), dash(r.Epoch), dash(r.Table), dash(r.Mode)}
	}
	return out
}

func newAuditCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Read the audit journal from PostgreSQL or S3",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newAuditTailCmd(opts), newAuditExportCmd())
	return cmd
}

func newAuditTailCmd(opts *globalOptions) *cobra.Command {
	var (
		dsn      string
		since    time.Duration
		f        outbox.Filter
		follow   bool
		interval time.Duration
	)
	cmd := &cobra.Command{
		Use:   "tail",
		Short: "Show recent journal events from fence.outbox_event",
		Long: `tail reads fence.outbox_event, exported or not, as rubicon_auditor. With
--follow it keeps polling and prints new events as JSON Lines.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dsn == "" {
				return errors.New("--dsn is required")
			}
			ctx := cmd.Context()
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				return fmt.Errorf("connect: %w", err)
			}
			defer func() { _ = conn.Close(ctx) }()
			f.Since = time.Now().Add(-since)
			recs, err := outbox.ReadEvents(ctx, conn, f)
			if err != nil {
				return err
			}
			if !follow {
				return opts.printer(cmd.OutOrStdout()).print(auditEvents(recs))
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				for i := range recs {
					if err := enc.Encode(&recs[i]); err != nil {
						return fmt.Errorf("write events: %w", err)
					}
				}
				if len(recs) > 0 {
					f.After = uuid.MustParse(recs[len(recs)-1].ID)
				}
				select {
				case <-ctx.Done():
					return nil
				case <-t.C:
				}
				if recs, err = outbox.ReadEvents(ctx, conn, f); err != nil {
					return err
				}
			}
		},
	}
	dsnFlag(cmd, &dsn)
	cmd.Flags().DurationVar(&since, "since", 10*time.Minute, "how far back to start")
	cmd.Flags().StringVar(&f.Type, "type", "", "only events of this type")
	cmd.Flags().StringVar(&f.LockKey, "lock-key", "", "only events of this lock key")
	cmd.Flags().IntVar(&f.Limit, "limit", 100, "most events per read")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new events")
	cmd.Flags().DurationVar(&interval, "interval", time.Second, "poll interval of --follow")
	return cmd
}

func newAuditExportCmd() *cobra.Command {
	var (
		s3       s3store.Config
		prefix   string
		out      string
		lookback time.Duration
		tr       timeRange
		f        outbox.Filter
	)
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Write exported journal events of an interval from S3 as JSON Lines",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			from, to, err := tr.resolve(time.Now())
			if err != nil {
				return err
			}
			s3.AccessKey, s3.SecretKey = os.Getenv(envS3AccessKey), os.Getenv(envS3SecretKey)
			s3.Conditional = s3store.ConditionalStat
			st, err := s3store.New(s3)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if out != "-" {
				return createFile(out, false, func(fw io.Writer) error {
					return exportTo(cmd, st, prefix, from, to, lookback, f, fw)
				})
			}
			return exportTo(cmd, st, prefix, from, to, lookback, f, w)
		},
	}
	cmd.Flags().StringVar(&s3.Endpoint, "s3-endpoint", os.Getenv(envS3Endpoint), "S3 endpoint as host:port (env "+envS3Endpoint+")")
	bucket := os.Getenv(envS3Bucket)
	if bucket == "" {
		bucket = "rubicon-audit"
	}
	cmd.Flags().StringVar(&s3.Bucket, "s3-bucket", bucket, "bucket of the journal (env "+envS3Bucket+")")
	cmd.Flags().BoolVar(&s3.Secure, "s3-secure", false, "use HTTPS")
	cmd.Flags().StringVar(&prefix, "prefix", outbox.DefaultPrefix, "key prefix of event batches")
	cmd.Flags().StringVar(&out, "out", "-", "output file, - for stdout")
	cmd.Flags().DurationVar(&lookback, "lookback", 6*time.Hour, "also read batches that started this long before --from")
	cmd.Flags().StringVar(&f.Type, "type", "", "only events of this type")
	cmd.Flags().StringVar(&f.LockKey, "lock-key", "", "only events of this lock key")
	tr.register(cmd, time.Hour)
	return cmd
}

func exportTo(cmd *cobra.Command, st *s3store.Store, prefix string, from, to time.Time, lookback time.Duration, f outbox.Filter, w io.Writer) error {
	n, err := outbox.ExportRange(cmd.Context(), st, prefix, from, to, lookback, f, w)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%d events from %s to %s\n", n, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	return nil
}
