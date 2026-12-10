// Package s3test starts MinIO for integration tests. The image is the one
// pinned in deploy/compose, so the tests check the server the stand runs.
package s3test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	tcminio "github.com/testcontainers/testcontainers-go/modules/minio"

	"github.com/IlyaChern12/rubicon/internal/outbox/s3store"
)

const (
	// Image is the MinIO image of deploy/compose/compose.yaml without the
	// registry.
	Image = "pgsty/minio:RELEASE.2026-08-04T00-00-00Z@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372"
	// EnvImage overrides the whole image reference.
	EnvImage = "RUBICON_TEST_MINIO_IMAGE"
	// EnvRegistry is the registry prefix shared with the compose stand, e.g.
	// mirror.gcr.io when Docker Hub rate-limits pulls.
	EnvRegistry = "DOCKER_HUB_REGISTRY"

	// AccessKey is the root user of the container.
	AccessKey = "rubicon"
	// SecretKey is the root password of the container.
	SecretKey = "rubicon-minio-test" //nolint:gosec // throwaway container credentials
)

// Server is a running MinIO container.
type Server struct {
	container *tcminio.MinioContainer
	// Endpoint is host:port reachable from the tests.
	Endpoint string
	client   *minio.Client
	seq      atomic.Int64
}

// ImageRef returns the image to run, honoring EnvImage and EnvRegistry.
func ImageRef() string {
	if v := os.Getenv(EnvImage); v != "" {
		return v
	}
	if r := strings.TrimSuffix(os.Getenv(EnvRegistry), "/"); r != "" {
		return r + "/" + Image
	}
	return Image
}

// Start runs the container.
func Start(ctx context.Context) (*Server, error) {
	c, err := tcminio.Run(ctx, ImageRef(), tcminio.WithUsername(AccessKey), tcminio.WithPassword(SecretKey))
	if err != nil {
		if c != nil {
			_ = c.Terminate(context.WithoutCancel(ctx))
		}
		return nil, fmt.Errorf("s3test: start minio: %w", err)
	}
	endpoint, err := c.ConnectionString(ctx)
	if err != nil {
		_ = c.Terminate(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("s3test: endpoint: %w", err)
	}
	client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(AccessKey, SecretKey, "")})
	if err != nil {
		_ = c.Terminate(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("s3test: client: %w", err)
	}
	return &Server{container: c, Endpoint: endpoint, client: client}, nil
}

// Terminate stops the container.
func (s *Server) Terminate(ctx context.Context) error {
	if err := s.container.Terminate(ctx); err != nil {
		return fmt.Errorf("s3test: terminate minio: %w", err)
	}
	return nil
}

// NewBucket creates a fresh bucket, versioned like rubicon-audit on the
// stand when versioned is true.
func (s *Server) NewBucket(tb testing.TB, versioned bool) string {
	tb.Helper()
	ctx := tb.Context()
	name := fmt.Sprintf("audit-%d-%d", os.Getpid(), s.seq.Add(1))
	if err := s.client.MakeBucket(ctx, name, minio.MakeBucketOptions{}); err != nil {
		tb.Fatalf("make bucket %s: %v", name, err)
	}
	if versioned {
		if err := s.client.EnableVersioning(ctx, name); err != nil {
			tb.Fatalf("enable versioning on %s: %v", name, err)
		}
	}
	return name
}

// Config returns a store configuration for the bucket.
func (s *Server) Config(bucket string) s3store.Config {
	return s3store.Config{
		Endpoint:  s.Endpoint,
		Bucket:    bucket,
		AccessKey: AccessKey,
		SecretKey: SecretKey,
	}
}

// Store opens an initialized store on the bucket.
func (s *Server) Store(tb testing.TB, bucket string, mode s3store.Conditional) *s3store.Store {
	tb.Helper()
	cfg := s.Config(bucket)
	cfg.Conditional = mode
	st, err := s3store.New(cfg)
	if err != nil {
		tb.Fatal(err)
	}
	if err := st.Init(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	return st
}
