package resp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
)

// ErrProtocol is wrapped by every error caused by malformed input. A proxy
// session that sees it must close the connection: the stream position is
// lost.
var ErrProtocol = errors.New("resp: protocol error")

// Limits bound what a Reader accepts from the peer.
type Limits struct {
	// MaxBulk is the largest payload of a bulk string, bulk error or
	// verbatim string.
	MaxBulk int
	// MaxElems is the largest number of nested frames in one aggregate; a
	// map of n pairs counts as 2n.
	MaxElems int
	// MaxDepth is the deepest nesting of aggregates.
	MaxDepth int
	// MaxLine is the longest header line, simple string, error or inline
	// command, without CRLF.
	MaxLine int
}

// DefaultLimits returns limits that fit the commands and replies of
// redsync and Redisson with a wide margin and keep a hostile peer from
// making the gateway allocate gigabytes.
func DefaultLimits() Limits {
	return Limits{
		MaxBulk:  64 << 20,
		MaxElems: 1 << 20,
		MaxDepth: 64,
		MaxLine:  64 << 10,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxBulk <= 0 {
		l.MaxBulk = d.MaxBulk
	}
	if l.MaxElems <= 0 {
		l.MaxElems = d.MaxElems
	}
	if l.MaxDepth <= 0 {
		l.MaxDepth = d.MaxDepth
	}
	if l.MaxLine <= 0 {
		l.MaxLine = d.MaxLine
	}
	return l
}

// readerBufSize matches the 16 KiB query buffer chunk of Redis itself.
const readerBufSize = 16 << 10

// Reader decodes RESP frames from a stream. It is not safe for concurrent
// use.
type Reader struct {
	br   *bufio.Reader
	lim  Limits
	long []byte
}

// NewReader returns a Reader with its own buffer. Zero fields of lim take
// the values of DefaultLimits.
func NewReader(r io.Reader, lim Limits) *Reader {
	return &Reader{br: bufio.NewReaderSize(r, readerBufSize), lim: lim.withDefaults()}
}

// Buffered returns the number of bytes already read from the stream but not
// yet decoded. A proxy uses it to decide when a pipeline has been drained
// and the writer should be flushed.
func (r *Reader) Buffered() int { return r.br.Buffered() }

// ReadValue decodes the next frame into a newly allocated Value.
func (r *Reader) ReadValue() (Value, error) {
	var v Value
	_, err := r.frame(0, nil, &v)
	return v, err
}

// ReadRaw appends the next complete frame, exactly as received, to dst and
// returns the extended slice and the frame kind. An attribute frame is
// returned together with the value it annotates, and the kind is that of
// the value. Nothing but the bytes in dst is allocated, so forwarding
// replies through ReadRaw with a reused buffer is allocation-free.
func (r *Reader) ReadRaw(dst []byte) ([]byte, Kind, error) {
	k, err := r.frame(0, &dst, nil)
	return dst, k, err
}

// readLine returns the next line without CRLF. The slice is valid until the
// next read.
func (r *Reader) readLine() ([]byte, error) {
	b, err := r.br.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		r.long = append(r.long[:0], b...)
		for errors.Is(err, bufio.ErrBufferFull) {
			if len(r.long) > r.lim.MaxLine+2 {
				return nil, fmt.Errorf("%w: line longer than %d bytes", ErrProtocol, r.lim.MaxLine)
			}
			b, err = r.br.ReadSlice('\n')
			r.long = append(r.long, b...)
		}
		b = r.long
	}
	if err != nil {
		if errors.Is(err, io.EOF) && len(b) > 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if len(b) < 2 || b[len(b)-2] != '\r' {
		return nil, fmt.Errorf("%w: line not terminated by CRLF", ErrProtocol)
	}
	if len(b)-2 > r.lim.MaxLine {
		return nil, fmt.Errorf("%w: line longer than %d bytes", ErrProtocol, r.lim.MaxLine)
	}
	return b[:len(b)-2], nil
}

// frame decodes one frame. When raw is not nil the received bytes are
// appended to it; when v is not nil the decoded value is stored there.
func (r *Reader) frame(depth int, raw *[]byte, v *Value) (Kind, error) {
	line, err := r.readLine()
	if err != nil {
		return KindInvalid, err
	}
	if len(line) == 0 {
		return KindInvalid, fmt.Errorf("%w: empty line", ErrProtocol)
	}
	if raw != nil {
		*raw = append(*raw, line...)
		*raw = append(*raw, '\r', '\n')
	}
	k, body := Kind(line[0]), line[1:]
	switch {
	case k == KindSimpleString || k == KindError:
		if v != nil {
			v.Kind, v.Str = k, clone(body)
		}
	case k == KindInteger:
		n, err := parseInt(body)
		if err != nil {
			return k, err
		}
		if v != nil {
			v.Kind, v.Int = k, n
		}
	case k == KindNull:
		if len(body) != 0 {
			return k, fmt.Errorf("%w: null with payload", ErrProtocol)
		}
		if v != nil {
			v.Kind = k
		}
	case k == KindBoolean:
		if len(body) != 1 || (body[0] != 't' && body[0] != 'f') {
			return k, fmt.Errorf("%w: bad boolean %q", ErrProtocol, body)
		}
		if v != nil {
			v.Kind = k
			if body[0] == 't' {
				v.Int = 1
			}
		}
	case k == KindDouble:
		if !validDouble(body) {
			return k, fmt.Errorf("%w: bad double %q", ErrProtocol, body)
		}
		if v != nil {
			v.Kind, v.Str = k, clone(body)
		}
	case k == KindBigNumber:
		if !validBigNumber(body) {
			return k, fmt.Errorf("%w: bad big number %q", ErrProtocol, body)
		}
		if v != nil {
			v.Kind, v.Str = k, clone(body)
		}
	case k.isBlob():
		return k, r.blob(k, body, raw, v)
	case k.isAggregate():
		return r.aggregate(k, body, depth, raw, v)
	default:
		return KindInvalid, fmt.Errorf("%w: unknown type byte %q", ErrProtocol, line[0])
	}
	return k, nil
}

func (r *Reader) blob(k Kind, body []byte, raw *[]byte, v *Value) error {
	n, err := parseLen(body)
	if err != nil {
		return err
	}
	if n == -1 && k == KindBulkString {
		if v != nil {
			v.Kind, v.Nil = k, true
		}
		return nil
	}
	if n < 0 || n > int64(r.lim.MaxBulk) {
		return fmt.Errorf("%w: %s length %d out of range", ErrProtocol, k, n)
	}
	size := int(n) + 2
	var payload []byte
	if raw != nil {
		start := len(*raw)
		*raw = grow(*raw, size)
		payload = (*raw)[start : start+size]
	} else {
		payload = make([]byte, size)
	}
	if _, err := io.ReadFull(r.br, payload); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	if payload[size-2] != '\r' || payload[size-1] != '\n' {
		return fmt.Errorf("%w: %s not terminated by CRLF", ErrProtocol, k)
	}
	payload = payload[:size-2]
	if k == KindVerbatim && (len(payload) < 4 || payload[3] != ':') {
		return fmt.Errorf("%w: verbatim string without format", ErrProtocol)
	}
	if v != nil {
		v.Kind = k
		if raw != nil {
			v.Str = clone(payload)
		} else {
			v.Str = payload
		}
	}
	return nil
}

func (r *Reader) aggregate(k Kind, body []byte, depth int, raw *[]byte, v *Value) (Kind, error) {
	n, err := parseLen(body)
	if err != nil {
		return k, err
	}
	if n == -1 && k == KindArray {
		if v != nil {
			v.Kind, v.Nil = k, true
		}
		return k, nil
	}
	count := n
	if k == KindMap || k == KindAttribute {
		count = 2 * n
	}
	if n < 0 || count > int64(r.lim.MaxElems) {
		return k, fmt.Errorf("%w: %s size %d out of range", ErrProtocol, k, n)
	}
	if depth >= r.lim.MaxDepth {
		return k, fmt.Errorf("%w: nesting deeper than %d", ErrProtocol, r.lim.MaxDepth)
	}
	var elems []Value
	if v != nil && count > 0 {
		// The declared count is untrusted, so the slice grows with the
		// elements actually received.
		elems = make([]Value, 0, min(count, 64))
	}
	for range count {
		var child *Value
		if v != nil {
			elems = append(elems, Value{})
			child = &elems[len(elems)-1]
		}
		if _, err := r.frame(depth+1, raw, child); err != nil {
			return k, midFrame(err)
		}
	}
	if k != KindAttribute {
		if v != nil {
			v.Kind, v.Elems = k, elems
		}
		return k, nil
	}
	// An attribute is not a reply of its own: it annotates the next frame.
	var next *Value
	if v != nil {
		next = &Value{}
	}
	nk, err := r.frame(depth, raw, next)
	if err != nil {
		return nk, midFrame(err)
	}
	if v != nil {
		*v = *next
		elems = append(elems, next.Attrs...)
		v.Attrs = elems
	}
	return nk, nil
}

// midFrame turns a clean EOF inside an aggregate into ErrUnexpectedEOF:
// only a stream that ends between frames ends cleanly.
func midFrame(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func clone(b []byte) []byte {
	if len(b) == 0 {
		return []byte{}
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func grow(b []byte, n int) []byte {
	if cap(b)-len(b) < n {
		nb := make([]byte, len(b), 2*cap(b)+n)
		copy(nb, b)
		b = nb
	}
	return b[:len(b)+n]
}

// parseInt parses a signed decimal integer without allocating.
func parseInt(b []byte) (int64, error) {
	if len(b) == 0 {
		return 0, fmt.Errorf("%w: empty integer", ErrProtocol)
	}
	neg := false
	if b[0] == '-' {
		neg = true
		b = b[1:]
		if len(b) == 0 {
			return 0, fmt.Errorf("%w: bad integer", ErrProtocol)
		}
	}
	var n uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%w: bad integer", ErrProtocol)
		}
		d := uint64(c - '0')
		if n > (math.MaxUint64-d)/10 {
			return 0, fmt.Errorf("%w: integer overflow", ErrProtocol)
		}
		n = n*10 + d
	}
	if neg {
		if n > 1<<63 {
			return 0, fmt.Errorf("%w: integer overflow", ErrProtocol)
		}
		return -int64(n-1) - 1, nil //nolint:gosec // n-1 fits in int64 after the check above
	}
	if n > math.MaxInt64 {
		return 0, fmt.Errorf("%w: integer overflow", ErrProtocol)
	}
	return int64(n), nil
}

// parseLen parses the length of a blob or aggregate; -1 is the RESP2 null.
// Leading zeros are refused as Redis refuses them, so that the gateway
// never reads a request differently from the server behind it.
func parseLen(b []byte) (int64, error) {
	if len(b) > 1 && b[0] == '0' {
		return 0, fmt.Errorf("%w: length with leading zero", ErrProtocol)
	}
	n, err := parseInt(b)
	if err != nil {
		return 0, err
	}
	if n < -1 {
		return 0, fmt.Errorf("%w: negative length %d", ErrProtocol, n)
	}
	return n, nil
}

func validDouble(b []byte) bool {
	switch string(b) {
	case "inf", "-inf", "nan":
		return true
	case "":
		return false
	}
	for _, c := range b {
		if (c < '0' || c > '9') && c != '-' && c != '+' && c != '.' && c != 'e' && c != 'E' {
			return false
		}
	}
	_, err := strconv.ParseFloat(string(b), 64)
	return err == nil
}

func validBigNumber(b []byte) bool {
	if len(b) > 0 && (b[0] == '-' || b[0] == '+') {
		b = b[1:]
	}
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
