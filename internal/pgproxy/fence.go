package pgproxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// errNotASCII keeps literals free of bytes whose meaning depends on
// client_encoding: in SJIS or BIG5 a trailing byte may equal a quote or a
// backslash, which breaks escaping.
var errNotASCII = errors.New("literal must be printable ASCII")

// quoteLiteral returns s as an SQL string literal. With
// standard_conforming_strings off a backslash is an escape character in
// plain literals, so the E” form with escaped backslashes is used.
func quoteLiteral(s string, standardStrings bool) (string, error) {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e {
			return "", fmt.Errorf("%w: byte 0x%02x at %d", errNotASCII, c, i)
		}
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	if !standardStrings {
		b.WriteByte('E')
	}
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			b.WriteString("''")
		case c == '\\' && !standardStrings:
			b.WriteString(`\\`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String(), nil
}

// epochsJSON encodes the p_epochs argument. Non-ASCII characters of lock
// keys are written as \u escapes so the value is ASCII in any encoding.
func epochsJSON(set contracts.EpochSet) (string, error) {
	if len(set) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return "", fmt.Errorf("encode epochs: %w", err)
	}
	ascii := true
	for _, c := range raw {
		if c >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return string(raw), nil
	}
	var b strings.Builder
	for _, r := range string(raw) {
		switch {
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String(), nil
}

// viaSigner produces the fence.via mark: gateway_id|nonce|hmac, where the
// HMAC-SHA256 covers gateway_id|client|nonce. The trigger only checks that
// the mark is present; the signature lets an auditor tell a mark written
// by a gateway from one forged by a client that learned the format.
type viaSigner struct {
	gatewayID string
	secret    []byte
}

func (v viaSigner) sign(client contracts.ClientID) (string, error) {
	var nb [12]byte
	if _, err := rand.Read(nb[:]); err != nil {
		return "", fmt.Errorf("via nonce: %w", err)
	}
	nonce := hex.EncodeToString(nb[:])
	return v.gatewayID + "|" + nonce + "|" + v.mac(client, nonce), nil
}

func (v viaSigner) mac(client contracts.ClientID, nonce string) string {
	h := hmac.New(sha256.New, v.secret)
	h.Write([]byte(v.gatewayID + "|" + string(client) + "|" + nonce))
	return hex.EncodeToString(h.Sum(nil))
}

// VerifyVia checks a fence.via mark against the secret.
func VerifyVia(secret []byte, client contracts.ClientID, via string) bool {
	parts := strings.Split(via, "|")
	if len(parts) != 3 {
		return false
	}
	want := viaSigner{gatewayID: parts[0], secret: secret}.mac(client, parts[1])
	return hmac.Equal([]byte(want), []byte(parts[2]))
}

// fenceCall holds the arguments of one fence.enter call.
type fenceCall struct {
	client string
	epochs string
	via    string
}

// sql renders the call as a statement for the simple query protocol.
func (f fenceCall) sql(standardStrings bool) (string, error) {
	c, err := quoteLiteral(f.client, standardStrings)
	if err != nil {
		return "", fmt.Errorf("client id: %w", err)
	}
	e, err := quoteLiteral(f.epochs, standardStrings)
	if err != nil {
		return "", fmt.Errorf("epochs: %w", err)
	}
	v, err := quoteLiteral(f.via, standardStrings)
	if err != nil {
		return "", fmt.Errorf("via: %w", err)
	}
	return "SELECT " + contracts.FuncEnter + "(" + c + "," + e + "::jsonb," + v + ");", nil
}

// insertAt returns sql with prefix inserted before each offset. Offsets
// must be ascending.
func insertAt(sql string, offsets []int, prefix []string) string {
	var b strings.Builder
	n := len(sql)
	for _, p := range prefix {
		n += len(p)
	}
	b.Grow(n)
	last := 0
	for i, off := range offsets {
		b.WriteString(sql[last:off])
		b.WriteString(prefix[i])
		last = off
	}
	b.WriteString(sql[last:])
	return b.String()
}

// gatewayName returns a name for a statement or portal of the gateway.
// Clients cannot know the session counter, so names do not collide with
// theirs in practice.
func gatewayName(kind string, n uint64) string {
	return "rubicon_" + kind + "_" + strconv.FormatUint(n, 36)
}
