package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

// DefaultPrefix is the key prefix of exported before-images.
const DefaultPrefix = "before-images/"

// DefaultBatchSize is how many images one ExportOnce takes.
const DefaultBatchSize = 100

// Image is a row of fence.before_image as it is stored in S3: the row as it
// was before the first write of the owner of LockKey under Epoch.
type Image struct {
	Table     string `json:"table"`
	LockKey   string `json:"lock_key"`
	Epoch     string `json:"epoch"`
	ClientID  string `json:"client_id,omitempty"`
	Operation string `json:"operation"`
	TS        string `json:"ts"`
	// Row is the old row as a JSON object, or null when the first write was
	// an INSERT.
	Row json.RawMessage `json:"row"`
}

// ObjectKey returns the key of the image of table, lock key and epoch:
// prefix/table/lock_key/epoch.json.zst. The lock key is path-escaped so that
// a slash in it cannot add a level.
func ObjectKey(prefix, table, lockKey, epoch string) string {
	return prefix + url.PathEscape(table) + "/" + url.PathEscape(lockKey) + "/" + url.PathEscape(epoch) + ".json.zst"
}

// Encode returns the JSON form of the image. Equal images give equal bytes:
// the field order is fixed and the row is compacted.
func (im Image) Encode() ([]byte, error) {
	if len(im.Row) == 0 {
		im.Row = json.RawMessage("null")
	}
	var row bytes.Buffer
	if err := json.Compact(&row, im.Row); err != nil {
		return nil, fmt.Errorf("snapshot: row of %s %s: %w", im.Table, im.LockKey, err)
	}
	im.Row = row.Bytes()
	b, err := json.Marshal(im)
	if err != nil {
		return nil, fmt.Errorf("snapshot: encode image: %w", err)
	}
	return b, nil
}

// Decode parses a compressed image object.
func Decode(object []byte) (Image, error) {
	plain, err := s3store.Decompress(object, s3store.DefaultMaxObjectSize)
	if err != nil {
		return Image{}, err
	}
	var im Image
	if err := json.Unmarshal(plain, &im); err != nil {
		return Image{}, fmt.Errorf("snapshot: decode image: %w", err)
	}
	return im, nil
}

// DB is satisfied by *pgxpool.Pool and *pgx.Conn.
type DB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Config tunes the exporter.
type Config struct {
	Prefix    string
	BatchSize int
}

// Exporter moves fence.before_image rows to S3, one object per row. Keys
// are derived from the row, so a retry after a crash writes the same object
// and needs no claim step.
type Exporter struct {
	db    DB
	store s3store.ObjectStore
	cfg   Config
}

// NewExporter returns an exporter; zero fields of cfg take the defaults.
func NewExporter(db DB, store s3store.ObjectStore, cfg Config) *Exporter {
	if cfg.Prefix == "" {
		cfg.Prefix = DefaultPrefix
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	return &Exporter{db: db, store: store, cfg: cfg}
}

// ExportOnce uploads up to BatchSize pending images and marks them exported
// in the transaction that locked them. It returns how many were exported.
func (e *Exporter) ExportOnce(ctx context.Context) (n int, err error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("snapshot: begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()

	rows, err := tx.Query(ctx, `
		SELECT id, ts, table_name, lock_key, epoch, coalesce(client_id, ''), operation, row_data
		  FROM fence.before_image
		 WHERE exported_at IS NULL
		 ORDER BY ts, id
		 LIMIT $1
		   FOR UPDATE SKIP LOCKED`, e.cfg.BatchSize)
	if err != nil {
		return 0, fmt.Errorf("snapshot: select pending images: %w", err)
	}
	var (
		ids    []int64
		images []Image
	)
	for rows.Next() {
		var (
			id  int64
			ts  time.Time
			im  Image
			row []byte
		)
		if err := rows.Scan(&id, &ts, &im.Table, &im.LockKey, &im.Epoch, &im.ClientID, &im.Operation, &row); err != nil {
			rows.Close()
			return 0, fmt.Errorf("snapshot: scan image: %w", err)
		}
		im.TS = ts.UTC().Format(time.RFC3339Nano)
		im.Row = row
		ids = append(ids, id)
		images = append(images, im)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("snapshot: select pending images: %w", err)
	}
	if len(ids) == 0 {
		return 0, tx.Rollback(ctx)
	}

	for _, im := range images {
		if err := e.upload(ctx, im); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE fence.before_image SET exported_at = clock_timestamp() WHERE id = ANY($1)`, ids); err != nil {
		return 0, fmt.Errorf("snapshot: mark exported: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("snapshot: commit: %w", err)
	}
	return len(ids), nil
}

func (e *Exporter) upload(ctx context.Context, im Image) error {
	plain, err := im.Encode()
	if err != nil {
		return err
	}
	body, err := s3store.Compress(plain)
	if err != nil {
		return err
	}
	key := ObjectKey(e.cfg.Prefix, im.Table, im.LockKey, im.Epoch)
	if _, err := s3store.PutOnce(ctx, e.store, key, body, s3store.ContentTypeZstd, s3store.SameDecoded(plain)); err != nil {
		return fmt.Errorf("snapshot: upload %s: %w", key, err)
	}
	return nil
}
