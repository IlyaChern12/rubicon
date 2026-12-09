package resp

import (
	"bytes"
	"io"
	"testing"
)

// loopReader replays the same bytes forever.
type loopReader struct {
	data []byte
	off  int
}

func (l *loopReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		c := copy(p[n:], l.data[l.off:])
		n += c
		l.off = (l.off + c) % len(l.data)
	}
	return n, nil
}

var benchSet = AppendCommand(nil, []byte("SET"), []byte("lock:account:42"), []byte("c2f1a7e0-1b7e-4b1e-9a55-d07c5e1c2a4f"), []byte("NX"), []byte("PX"), []byte("30000"))

func BenchmarkReadCommand(b *testing.B) {
	r := NewReader(&loopReader{data: benchSet}, Limits{})
	var c Command
	b.SetBytes(int64(len(benchSet)))
	b.ReportAllocs()
	for b.Loop() {
		if err := r.ReadCommand(&c); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadRawReply(b *testing.B) {
	reply := []byte("$36\r\nc2f1a7e0-1b7e-4b1e-9a55-d07c5e1c2a4f\r\n")
	r := NewReader(&loopReader{data: reply}, Limits{})
	var buf []byte
	b.SetBytes(int64(len(reply)))
	b.ReportAllocs()
	for b.Loop() {
		var err error
		if buf, _, err = r.ReadRaw(buf[:0]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadValueArray(b *testing.B) {
	r := NewReader(&loopReader{data: []byte("*3\r\n:1\r\n:4\r\n:17\r\n")}, Limits{})
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.ReadValue(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteCommand(b *testing.B) {
	w := NewWriter(io.Discard)
	args := [][]byte{[]byte("EVALSHA"), bytes.Repeat([]byte{'a'}, 40), []byte("3"), []byte("k"), []byte("e"), []byte("h")}
	b.ReportAllocs()
	for b.Loop() {
		if err := w.WriteCommand(args...); err != nil {
			b.Fatal(err)
		}
	}
}
