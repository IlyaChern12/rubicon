package resp

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func bulk(s string) Value { return BulkString([]byte(s)) }

func TestReadValue(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want Value
	}{
		{"simple", "+OK\r\n", SimpleString("OK")},
		{"empty simple", "+\r\n", SimpleString("")},
		{"error", "-NOSCRIPT No matching script\r\n", ErrorValue("NOSCRIPT No matching script")},
		{"integer", ":1000\r\n", Integer(1000)},
		{"negative integer", ":-42\r\n", Integer(-42)},
		{"min int64", ":-9223372036854775808\r\n", Integer(-9223372036854775808)},
		{"bulk", "$5\r\nhello\r\n", bulk("hello")},
		{"empty bulk", "$0\r\n\r\n", bulk("")},
		{"bulk with CRLF inside", "$4\r\na\r\nb\r\n", bulk("a\r\nb")},
		{"null bulk", "$-1\r\n", Value{Kind: KindBulkString, Nil: true}},
		{"null array", "*-1\r\n", Value{Kind: KindArray, Nil: true}},
		{"empty array", "*0\r\n", Value{Kind: KindArray}},
		{"array", "*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", ArrayOf(bulk("GET"), bulk("k"))},
		{"nested", "*2\r\n*1\r\n:1\r\n+x\r\n", ArrayOf(ArrayOf(Integer(1)), SimpleString("x"))},
		{"null", "_\r\n", Value{Kind: KindNull}},
		{"true", "#t\r\n", Value{Kind: KindBoolean, Int: 1}},
		{"false", "#f\r\n", Value{Kind: KindBoolean}},
		{"double", ",3.14\r\n", Value{Kind: KindDouble, Str: []byte("3.14")}},
		{"double exp", ",1.5e-3\r\n", Value{Kind: KindDouble, Str: []byte("1.5e-3")}},
		{"double inf", ",-inf\r\n", Value{Kind: KindDouble, Str: []byte("-inf")}},
		{"big number", "(3492890328409238509324850943850943825024385\r\n", Value{Kind: KindBigNumber, Str: []byte("3492890328409238509324850943850943825024385")}},
		{"bulk error", "!21\r\nSYNTAX invalid syntax\r\n", Value{Kind: KindBulkError, Str: []byte("SYNTAX invalid syntax")}},
		{"verbatim", "=15\r\ntxt:Some string\r\n", Value{Kind: KindVerbatim, Str: []byte("txt:Some string")}},
		{"map", "%2\r\n+first\r\n:1\r\n+second\r\n:2\r\n", Value{Kind: KindMap, Elems: []Value{SimpleString("first"), Integer(1), SimpleString("second"), Integer(2)}}},
		{"set", "~2\r\n+a\r\n+b\r\n", Value{Kind: KindSet, Elems: []Value{SimpleString("a"), SimpleString("b")}}},
		{"push", ">3\r\n$7\r\nmessage\r\n$2\r\nch\r\n$3\r\nmsg\r\n", Value{Kind: KindPush, Elems: []Value{bulk("message"), bulk("ch"), bulk("msg")}}},
		{
			"attribute",
			"|1\r\n+key-popularity\r\n%1\r\n$1\r\na\r\n,0.19\r\n*1\r\n:2\r\n",
			Value{
				Kind:  KindArray,
				Elems: []Value{Integer(2)},
				Attrs: []Value{SimpleString("key-popularity"), {Kind: KindMap, Elems: []Value{bulk("a"), {Kind: KindDouble, Str: []byte("0.19")}}}},
			},
		},
		{
			"attribute inside array",
			"*2\r\n|1\r\n+ttl\r\n:3\r\n+a\r\n+b\r\n",
			ArrayOf(Value{Kind: KindSimpleString, Str: []byte("a"), Attrs: []Value{SimpleString("ttl"), Integer(3)}}, SimpleString("b")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewReader(strings.NewReader(tt.in), Limits{})
			got, err := r.ReadValue()
			if err != nil {
				t.Fatalf("ReadValue: %v", err)
			}
			if !Equal(got, tt.want) {
				t.Fatalf("ReadValue = %#v, want %#v", got, tt.want)
			}

			r = NewReader(strings.NewReader(tt.in), Limits{})
			raw, k, err := r.ReadRaw(nil)
			if err != nil {
				t.Fatalf("ReadRaw: %v", err)
			}
			if string(raw) != tt.in {
				t.Fatalf("ReadRaw = %q, want %q", raw, tt.in)
			}
			if k != tt.want.Kind {
				t.Fatalf("ReadRaw kind = %v, want %v", k, tt.want.Kind)
			}

			if enc := AppendValue(nil, got); string(enc) != tt.in {
				t.Fatalf("AppendValue = %q, want %q", enc, tt.in)
			}
		})
	}
}

