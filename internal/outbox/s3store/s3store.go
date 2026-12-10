// Package s3store writes journal objects to S3-compatible storage so that an
// object, once written, is never replaced: a retried upload either creates
// the object or finds the same bytes already there.
package s3store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Conditional selects how PutIfAbsent avoids replacing an existing object.
type Conditional string

const (
	// ConditionalAuto probes the server in Init and picks one of the others.
	ConditionalAuto Conditional = "auto"
	// ConditionalHeader sends If-None-Match: * with the PUT. AWS S3 supports
	// it since August 2024, MinIO since late 2024.
	ConditionalHeader Conditional = "header"
	// ConditionalStat asks for the object first and skips the PUT if it is
	// there. Two writers can both see no object and both write; that is safe
	// only because the journal writes the same bytes for the same key.
	ConditionalStat Conditional = "stat"
)

// DefaultMaxObjectSize limits what Get reads into memory.
const DefaultMaxObjectSize = 256 << 20

// ErrNotFound is returned by Get for a missing object.
var ErrNotFound = errors.New("s3store: object not found")

// ErrContentMismatch means an object exists under the key with other content.
// The journal never produces that, so it points at a bug or a foreign writer.
var ErrContentMismatch = errors.New("s3store: object exists with different content")

// Config describes the bucket.
type Config struct {
	// Endpoint is host:port without scheme.
	Endpoint  string
	Bucket    string
	AccessKey string
	SecretKey string
	Region    string
	Secure    bool
	// Conditional defaults to ConditionalAuto.
	Conditional Conditional
	// MaxObjectSize defaults to DefaultMaxObjectSize.
	MaxObjectSize int64
	// Transport replaces the HTTP transport, mainly for tests.
	Transport http.RoundTripper
}

// Store is a bucket of journal objects.
type Store struct {
	client  *minio.Client
	bucket  string
	mode    Conditional
	maxSize int64
}

// New validates cfg and creates the client. It does not touch the network.
func New(cfg Config) (*Store, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("s3store: endpoint and bucket are required")
	}
	if strings.Contains(cfg.Endpoint, "://") {
		return nil, fmt.Errorf("s3store: endpoint %q must be host:port without scheme", cfg.Endpoint)
	}
	mode := cfg.Conditional
	if mode == "" {
		mode = ConditionalAuto
	}
	switch mode {
	case ConditionalAuto, ConditionalHeader, ConditionalStat:
	default:
		return nil, fmt.Errorf("s3store: unknown conditional mode %q", mode)
	}
	maxSize := cfg.MaxObjectSize
	if maxSize <= 0 {
		maxSize = DefaultMaxObjectSize
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:    cfg.Secure,
		Region:    cfg.Region,
		Transport: cfg.Transport,
	})
	if err != nil {
		return nil, fmt.Errorf("s3store: create client: %w", err)
	}
	return &Store{client: client, bucket: cfg.Bucket, mode: mode, maxSize: maxSize}, nil
}

// Init checks that the bucket exists and, in ConditionalAuto, finds out
// whether the server honors If-None-Match.
func (s *Store) Init(ctx context.Context) error {
	ok, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("s3store: check bucket %s: %w", s.bucket, err)
	}
	if !ok {
		return fmt.Errorf("s3store: bucket %s does not exist", s.bucket)
	}
	if s.mode != ConditionalAuto {
		return nil
	}
	honored, err := s.probeConditional(ctx)
	if err != nil {
		return err
	}
	if honored {
		s.mode = ConditionalHeader
	} else {
		s.mode = ConditionalStat
	}
	return nil
}

// Mode returns the conditional mode in use; after Init it is never auto.
func (s *Store) Mode() Conditional { return s.mode }

// probeConditional writes a scratch object twice with If-None-Match: *. A
// server that ignores the header accepts the second write too.
func (s *Store) probeConditional(ctx context.Context) (bool, error) {
	key := "_rubicon/probe/" + uuid.NewString()
	if _, err := s.putHeader(ctx, key, []byte("probe"), "text/plain"); err != nil {
		return false, fmt.Errorf("s3store: probe conditional write: %w", err)
	}
	created, err := s.putHeader(ctx, key, []byte("probe"), "text/plain")
	if rmErr := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); rmErr != nil && err == nil {
		err = rmErr
	}
	if err != nil {
		return false, fmt.Errorf("s3store: probe conditional write: %w", err)
	}
	return !created, nil
}

