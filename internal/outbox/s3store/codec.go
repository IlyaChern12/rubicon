package s3store

import (
	"bytes"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// ContentTypeZstd is the content type of compressed journal objects.
const ContentTypeZstd = "application/zstd"

// Compress encodes b as one zstd frame. The encoder is single-threaded with
// fixed settings, so the same input gives the same bytes with one library
// version; PutOnce still compares decoded content to survive an upgrade.
func Compress(b []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, fmt.Errorf("s3store: zstd encoder: %w", err)
	}
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(b, make([]byte, 0, len(b)/4+64)), nil
}

// Decompress decodes a zstd object of at most maxSize decoded bytes.
func Decompress(b []byte, maxSize int64) ([]byte, error) {
	if maxSize <= 0 {
		return nil, fmt.Errorf("s3store: decompress limit %d must be positive", maxSize)
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(maxSize)))
	if err != nil {
		return nil, fmt.Errorf("s3store: zstd decoder: %w", err)
	}
	defer dec.Close()
	out, err := dec.DecodeAll(b, nil)
	if err != nil {
		return nil, fmt.Errorf("s3store: decompress: %w", err)
	}
	return out, nil
}

// SameDecoded returns a comparison for PutOnce that decodes the stored
// object and compares it with plain.
func SameDecoded(plain []byte) func(stored []byte) bool {
	return func(stored []byte) bool {
		got, err := Decompress(stored, DefaultMaxObjectSize)
		return err == nil && bytes.Equal(got, plain)
	}
}
