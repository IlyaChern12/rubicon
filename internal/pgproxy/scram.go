package pgproxy

import (
	"bufio"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const scramMechanism = "SCRAM-SHA-256"

// ErrAuthFailed is returned when the client fails SCRAM authentication.
var ErrAuthFailed = errors.New("pgproxy: password authentication failed")

// Verifier is a stored SCRAM-SHA-256 verifier in the PostgreSQL format
// SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>. The gateway
// never needs the client password itself.
type Verifier struct {
	Iterations int
	Salt       []byte
	StoredKey  []byte
	ServerKey  []byte
}

// ParseVerifier parses the textual verifier format used by pg_authid and
// PgBouncer userlist files.
func ParseVerifier(s string) (Verifier, error) {
	rest, ok := strings.CutPrefix(s, scramMechanism+"$")
	if !ok {
		return Verifier{}, errors.New("verifier must start with SCRAM-SHA-256$")
	}
	iterSalt, keys, ok := strings.Cut(rest, "$")
	if !ok {
		return Verifier{}, errors.New("verifier has no key part")
	}
	iterStr, saltStr, ok := strings.Cut(iterSalt, ":")
	if !ok {
		return Verifier{}, errors.New("verifier has no salt")
	}
	storedStr, serverStr, ok := strings.Cut(keys, ":")
	if !ok {
		return Verifier{}, errors.New("verifier has no server key")
	}
	iter, err := strconv.Atoi(iterStr)
	if err != nil || iter < 1 {
		return Verifier{}, fmt.Errorf("verifier iterations %q", iterStr)
	}
	v := Verifier{Iterations: iter}
	for _, part := range []struct {
		dst *[]byte
		src string
	}{{&v.Salt, saltStr}, {&v.StoredKey, storedStr}, {&v.ServerKey, serverStr}} {
		b, err := base64.StdEncoding.DecodeString(part.src)
		if err != nil {
			return Verifier{}, fmt.Errorf("verifier base64: %w", err)
		}
		*part.dst = b
	}
	if len(v.StoredKey) != sha256.Size || len(v.ServerKey) != sha256.Size {
		return Verifier{}, errors.New("verifier keys must be 32 bytes")
	}
	return v, nil
}

// NewVerifier derives a verifier from a password. Passwords are used as
// is, without SASLprep, so non-ASCII passwords may not match verifiers
// produced by PostgreSQL.
func NewVerifier(password string, salt []byte, iterations int) (Verifier, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return Verifier{}, fmt.Errorf("derive salted password: %w", err)
	}
	clientKey := hmacSHA256(salted, []byte("Client Key"))
	stored := sha256.Sum256(clientKey)
	return Verifier{
		Iterations: iterations,
		Salt:       salt,
		StoredKey:  stored[:],
		ServerKey:  hmacSHA256(salted, []byte("Server Key")),
	}, nil
}

// String returns the textual form of the verifier.
func (v Verifier) String() string {
	enc := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("%s$%d:%s$%s:%s", scramMechanism, v.Iterations, enc(v.Salt), enc(v.StoredKey), enc(v.ServerKey))
}

// ClientAuth looks up the verifier of a role that clients use to log in
// to the gateway.
type ClientAuth interface {
	Verifier(user string) (Verifier, bool)
}

// Userlist maps roles to verifiers. It implements ClientAuth.
type Userlist map[string]Verifier

// Verifier implements ClientAuth.
func (u Userlist) Verifier(user string) (Verifier, bool) {
	v, ok := u[user]
	return v, ok
}

// LoadUserlist reads a file in the PgBouncer userlist format: one
// `"user" "SCRAM-SHA-256$..."` pair per line, ';' or '#' starts a comment.
// Plain-text and MD5 entries are rejected so that a leaked file does not
// reveal passwords.
func LoadUserlist(path string) (Userlist, error) {
	f, err := os.Open(path) //nolint:gosec // path comes from the gateway configuration
	if err != nil {
		return nil, fmt.Errorf("open userlist: %w", err)
	}
	defer f.Close()
	pairs, err := readQuotedPairs(f)
	if err != nil {
		return nil, fmt.Errorf("userlist %s: %w", path, err)
	}
	u := make(Userlist, len(pairs))
	for user, secret := range pairs {
		v, err := ParseVerifier(secret)
		if err != nil {
			return nil, fmt.Errorf("userlist %s: user %q: %w", path, user, err)
		}
		u[user] = v
	}
	return u, nil
}

