package resp

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
)

// Writer encodes RESP frames into a buffered stream. Nothing is sent until
// Flush. It is not safe for concurrent use.
type Writer struct {
	bw      *bufio.Writer
	scratch []byte
}

// NewWriter returns a Writer with its own buffer.
func NewWriter(w io.Writer) *Writer {
	return &Writer{bw: bufio.NewWriterSize(w, readerBufSize)}
}

// Buffered returns the number of bytes waiting for Flush.
func (w *Writer) Buffered() int { return w.bw.Buffered() }

// Flush sends the buffered frames.
func (w *Writer) Flush() error {
	if err := w.bw.Flush(); err != nil {
		return fmt.Errorf("resp: flush: %w", err)
	}
	return nil
}

// WriteRaw writes an already encoded frame, typically one returned by
// Reader.ReadRaw.
func (w *Writer) WriteRaw(b []byte) error {
	if _, err := w.bw.Write(b); err != nil {
		return fmt.Errorf("resp: write: %w", err)
	}
	return nil
}

// WriteValue encodes v.
func (w *Writer) WriteValue(v Value) error {
	w.scratch = AppendValue(w.scratch[:0], v)
	return w.WriteRaw(w.scratch)
}

// WriteCommand encodes a command as an array of bulk strings.
func (w *Writer) WriteCommand(args ...[]byte) error {
	w.scratch = AppendCommand(w.scratch[:0], args...)
	return w.WriteRaw(w.scratch)
}

// WriteCommandString is WriteCommand for string arguments.
func (w *Writer) WriteCommandString(args ...string) error {
	b := w.scratch[:0]
	b = appendHeader(b, KindArray, int64(len(args)))
	for _, a := range args {
		b = appendHeader(b, KindBulkString, int64(len(a)))
		b = append(b, a...)
		b = append(b, '\r', '\n')
	}
	w.scratch = b
	return w.WriteRaw(b)
}

// AppendCommand appends a command encoded as an array of bulk strings.
func AppendCommand(dst []byte, args ...[]byte) []byte {
	dst = appendHeader(dst, KindArray, int64(len(args)))
	for _, a := range args {
		dst = appendHeader(dst, KindBulkString, int64(len(a)))
		dst = append(dst, a...)
		dst = append(dst, '\r', '\n')
	}
	return dst
}

// AppendValue appends the encoding of v. Maps and attributes must have an
// even number of elements; a trailing unpaired element is dropped.
func AppendValue(dst []byte, v Value) []byte {
	if len(v.Attrs) >= 2 {
		dst = appendHeader(dst, KindAttribute, int64(len(v.Attrs)/2))
		for _, a := range v.Attrs[:len(v.Attrs)/2*2] {
			dst = AppendValue(dst, a)
		}
	}
	switch v.Kind {
	case KindSimpleString, KindError, KindDouble, KindBigNumber:
		dst = append(dst, byte(v.Kind))
		dst = append(dst, v.Str...)
		dst = append(dst, '\r', '\n')
	case KindInteger:
		dst = append(dst, byte(KindInteger))
		dst = strconv.AppendInt(dst, v.Int, 10)
		dst = append(dst, '\r', '\n')
	case KindNull:
		dst = append(dst, '_', '\r', '\n')
	case KindBoolean:
		if v.Int != 0 {
			dst = append(dst, '#', 't', '\r', '\n')
		} else {
			dst = append(dst, '#', 'f', '\r', '\n')
		}
	case KindBulkString, KindBulkError, KindVerbatim:
		if v.Nil {
			return append(dst, '$', '-', '1', '\r', '\n')
		}
		dst = appendHeader(dst, v.Kind, int64(len(v.Str)))
		dst = append(dst, v.Str...)
		dst = append(dst, '\r', '\n')
	case KindArray, KindSet, KindPush:
		if v.Nil {
			return append(dst, '*', '-', '1', '\r', '\n')
		}
		dst = appendHeader(dst, v.Kind, int64(len(v.Elems)))
		for _, e := range v.Elems {
			dst = AppendValue(dst, e)
		}
	case KindMap:
		n := len(v.Elems) / 2
		dst = appendHeader(dst, KindMap, int64(n))
		for _, e := range v.Elems[:2*n] {
			dst = AppendValue(dst, e)
		}
	default:
		// A Value is built either by the Reader or by code in this module, so
		// an unknown kind is a programming error; encode it as a null rather
		// than desynchronize the stream.
		dst = append(dst, '_', '\r', '\n')
	}
	return dst
}

func appendHeader(dst []byte, k Kind, n int64) []byte {
	dst = append(dst, byte(k))
	dst = strconv.AppendInt(dst, n, 10)
	return append(dst, '\r', '\n')
}
