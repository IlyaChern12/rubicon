package pgproxy

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// DefaultMaxMessageBytes bounds one protocol message in either direction.
const DefaultMaxMessageBytes = 64 << 20

// Startup packets are small; PostgreSQL itself allows 10000 bytes.
const maxStartupBytes = 10000

// Special request codes sent in place of a protocol version.
const (
	codeCancel   = 80877102
	codeSSL      = 80877103
	codeGSSENC   = 80877104
	protoMajor3  = 3
	protocolV3_0 = protoMajor3 << 16
)

var (
	errMessageTooLarge = errors.New("pgproxy: message exceeds size limit")
	errBadLength       = errors.New("pgproxy: invalid message length")
)

// msgReader frames typed protocol messages. Only the messages the proxy
// looks into are decoded; the rest is forwarded as raw bytes.
type msgReader struct {
	r   *bufio.Reader
	max int
	hdr [5]byte
	buf []byte
}

func newMsgReader(r io.Reader, maxBytes int) *msgReader {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxMessageBytes
	}
	return &msgReader{r: bufio.NewReaderSize(r, 32<<10), max: maxBytes}
}

// next returns the type and body of the next message. The body is valid
// until the following call.
func (m *msgReader) next() (byte, []byte, error) {
	if _, err := io.ReadFull(m.r, m.hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(m.hdr[1:])) - 4
	if n < 0 {
		return 0, nil, fmt.Errorf("%w: %d for message %q", errBadLength, n+4, m.hdr[0])
	}
	if n > m.max {
		return 0, nil, fmt.Errorf("%w: %q has %d bytes, limit %d", errMessageTooLarge, m.hdr[0], n, m.max)
	}
	if cap(m.buf) < n {
		m.buf = make([]byte, n, max(n, 2*cap(m.buf)))
	}
	m.buf = m.buf[:n]
	if _, err := io.ReadFull(m.r, m.buf); err != nil {
		return 0, nil, fmt.Errorf("read %q body: %w", m.hdr[0], unexpectedEOF(err))
	}
	return m.hdr[0], m.buf, nil
}

// startup reads an untyped startup-phase packet and returns its body
// starting with the request code.
func (m *msgReader) startup() ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(m.r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(lenBuf[:])) - 4
	if n < 4 || n > maxStartupBytes {
		return nil, fmt.Errorf("%w: startup packet of %d bytes", errBadLength, n+4)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(m.r, body); err != nil {
		return nil, fmt.Errorf("read startup packet: %w", unexpectedEOF(err))
	}
	return body, nil
}

// buffered reports how many bytes are already read from the socket. The
// proxy flushes its output only when the input side has nothing buffered,
// which coalesces pipelined messages without delaying the last one.
func (m *msgReader) buffered() int {
	return m.r.Buffered()
}

func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// writeRaw appends one message with its header.
func writeRaw(w *bufio.Writer, typ byte, body []byte) error {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(body)+4)) //nolint:gosec // body is bounded by msgReader.max
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// encoder is implemented by every pgproto3 message.
type encoder interface {
	Encode(dst []byte) ([]byte, error)
}

// writeMsg encodes msg into w.
func writeMsg(w *bufio.Writer, scratch *[]byte, msg encoder) error {
	b, err := msg.Encode((*scratch)[:0])
	if err != nil {
		return fmt.Errorf("encode %T: %w", msg, err)
	}
	*scratch = b
	_, err = w.Write(b)
	return err
}

// cstrings splits the leading NUL-terminated strings of b.
func cstrings(b []byte, n int) ([]string, bool) {
	out := make([]string, 0, n)
	for range n {
		i := indexNUL(b)
		if i < 0 {
			return nil, false
		}
		out = append(out, string(b[:i]))
		b = b[i+1:]
	}
	return out, true
}

func indexNUL(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}