// PutIfAbsent writes body under key unless an object is already there. It
// reports whether this call created the object.
func (s *Store) PutIfAbsent(ctx context.Context, key string, body []byte, contentType string) (bool, error) {
	if s.mode == ConditionalStat {
		_, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
		switch {
		case err == nil:
			return false, nil
		case !isNotFound(err):
			return false, fmt.Errorf("s3store: stat %s: %w", key, err)
		}
		if err := s.put(ctx, key, body, contentType, minio.PutObjectOptions{}); err != nil {
			return false, err
		}
		return true, nil
	}
	return s.putHeader(ctx, key, body, contentType)
}

func (s *Store) putHeader(ctx context.Context, key string, body []byte, contentType string) (bool, error) {
	opts := minio.PutObjectOptions{}
	opts.SetMatchETagExcept("*")
	err := s.put(ctx, key, body, contentType, opts)
	if err != nil && errorStatus(err) == http.StatusPreconditionFailed {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) put(ctx context.Context, key string, body []byte, contentType string, opts minio.PutObjectOptions) error {
	opts.ContentType = contentType
	// The size is known and far below the part size, so this is a single
	// PUT: a conditional header on a multipart upload would only be checked
	// at completion.
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(body), int64(len(body)), opts)
	if err != nil {
		return fmt.Errorf("s3store: put %s: %w", key, err)
	}
	return nil
}

// Get reads the whole object.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("s3store: get %s: %w", key, err)
	}
	defer func() { _ = obj.Close() }()
	b, err := io.ReadAll(io.LimitReader(obj, s.maxSize+1))
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, fmt.Errorf("s3store: read %s: %w", key, err)
	}
	if int64(len(b)) > s.maxSize {
		return nil, fmt.Errorf("s3store: object %s is larger than %d bytes", key, s.maxSize)
	}
	return b, nil
}

// List returns up to limit keys under prefix that sort after startAfter.
func (s *Store) List(ctx context.Context, prefix, startAfter string, limit int) ([]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var keys []string
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
		Prefix:     prefix,
		StartAfter: startAfter,
		Recursive:  true,
	}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("s3store: list %s: %w", prefix, obj.Err)
		}
		keys = append(keys, obj.Key)
		if limit > 0 && len(keys) >= limit {
			break
		}
	}
	return keys, nil
}

func errorStatus(err error) int {
	var resp minio.ErrorResponse
	if errors.As(err, &resp) {
		return resp.StatusCode
	}
	return 0
}

func isNotFound(err error) bool {
	var resp minio.ErrorResponse
	if errors.As(err, &resp) {
		return resp.StatusCode == http.StatusNotFound || resp.Code == "NoSuchKey"
	}
	return false
}

// ObjectStore is what the exporters need from a bucket.
type ObjectStore interface {
	PutIfAbsent(ctx context.Context, key string, body []byte, contentType string) (bool, error)
	Get(ctx context.Context, key string) ([]byte, error)
}

// PutOnce makes sure the object under key holds body. When the object is
// already there, it is read back and compared: equal bytes, or same reporting
// true for the stored bytes, mean an earlier attempt got through. Anything
// else is ErrContentMismatch. same may be nil.
func PutOnce(ctx context.Context, st ObjectStore, key string, body []byte, contentType string, same func(stored []byte) bool) (bool, error) {
	created, err := st.PutIfAbsent(ctx, key, body, contentType)
	if err != nil || created {
		return created, err
	}
	stored, err := st.Get(ctx, key)
	if err != nil {
		return false, err
	}
	if bytes.Equal(stored, body) || (same != nil && same(stored)) {
		return false, nil
	}
	return false, fmt.Errorf("%w: %s", ErrContentMismatch, key)
}
