package resp

import (
	"bytes"
	"testing"
)

var fuzzSeeds = []string{
	"+OK\r\n",
	"-ERR unknown command\r\n",
	":-12\r\n",
	"$5\r\nhello\r\n",
	"$-1\r\n",
	"*-1\r\n",
	"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n",
	"_\r\n",
	"#t\r\n",
	",1.5e3\r\n",
	"(12345678901234567890\r\n",
	"!3\r\nERR\r\n",
	"=7\r\ntxt:abc\r\n",
	"%1\r\n+k\r\n:1\r\n",
	"~1\r\n+a\r\n",
	">2\r\n+message\r\n+x\r\n",
	"|1\r\n+ttl\r\n:3\r\n*1\r\n:2\r\n",
	"*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n",
	"PING\r\n",
	"$?\r\n;1\r\na\r\n;0\r\n",
}

// FuzzReadValue checks that arbitrary input never panics, that ReadRaw
// consumes exactly the bytes of the frame ReadValue decodes, and that
// decode(encode(x)) == x.
func FuzzReadValue(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add([]byte(s))
	}
	lim := Limits{MaxBulk: 1 << 16, MaxElems: 1 << 10, MaxDepth: 16, MaxLine: 1 << 12}
	f.Fuzz(func(t *testing.T, in []byte) {
		v, err := NewReader(bytes.NewReader(in), lim).ReadValue()
		raw, k, rawErr := NewReader(bytes.NewReader(in), lim).ReadRaw(nil)
		if (err == nil) != (rawErr == nil) {
			t.Fatalf("ReadValue err %v, ReadRaw err %v", err, rawErr)
		}
		if err != nil {
			return
		}
		if k != v.Kind {
			t.Fatalf("ReadRaw kind %v, ReadValue kind %v", k, v.Kind)
		}
		if !bytes.HasPrefix(in, raw) {
			t.Fatalf("ReadRaw returned bytes that are not a prefix of the input")
		}
		fromRaw, err := NewReader(bytes.NewReader(raw), lim).ReadValue()
		if err != nil || !Equal(fromRaw, v) {
			t.Fatalf("raw frame decodes differently: %v", err)
		}
		enc := AppendValue(nil, v)
		back, err := NewReader(bytes.NewReader(enc), lim).ReadValue()
		if err != nil {
			t.Fatalf("re-encoded value does not decode: %v\n%q", err, enc)
		}
		if !Equal(back, v) {
			t.Fatalf("decode(encode(x)) != x for %q", enc)
		}
	})
}

// FuzzReadCommand checks that request parsing never panics and that Raw
// always holds a well-formed multibulk with the same arguments.
func FuzzReadCommand(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add([]byte(s))
	}
	lim := Limits{MaxBulk: 1 << 16, MaxElems: 1 << 10, MaxDepth: 16, MaxLine: 1 << 12}
	f.Fuzz(func(t *testing.T, in []byte) {
		var c Command
		if err := NewReader(bytes.NewReader(in), lim).ReadCommand(&c); err != nil || len(c.Args) == 0 {
			return
		}
		var back Command
		if err := NewReader(bytes.NewReader(c.Raw), lim).ReadCommand(&back); err != nil {
			t.Fatalf("Raw does not parse: %v", err)
		}
		if len(back.Args) != len(c.Args) {
			t.Fatalf("Raw has %d args, want %d", len(back.Args), len(c.Args))
		}
		for i := range c.Args {
			if !bytes.Equal(back.Args[i], c.Args[i]) {
				t.Fatalf("arg %d differs", i)
			}
		}
		if !bytes.Equal(AppendCommand(nil, c.Args...), c.Raw) {
			t.Fatalf("Raw is not the canonical encoding of Args")
		}
	})
}
