package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
	"github.com/IlyaChern12/rubicon/internal/snapshot"
)

// Exporter defaults and limits.
const (
	DefaultBatchSize = 500
	MaxBatchSize     = 10000
	// recoverLimit bounds how many abandoned batches one Recover call takes.
	recoverLimit = 100
)

// Config tunes the exporter. Zero fields take the defaults.
type Config struct {
	// Prefix of event batch objects, DefaultPrefix by default.
	Prefix string
	// BeforeImagePrefix is where snapshot puts before-images; write_accepted
	// records point there.
	BeforeImagePrefix string
	// BatchSize is the most events in one object.
	BatchSize int
}

func (c Config) withDefaults() (Config, error) {
	if c.Prefix == "" {
		c.Prefix = DefaultPrefix
	}
	if c.BeforeImagePrefix == "" {
		c.BeforeImagePrefix = snapshot.DefaultPrefix
	}
	if c.BatchSize == 0 {
		c.BatchSize = DefaultBatchSize
	}
	if c.BatchSize < 0 || c.BatchSize > MaxBatchSize {
		return c, fmt.Errorf("outbox: batch size %d is outside 1..%d", c.BatchSize, MaxBatchSize)
	}
	return c, nil
}

// Exporter moves the outbox to S3 in two steps. Claim names a batch of
// unclaimed rows and commits; finish reads the batch back by name, writes
// the object under a key derived from it and marks the rows exported in the
// transaction that holds the batch. A batch whose exporter died after the
// claim is finished by Recover of any replica with the same rows and key, so
// every event ends up in exactly one object.
type Exporter struct {
	queue   Queue
	store   s3store.ObjectStore
	cfg     Config
	log     *slog.Logger
	metrics *Metrics
}

// NewExporter returns an exporter. logger and metrics may be nil.
func NewExporter(queue Queue, store s3store.ObjectStore, cfg Config, logger *slog.Logger, metrics *Metrics) (*Exporter, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Exporter{queue: queue, store: store, cfg: cfg, log: logger, metrics: metrics}, nil
}

// ExportOnce claims one batch and uploads it. It returns the number of
// events claimed; 0 means the outbox had nothing unclaimed.
func (e *Exporter) ExportOnce(ctx context.Context) (int, error) {
	key, n, err := e.queue.Claim(ctx, e.cfg.BatchSize, func(first, last uuid.UUID) string {
		return BatchKey(e.cfg.Prefix, first, last)
	})
	if err != nil || n == 0 {
		return 0, err
	}
	if _, err := e.finish(ctx, key); err != nil {
		return n, err
	}
	return n, nil
}

func (e *Exporter) finish(ctx context.Context, key string) (int, error) {
	var created bool
	n, err := e.queue.Finish(ctx, key, func(ctx context.Context, rows []Row) error {
		records := make([]Record, 0, len(rows))
		for i := range rows {
			rec, err := e.record(&rows[i])
			if err != nil {
				return err
			}
			records = append(records, rec)
		}
		plain, err := EncodeBatch(records)
		if err != nil {
			return err
		}
		body, err := s3store.Compress(plain)
		if err != nil {
			return err
		}
		created, err = s3store.PutOnce(ctx, e.store, key, body, s3store.ContentTypeZstd, s3store.SameDecoded(plain))
		if err != nil {
			return fmt.Errorf("outbox: upload %s: %w", key, err)
		}
		return nil
	})
	if err != nil || n == 0 {
		return 0, err
	}
	if !created {
		e.log.InfoContext(ctx, "batch object was already in place", slog.String("key", key))
	}
	e.metrics.batch(n)
	return n, nil
}

func (e *Exporter) record(r *Row) (Record, error) {
	return RecordOf(r, e.cfg.BeforeImagePrefix)
}

// RecordOf converts an outbox row to its exported form. A write_accepted
// record gets the key of its before-image under beforeImagePrefix.
func RecordOf(r *Row, beforeImagePrefix string) (Record, error) {
	rec := Record{
		ID:        r.ID.String(),
		TS:        r.TS.UTC().Format(time.RFC3339Nano),
		Type:      r.Type,
		GatewayID: r.GatewayID,
		ClientID:  r.ClientID,
		LockKey:   r.LockKey,
		Epoch:     r.Epoch,
		Table:     r.Table,
		Mode:      r.Mode,
		TraceID:   r.TraceID,
	}
	var extra map[string]string
	if r.Type == string(contracts.EventWriteAccepted) && r.Table != "" && r.LockKey != "" && r.Epoch != "" {
		extra = map[string]string{
			DetailBeforeImage: snapshot.ObjectKey(beforeImagePrefix, r.Table, r.LockKey, r.Epoch),
		}
	}
	details, err := normalizeDetails(r.Details, extra)
	if err != nil {
		return Record{}, fmt.Errorf("outbox: event %s: %w", rec.ID, err)
	}
	rec.Details = details
	return rec, nil
}

// Recover finishes batches that were claimed but never marked exported,
// whoever claimed them. It returns the number of events exported.
func (e *Exporter) Recover(ctx context.Context) (int, error) {
	keys, err := e.queue.Abandoned(ctx, recoverLimit)
	if err != nil {
		return 0, err
	}
	var (
		total int
		errs  []error
	)
	for _, key := range keys {
		n, err := e.finish(ctx, key)
		if err != nil {
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if n > 0 {
			e.log.InfoContext(ctx, "finished abandoned batch", slog.String("key", key), slog.Int("events", n))
		}
		total += n
	}
	return total, errors.Join(errs...)
}

// UpdateLag stores the age of the oldest event not yet exported in
// rubicon_outbox_lag_seconds and returns it.
func (e *Exporter) UpdateLag(ctx context.Context) (time.Duration, error) {
	lag, err := e.queue.Lag(ctx)
	if err != nil {
		return 0, err
	}
	e.metrics.setLag(lag.Seconds())
	return lag, nil
}
