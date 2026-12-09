package resp

import (
	"bytes"
	"strconv"
)

// Kind is the type byte of a RESP frame.
type Kind byte

// RESP2 and RESP3 types. The value of each kind is its type byte on the wire.
const (
	KindInvalid      Kind = 0
	KindSimpleString Kind = '+'
	KindError        Kind = '-'
	KindInteger      Kind = ':'
	KindBulkString   Kind = '$'
	KindArray        Kind = '*'
	KindNull         Kind = '_'
	KindBoolean      Kind = '#'
	KindDouble       Kind = ','
	KindBigNumber    Kind = '('
	KindBulkError    Kind = '!'
	KindVerbatim     Kind = '='
	KindMap          Kind = '%'
	KindSet          Kind = '~'
	KindPush         Kind = '>'
	KindAttribute    Kind = '|'
)

func (k Kind) String() string {
	switch k {
	case KindSimpleString:
		return "simple string"
	case KindError:
		return "error"
	case KindInteger:
		return "integer"
	case KindBulkString:
		return "bulk string"
	case KindArray:
		return "array"
	case KindNull:
		return "null"
	case KindBoolean:
		return "boolean"
	case KindDouble:
		return "double"
	case KindBigNumber:
		return "big number"
	case KindBulkError:
		return "bulk error"
	case KindVerbatim:
		return "verbatim string"
	case KindMap:
		return "map"
	case KindSet:
		return "set"
	case KindPush:
		return "push"
	case KindAttribute:
		return "attribute"
	default:
		return "invalid(" + strconv.Itoa(int(k)) + ")"
	}
}

// isAggregate reports whether frames of kind k carry a count of nested
// frames instead of a payload.
func (k Kind) isAggregate() bool {
	switch k {
	case KindArray, KindMap, KindSet, KindPush, KindAttribute:
		return true
	default:
		return false
	}
}

// isBlob reports whether frames of kind k carry a length-prefixed payload.
func (k Kind) isBlob() bool {
	return k == KindBulkString || k == KindBulkError || k == KindVerbatim
}

// Proto is the protocol version negotiated on a connection with HELLO.
type Proto int

// Protocol versions.
const (
	RESP2 Proto = 2
	RESP3 Proto = 3
)

// Value is a decoded RESP frame.
//
// Str holds the payload of string-like kinds; for doubles and big numbers it
// keeps the text as received so that re-encoding is exact, and for verbatim
// strings it includes the three-letter format and the colon. Int holds
// integers and booleans (0 or 1). Elems holds the elements of arrays, sets
// and pushes, and alternating keys and values of maps. Nil marks the RESP2
// null bulk string ($-1) and null array (*-1). Attrs are the key-value pairs
// of a RESP3 attribute frame that preceded the value.
type Value struct {
	Kind  Kind
	Nil   bool
	Int   int64
	Str   []byte
	Elems []Value
	Attrs []Value
}

// SimpleString returns a simple string value.
func SimpleString(s string) Value { return Value{Kind: KindSimpleString, Str: []byte(s)} }

// ErrorValue returns an error value. msg starts with the error code, for
// example "TRYAGAIN generation is not known yet".
func ErrorValue(msg string) Value { return Value{Kind: KindError, Str: []byte(msg)} }

// Integer returns an integer value.
func Integer(n int64) Value { return Value{Kind: KindInteger, Int: n} }

// BulkString returns a bulk string value.
func BulkString(b []byte) Value { return Value{Kind: KindBulkString, Str: b} }

// ArrayOf returns an array value.
func ArrayOf(elems ...Value) Value { return Value{Kind: KindArray, Elems: elems} }

// NullFor returns the null reply of a protocol version: $-1 for RESP2 and _
// for RESP3. Commands such as SET NX reply with it.
func NullFor(p Proto) Value {
	if p == RESP3 {
		return Value{Kind: KindNull}
	}
	return Value{Kind: KindBulkString, Nil: true}
}

// IsNull reports whether v is any of the null encodings.
func (v Value) IsNull() bool {
	return v.Kind == KindNull || v.Nil
}

// IsError reports whether v is a simple or bulk error.
func (v Value) IsError() bool {
	return v.Kind == KindError || v.Kind == KindBulkError
}

// ErrorCode returns the first word of an error value, for example NOSCRIPT
// or READONLY, or "" if v is not an error.
func (v Value) ErrorCode() string {
	if !v.IsError() {
		return ""
	}
	code, _, _ := bytes.Cut(v.Str, []byte{' '})
	return string(code)
}

// Equal reports whether a and b encode to the same frame. Nil and empty
// slices are considered equal.
func Equal(a, b Value) bool {
	if a.Kind != b.Kind || a.Nil != b.Nil || a.Int != b.Int || !bytes.Equal(a.Str, b.Str) {
		return false
	}
	if len(a.Elems) != len(b.Elems) || len(a.Attrs) != len(b.Attrs) {
		return false
	}
	for i := range a.Elems {
		if !Equal(a.Elems[i], b.Elems[i]) {
			return false
		}
	}
	for i := range a.Attrs {
		if !Equal(a.Attrs[i], b.Attrs[i]) {
			return false
		}
	}
	return true
}
