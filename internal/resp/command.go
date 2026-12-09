package resp

import (
	"bytes"
	"fmt"
)

// Command is a client request: an array of bulk strings.
//
// Raw is the request in the multibulk encoding and Args point into Raw, so
// a Command is valid only until the next ReadCommand into it. Reusing one
// Command per connection keeps the read path free of allocations once its
// buffers have grown to the working size.
type Command struct {
	Raw  []byte
	Args [][]byte
}

// Name returns the first argument, or nil for an empty command.
func (c *Command) Name() []byte {
	if len(c.Args) == 0 {
		return nil
	}
	return c.Args[0]
}

// Is reports whether the command name equals name, ignoring ASCII case.
// name must be upper case.
func (c *Command) Is(name string) bool {
	return len(c.Args) > 0 && EqualFold(c.Args[0], name)
}

// EqualFold reports whether b equals the upper-case ASCII string s,
// ignoring the case of b.
func EqualFold(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range len(b) {
		c := b[i]
		if 'a' <= c && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c != s[i] {
			return false
		}
	}
	return true
}

// ReadCommand reads the next client request into c. Besides multibulk
// arrays it accepts the inline form that redis-cli and telnet users send,
// re-encoding it as multibulk so that Raw can be forwarded to Redis. An
// empty line or an empty array yields a command without arguments, which
// Redis silently ignores.
func (r *Reader) ReadCommand(c *Command) error {
	b, err := r.br.Peek(1)
	if err != nil {
		return err
	}
	if b[0] == byte(KindArray) {
		raw, _, err := r.ReadRaw(c.Raw[:0])
		c.Raw = raw
		if err != nil {
			return err
		}
	} else {
		line, err := r.readLine()
		if err != nil {
			return err
		}
		fields := bytes.Fields(line)
		if len(fields) > r.lim.MaxElems {
			return fmt.Errorf("%w: inline command with %d arguments", ErrProtocol, len(fields))
		}
		if len(fields) == 0 {
			c.Raw = c.Raw[:0]
			c.Args = c.Args[:0]
			return nil
		}
		c.Raw = AppendCommand(c.Raw[:0], fields...)
	}
	c.Args, err = splitArgs(c.Raw, c.Args[:0])
	return err
}

// splitArgs slices the bulk strings of a multibulk request already checked
// by ReadRaw. It only verifies that every element is a bulk string.
func splitArgs(raw []byte, args [][]byte) ([][]byte, error) {
	header, rest, _ := bytes.Cut(raw, []byte("\r\n"))
	n, err := parseLen(header[1:])
	if err != nil {
		return args, err
	}
	for range n {
		if len(rest) == 0 || rest[0] != byte(KindBulkString) {
			return args, fmt.Errorf("%w: command argument is not a bulk string", ErrProtocol)
		}
		var line []byte
		line, rest, _ = bytes.Cut(rest, []byte("\r\n"))
		size, err := parseLen(line[1:])
		if err != nil {
			return args, err
		}
		if size < 0 {
			return args, fmt.Errorf("%w: null command argument", ErrProtocol)
		}
		args = append(args, rest[:size:size])
		rest = rest[size+2:]
	}
	return args, nil
}
