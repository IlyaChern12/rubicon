package resp

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestWriter(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	steps := []func() error{
		func() error { return w.WriteValue(SimpleString("OK")) },
		func() error { return w.WriteValue(Integer(-7)) },
		func() error { return w.WriteValue(NullFor(RESP3)) },
		func() error { return w.WriteCommand([]byte("GET"), []byte("k")) },
		func() error { return w.WriteCommandString("SCRIPT", "LOAD", "return 1") },
		func() error { return w.WriteRaw([]byte("+raw\r\n")) },
		func() error { return w.WriteValue(Value{Kind: KindBoolean}) },
		func() error { return w.WriteValue(Value{Kind: KindArray, Nil: true}) },
		func() error { return w.WriteValue(Value{Kind: KindInvalid}) },
	}
	for i, s := range steps {
		if err := s(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if buf.Len() != 0 {
		t.Fatal("data sent before Flush")
	}
	if w.Buffered() == 0 {
		t.Fatal("nothing buffered")
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	want := "+OK\r\n:-7\r\n_\r\n*2\r\n$3\r\nGET\r\n$1\r\nk\r\n" +
		"*3\r\n$6\r\nSCRIPT\r\n$4\r\nLOAD\r\n$8\r\nreturn 1\r\n+raw\r\n#f\r\n*-1\r\n_\r\n"
	if buf.String() != want {
		t.Fatalf("got %q\nwant %q", buf.String(), want)
	}
}

type failingWriter struct{}

var errBroken = errors.New("broken pipe")

func (failingWriter) Write([]byte) (int, error) { return 0, errBroken }

func TestWriterErrors(t *testing.T) {
	w := NewWriter(failingWriter{})
	if err := w.WriteRaw(bytes.Repeat([]byte{'x'}, 64<<10)); !errors.Is(err, errBroken) {
		t.Fatalf("WriteRaw error = %v", err)
	}
	w = NewWriter(failingWriter{})
	_ = w.WriteValue(SimpleString("OK"))
	if err := w.Flush(); !errors.Is(err, errBroken) {
		t.Fatalf("Flush error = %v", err)
	}
}

func TestAppendMapDropsUnpaired(t *testing.T) {
	v := Value{Kind: KindMap, Elems: []Value{SimpleString("a"), Integer(1), SimpleString("orphan")}}
	if got := string(AppendValue(nil, v)); got != "%1\r\n+a\r\n:1\r\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRoundTripAllKinds(t *testing.T) {
	v := Value{
		Kind:  KindPush,
		Attrs: []Value{SimpleString("meta"), {Kind: KindBoolean, Int: 1}},
		Elems: []Value{
			{Kind: KindMap, Elems: []Value{bulk("k"), {Kind: KindSet, Elems: []Value{Integer(1), {Kind: KindNull}}}}},
			{Kind: KindVerbatim, Str: []byte("mkd:# title")},
			{Kind: KindBulkError, Str: []byte("ERR x")},
			{Kind: KindBigNumber, Str: []byte("-123456789012345678901234567890")},
			{Kind: KindDouble, Str: []byte("nan")},
			ErrorValue("ERR y"),
			{Kind: KindBulkString, Nil: true},
		},
	}
	enc := AppendValue(nil, v)
	got, err := NewReader(bytes.NewReader(enc), Limits{}).ReadValue()
	if err != nil {
		t.Fatal(err)
	}
	if !Equal(got, v) {
		t.Fatalf("round trip mismatch:\n%q", enc)
	}
	if !strings.HasPrefix(string(enc), "|1\r\n") {
		t.Fatalf("attribute not first: %q", enc)
	}
}