// readQuotedPairs parses lines of two double-quoted strings. A doubled
// quote inside a string stands for one quote, as in PgBouncer.
func readQuotedPairs(r io.Reader) (map[string]string, error) {
	out := make(map[string]string)
	sc := bufio.NewScanner(r)
	line := 0
	for sc.Scan() {
		line++
		s := strings.TrimSpace(sc.Text())
		if s == "" || s[0] == ';' || s[0] == '#' {
			continue
		}
		first, rest, err := quoted(s)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		second, rest, err := quoted(strings.TrimLeft(rest, " \t"))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if strings.TrimSpace(rest) != "" {
			return nil, fmt.Errorf("line %d: trailing data", line)
		}
		out[first] = second
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return out, nil
}

func quoted(s string) (val, rest string, err error) {
	if s == "" || s[0] != '"' {
		return "", "", errors.New("expected a double-quoted string")
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == '"' {
			b.WriteByte('"')
			i++
			continue
		}
		return b.String(), s[i+1:], nil
	}
	return "", "", errors.New("unterminated string")
}

// BackendCredentials returns the password the gateway uses for a role
// when it connects to PgBouncer. Clients never see these passwords.
type BackendCredentials interface {
	Password(user string) (string, bool)
}

// StaticCredentials maps roles to backend passwords.
type StaticCredentials map[string]string

// Password implements BackendCredentials.
func (c StaticCredentials) Password(user string) (string, bool) {
	p, ok := c[user]
	return p, ok
}

// LoadCredentials reads backend passwords from a file in the userlist
// format with plain-text passwords.
func LoadCredentials(path string) (StaticCredentials, error) {
	f, err := os.Open(path) //nolint:gosec // path comes from the gateway configuration
	if err != nil {
		return nil, fmt.Errorf("open credentials: %w", err)
	}
	defer f.Close()
	pairs, err := readQuotedPairs(f)
	if err != nil {
		return nil, fmt.Errorf("credentials %s: %w", path, err)
	}
	return StaticCredentials(pairs), nil
}

func hmacSHA256(key, msg []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(msg)
	return h.Sum(nil)
}

// scramServer runs the server side of one SCRAM-SHA-256 exchange without
// channel binding.
type scramServer struct {
	v Verifier
	// known is false for unknown roles: the exchange still runs on a fake
	// verifier so that the reply does not reveal whether the role exists.
	known bool

	clientFirstBare string
	serverFirst     string
	nonce           string
}

func newScramServer(auth ClientAuth, user string, fakeKey []byte) *scramServer {
	v, ok := auth.Verifier(user)
	if !ok {
		salt := hmacSHA256(fakeKey, []byte("salt:"+user))[:16]
		v = Verifier{Iterations: 4096, Salt: salt, StoredKey: make([]byte, 32), ServerKey: make([]byte, 32)}
	}
	return &scramServer{v: v, known: ok}
}

// first handles client-first-message and returns server-first-message.
func (s *scramServer) first(msg []byte) ([]byte, error) {
	m := string(msg)
	// gs2-header: "n,," or "y,," (client supports binding, server did not
	// offer it). "p=" requests channel binding, which a proxy cannot do.
	var bare string
	switch {
	case strings.HasPrefix(m, "n,,"), strings.HasPrefix(m, "y,,"):
		bare = m[3:]
	case strings.HasPrefix(m, "p="):
		return nil, fmt.Errorf("%w: channel binding is not supported through the gateway", ErrAuthFailed)
	default:
		return nil, fmt.Errorf("%w: malformed client-first-message", ErrAuthFailed)
	}
	attrs := parseScramAttrs(bare)
	clientNonce, ok := attrs["r"]
	if !ok || clientNonce == "" {
		return nil, fmt.Errorf("%w: client nonce missing", ErrAuthFailed)
	}
	var nb [18]byte
	if _, err := rand.Read(nb[:]); err != nil {
		return nil, fmt.Errorf("scram nonce: %w", err)
	}
	s.clientFirstBare = bare
	s.nonce = clientNonce + base64.RawStdEncoding.EncodeToString(nb[:])
	s.serverFirst = fmt.Sprintf("r=%s,s=%s,i=%d", s.nonce, base64.StdEncoding.EncodeToString(s.v.Salt), s.v.Iterations)
	return []byte(s.serverFirst), nil
}

// final checks client-final-message and returns server-final-message.
func (s *scramServer) final(msg []byte) ([]byte, error) {
	m := string(msg)
	idx := strings.LastIndex(m, ",p=")
	if idx < 0 {
		return nil, fmt.Errorf("%w: proof missing", ErrAuthFailed)
	}
	withoutProof := m[:idx]
	attrs := parseScramAttrs(withoutProof)
	if attrs["r"] != s.nonce {
		return nil, fmt.Errorf("%w: nonce mismatch", ErrAuthFailed)
	}
	// c= is base64 of the gs2 header; only headers without binding data
	// are accepted in first().
	if c := attrs["c"]; c != "biws" && c != "eSws" {
		return nil, fmt.Errorf("%w: unexpected channel binding attribute", ErrAuthFailed)
	}
	proof, err := base64.StdEncoding.DecodeString(m[idx+3:])
	if err != nil || len(proof) != sha256.Size {
		return nil, fmt.Errorf("%w: malformed proof", ErrAuthFailed)
	}
	authMessage := []byte(s.clientFirstBare + "," + s.serverFirst + "," + withoutProof)
	clientSig := hmacSHA256(s.v.StoredKey, authMessage)
	clientKey := make([]byte, sha256.Size)
	for i := range clientKey {
		clientKey[i] = proof[i] ^ clientSig[i]
	}
	stored := sha256.Sum256(clientKey)
	if subtle.ConstantTimeCompare(stored[:], s.v.StoredKey) != 1 || !s.known {
		return nil, ErrAuthFailed
	}
	serverSig := hmacSHA256(s.v.ServerKey, authMessage)
	return []byte("v=" + base64.StdEncoding.EncodeToString(serverSig)), nil
}

func parseScramAttrs(s string) map[string]string {
	out := make(map[string]string)
	for part := range strings.SplitSeq(s, ",") {
		if len(part) >= 2 && part[1] == '=' {
			out[part[:1]] = part[2:]
		}
	}
	return out
}