func TestReadValueErrors(t *testing.T) {
	small := Limits{MaxBulk: 8, MaxElems: 4, MaxDepth: 2, MaxLine: 16}
	tests := []struct {
		name    string
		in      string
		lim     Limits
		wantErr error
	}{
		{"unknown type", "@x\r\n", Limits{}, ErrProtocol},
		{"empty line", "\r\n", Limits{}, ErrProtocol},
		{"bare LF", "+OK\n", Limits{}, ErrProtocol},
		{"bad integer", ":12a\r\n", Limits{}, ErrProtocol},
		{"empty integer", ":\r\n", Limits{}, ErrProtocol},
		{"lone minus", ":-\r\n", Limits{}, ErrProtocol},
		{"plus integer", ":+1\r\n", Limits{}, ErrProtocol},
		{"overflow", ":9223372036854775808\r\n", Limits{}, ErrProtocol},
		{"negative overflow", ":-9223372036854775809\r\n", Limits{}, ErrProtocol},
		{"huge overflow", ":99999999999999999999999\r\n", Limits{}, ErrProtocol},
		{"negative length", "$-2\r\n", Limits{}, ErrProtocol},
		{"leading zero length", "$01\r\nx\r\n", Limits{}, ErrProtocol},
		{"streamed bulk", "$?\r\n;3\r\nabc\r\n;0\r\n", Limits{}, ErrProtocol},
		{"bulk without CRLF", "$3\r\nabcde\r\n", Limits{}, ErrProtocol},
		{"bulk too big", "$9\r\n123456789\r\n", small, ErrProtocol},
		{"array too big", "*5\r\n:1\r\n:1\r\n:1\r\n:1\r\n:1\r\n", small, ErrProtocol},
		{"map too big", "%3\r\n:1\r\n:1\r\n:1\r\n:1\r\n:1\r\n:1\r\n", small, ErrProtocol},
		{"too deep", "*1\r\n*1\r\n*1\r\n:1\r\n", small, ErrProtocol},
		{"line too long", "+0123456789abcdefXYZ\r\n", small, ErrProtocol},
		{"null with payload", "_x\r\n", Limits{}, ErrProtocol},
		{"bad boolean", "#x\r\n", Limits{}, ErrProtocol},
		{"bad double", ",1.2.3\r\n", Limits{}, ErrProtocol},
		{"hex double", ",0x1p3\r\n", Limits{}, ErrProtocol},
		{"empty double", ",\r\n", Limits{}, ErrProtocol},
		{"bad big number", "(12x\r\n", Limits{}, ErrProtocol},
		{"empty big number", "(-\r\n", Limits{}, ErrProtocol},
		{"verbatim without format", "=3\r\nabc\r\n", Limits{}, ErrProtocol},
		{"null map", "%-1\r\n", Limits{}, ErrProtocol},
		{"truncated bulk", "$5\r\nhel", Limits{}, io.ErrUnexpectedEOF},
		{"truncated line", "+OK", Limits{}, io.ErrUnexpectedEOF},
		{"truncated array", "*2\r\n:1\r\n", Limits{}, io.ErrUnexpectedEOF},
		{"truncated attribute", "|1\r\n+a\r\n+b\r\n", Limits{}, io.ErrUnexpectedEOF},
		{"empty input", "", Limits{}, io.EOF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewReader(strings.NewReader(tt.in), tt.lim).ReadValue()
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ReadValue error = %v, want %v", err, tt.wantErr)
			}
			_, _, err = NewReader(strings.NewReader(tt.in), tt.lim).ReadRaw(nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ReadRaw error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestReadLongLine(t *testing.T) {
	long := strings.Repeat("x", 40<<10)
	r := NewReader(strings.NewReader("+"+long+"\r\n:1\r\n"), Limits{})
	v, err := r.ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if string(v.Str) != long {
		t.Fatalf("got %d bytes, want %d", len(v.Str), len(long))
	}
	if v, err = r.ReadValue(); err != nil || v.Int != 1 {
		t.Fatalf("next frame = %v, %v", v, err)
	}

	tooLong := strings.Repeat("x", 70<<10)
	_, err = NewReader(strings.NewReader("+"+tooLong+"\r\n"), Limits{}).ReadValue()
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("error = %v, want ErrProtocol", err)
	}
}

func TestReadPipeline(t *testing.T) {
	in := "+OK\r\n:1\r\n$-1\r\n>2\r\n+invalidate\r\n*1\r\n$1\r\nk\r\n*1\r\n+x\r\n"
	r := NewReader(strings.NewReader(in), Limits{})
	var kinds []Kind
	var buf []byte
	for {
		var k Kind
		var err error
		buf, k, err = r.ReadRaw(buf[:0])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	want := []Kind{KindSimpleString, KindInteger, KindBulkString, KindPush, KindArray}
	if !bytes.Equal(kindBytes(kinds), kindBytes(want)) {
		t.Fatalf("kinds = %q, want %q", kindBytes(kinds), kindBytes(want))
	}
}

func kindBytes(ks []Kind) []byte {
	b := make([]byte, len(ks))
	for i, k := range ks {
		b[i] = byte(k)
	}
	return b
}

func TestValueHelpers(t *testing.T) {
	if !NullFor(RESP2).IsNull() || !NullFor(RESP3).IsNull() {
		t.Fatal("NullFor is not null")
	}
	if got := string(AppendValue(nil, NullFor(RESP2))); got != "$-1\r\n" {
		t.Fatalf("RESP2 null = %q", got)
	}
	if got := string(AppendValue(nil, NullFor(RESP3))); got != "_\r\n" {
		t.Fatalf("RESP3 null = %q", got)
	}
	e := ErrorValue("READONLY You can't write against a read only replica.")
	if !e.IsError() || e.ErrorCode() != "READONLY" {
		t.Fatalf("ErrorCode = %q", e.ErrorCode())
	}
	if SimpleString("OK").ErrorCode() != "" {
		t.Fatal("non-error has an error code")
	}
	for _, k := range []Kind{
		KindSimpleString, KindError, KindInteger, KindBulkString, KindArray, KindNull, KindBoolean, KindDouble,
		KindBigNumber, KindBulkError, KindVerbatim, KindMap, KindSet, KindPush, KindAttribute, KindInvalid,
	} {
		if k.String() == "" {
			t.Fatalf("empty name for kind %d", k)
		}
	}
	if Equal(ArrayOf(Integer(1)), ArrayOf(Integer(2))) {
		t.Fatal("different arrays are equal")
	}
	if Equal(Value{Kind: KindArray, Attrs: []Value{Integer(1), Integer(2)}}, Value{Kind: KindArray}) {
		t.Fatal("attributes ignored by Equal")
	}
}

func TestReadCommand(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"multibulk", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n", []string{"SET", "k", "v"}},
		{"binary arg", "*2\r\n$3\r\nGET\r\n$3\r\na\r\n\r\n", []string{"GET", "a\r\n"}},
		{"inline", "PING\r\n", []string{"PING"}},
		{"inline args", "set  k \tv\r\n", []string{"set", "k", "v"}},
		{"empty inline", "\r\n", nil},
		{"empty array", "*0\r\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c Command
			if err := NewReader(strings.NewReader(tt.in), Limits{}).ReadCommand(&c); err != nil {
				t.Fatal(err)
			}
			if len(c.Args) != len(tt.want) {
				t.Fatalf("args = %q, want %q", c.Args, tt.want)
			}
			for i := range tt.want {
				if string(c.Args[i]) != tt.want[i] {
					t.Fatalf("arg %d = %q, want %q", i, c.Args[i], tt.want[i])
				}
			}
			if len(tt.want) > 0 {
				var back Command
				if err := NewReader(bytes.NewReader(c.Raw), Limits{}).ReadCommand(&back); err != nil {
					t.Fatalf("Raw does not parse: %v", err)
				}
				if len(back.Args) != len(c.Args) {
					t.Fatalf("Raw args = %q", back.Args)
				}
			}
		})
	}
}

func TestReadCommandReuse(t *testing.T) {
	in := "*2\r\n$3\r\nGET\r\n$5\r\nfirst\r\n*2\r\n$3\r\nDEL\r\n$1\r\nx\r\n"
	r := NewReader(strings.NewReader(in), Limits{})
	var c Command
	if err := r.ReadCommand(&c); err != nil {
		t.Fatal(err)
	}
	if !c.Is("GET") || string(c.Args[1]) != "first" {
		t.Fatalf("first = %q", c.Args)
	}
	if err := r.ReadCommand(&c); err != nil {
		t.Fatal(err)
	}
	if !c.Is("DEL") || c.Is("GET") || string(c.Name()) != "DEL" || len(c.Args) != 2 {
		t.Fatalf("second = %q", c.Args)
	}
	if err := r.ReadCommand(&c); !errors.Is(err, io.EOF) {
		t.Fatalf("after last = %v", err)
	}
	var empty Command
	if empty.Name() != nil || empty.Is("GET") {
		t.Fatal("empty command has a name")
	}
}

func TestReadCommandErrors(t *testing.T) {
	tests := []struct {
		name string
		in   string
		lim  Limits
	}{
		{"integer argument", "*2\r\n$3\r\nGET\r\n:1\r\n", Limits{}},
		{"nested array", "*1\r\n*1\r\n$1\r\nx\r\n", Limits{}},
		{"null argument", "*1\r\n$-1\r\n", Limits{}},
		{"too many inline args", "a b c d e\r\n", Limits{MaxElems: 4}},
		{"too many args", "*5\r\n$1\r\na\r\n$1\r\na\r\n$1\r\na\r\n$1\r\na\r\n$1\r\na\r\n", Limits{MaxElems: 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c Command
			err := NewReader(strings.NewReader(tt.in), tt.lim).ReadCommand(&c)
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestEqualFold(t *testing.T) {
	tests := []struct {
		b    string
		s    string
		want bool
	}{
		{"evalsha", "EVALSHA", true},
		{"EvAl", "EVAL", true},
		{"EVAL", "EVALSHA", false},
		{"eval{", "EVAL[", false},
		{"", "", true},
	}
	for _, tt := range tests {
		if got := EqualFold([]byte(tt.b), tt.s); got != tt.want {
			t.Errorf("EqualFold(%q, %q) = %v", tt.b, tt.s, got)
		}
	}
}
