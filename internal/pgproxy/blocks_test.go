package pgproxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

func TestQuoteLiteral(t *testing.T) {
	tests := []struct {
		in       string
		standard bool
		want     string
		wantErr  bool
	}{
		{in: "pod-a", standard: true, want: "'pod-a'"},
		{in: "it's", standard: true, want: "'it''s'"},
		{in: `a\b`, standard: true, want: `'a\b'`},
		{in: `a\b'c`, standard: false, want: `E'a\\b''c'`},
		{in: "", standard: true, want: "''"},
		{in: "x\x00y", standard: true, wantErr: true},
		{in: "юникод", standard: true, wantErr: true},
		{in: "line\nbreak", standard: true, wantErr: true},
	}
	for _, tt := range tests {
		got, err := quoteLiteral(tt.in, tt.standard)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("quoteLiteral(%q, %v) = %q, %v", tt.in, tt.standard, got, err)
		}
		if tt.wantErr && !errors.Is(err, errNotASCII) {
			t.Errorf("error %v is not errNotASCII", err)
		}
	}
}

func TestEpochsJSON(t *testing.T) {
	got, err := epochsJSON(nil)
	if err != nil || got != "{}" {
		t.Errorf("empty: %q %v", got, err)
	}
	got, err = epochsJSON(contracts.EpochSet{"lock:b": {Generation: 1, Counter: 2}, "lock:a": {Generation: 3, Counter: 4}})
	if err != nil || got != `{"lock:a":"3:4","lock:b":"1:2"}` {
		t.Errorf("ascii: %q %v", got, err)
	}
	got, err = epochsJSON(contracts.EpochSet{"замок:1": {Generation: 1, Counter: 1}, "emoji:\U0001F512": {Generation: 1, Counter: 2}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []byte(got) {
		if c >= 0x80 {
			t.Fatalf("non-ASCII byte in %q", got)
		}
	}
	if !strings.Contains(got, `\ud83d\udd12`) || !strings.Contains(got, `\u0437`) {
		t.Errorf("escapes missing: %s", got)
	}
}

func TestViaSignature(t *testing.T) {
	v := viaSigner{gatewayID: "gw-1", secret: []byte("k")}
	mark, err := v.sign("pod-a")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyVia([]byte("k"), "pod-a", mark) {
		t.Error("valid mark rejected")
	}
	if VerifyVia([]byte("other"), "pod-a", mark) || VerifyVia([]byte("k"), "pod-b", mark) || VerifyVia([]byte("k"), "pod-a", "garbage") {
		t.Error("forged mark accepted")
	}
	other, _ := v.sign("pod-a")
	if other == mark {
		t.Error("nonce is not random")
	}
	sql, err := fenceCall{client: "pod-a", epochs: `{"k":"1:1"}`, via: mark}.sql(true)
	if err != nil || !strings.HasPrefix(sql, "SELECT fence.enter('pod-a','{\"k\":\"1:1\"}'::jsonb,'gw-1|") || !strings.HasSuffix(sql, "');") {
		t.Errorf("sql %q %v", sql, err)
	}
	legacy, err := fenceCall{client: `a\b`, epochs: "{}", via: "v"}.sql(false)
	if err != nil || legacy != `SELECT fence.enter(E'a\\b',E'{}'::jsonb,E'v');` {
		t.Errorf("sql without standard_conforming_strings: %q %v", legacy, err)
	}
	if _, err := (fenceCall{client: "ö"}).sql(true); err == nil {
		t.Error("non-ASCII client accepted")
	}
	if _, err := (fenceCall{client: "a", epochs: "\x01"}).sql(true); err == nil {
		t.Error("control byte in epochs accepted")
	}
	if _, err := (fenceCall{client: "a", epochs: "{}", via: "\x01"}).sql(true); err == nil {
		t.Error("control byte in via accepted")
	}
}

func TestInsertAt(t *testing.T) {
	got := insertAt("A;B;C", []int{0, 2}, []string{"x;", "y;"})
	if got != "x;A;y;B;C" {
		t.Errorf("insertAt = %q", got)
	}
	if gatewayName("s", 35) != "rubicon_s_z" {
		t.Errorf("gatewayName = %q", gatewayName("s", 35))
	}
}

func TestVerifierRoundTrip(t *testing.T) {
	v, err := NewVerifier("pw", []byte("0123456789abcdef"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseVerifier(v.String())
	if err != nil {
		t.Fatal(err)
	}
	if parsed.String() != v.String() {
		t.Error("verifier does not round-trip")
	}
	// A verifier in the pg_authid text format.
	pgv := "SCRAM-SHA-256$4096:c2FsdHNhbHRzYWx0c2FsdA==$3Yz+3zrJ0ZnxXdW2hU8aIzvJk4Z+5s0V9Fo0X5ZvwZo=:0vH1u7YHfTzX2Rm5PO6a2r8HsbSRsLHTo/yRUWUyWb0="
	if _, err := ParseVerifier(pgv); err != nil {
		t.Errorf("parse PostgreSQL format: %v", err)
	}
	for _, bad := range []string{
		"md5abc",
		"SCRAM-SHA-256$4096:c2FsdA==",
		"SCRAM-SHA-256$4096$a:b",
		"SCRAM-SHA-256$4096:c2FsdA==$a",
		"SCRAM-SHA-256$x:c2FsdA==$YQ==:YQ==",
		"SCRAM-SHA-256$4096:!!$YQ==:YQ==",
		"SCRAM-SHA-256$4096:c2FsdA==$YQ==:YQ==",
	} {
		if _, err := ParseVerifier(bad); err == nil {
			t.Errorf("ParseVerifier(%q) succeeded", bad)
		}
	}
}

func TestScramServerRejectsBadMessages(t *testing.T) {
	v, _ := NewVerifier("pw", []byte("salt"), 4096)
	auth := Userlist{"u": v}
	for _, first := range []string{"p=tls-server-end-point,,n=,r=abc", "x", "n,,n=,s=nope"} {
		if _, err := newScramServer(auth, "u", []byte("k")).first([]byte(first)); err == nil {
			t.Errorf("first(%q) accepted", first)
		}
	}
	sc := newScramServer(auth, "u", []byte("k"))
	sf, err := sc.first([]byte("n,,n=,r=clientnonce"))
	if err != nil {
		t.Fatal(err)
	}
	nonce := parseScramAttrs(string(sf))["r"]
	for _, final := range []string{
		"c=biws,r=" + nonce,
		"c=biws,r=wrong,p=AAAA",
		"c=cD10bHM=,r=" + nonce + ",p=AAAA",
		"c=biws,r=" + nonce + ",p=!!!",
		"c=biws,r=" + nonce + ",p=" + strings.Repeat("A", 43) + "=",
	} {
		if _, err := sc.final([]byte(final)); err == nil {
			t.Errorf("final(%q) accepted", final)
		}
	}
}

func TestUserlistFiles(t *testing.T) {
	dir := t.TempDir()
	v, _ := NewVerifier("pw", []byte("salt"), 4096)
	users := filepath.Join(dir, "userlist.txt")
	content := "; comment\n# another\n\n\"app_billing\" \"" + v.String() + "\"\n\"we\"\"ird\" \"" + v.String() + "\"\n"
	if err := os.WriteFile(users, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := LoadUserlist(users)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := u.Verifier("app_billing"); !ok {
		t.Error("app_billing missing")
	}
	if _, ok := u.Verifier(`we"ird`); !ok {
		t.Error("quoted name missing")
	}

	creds := filepath.Join(dir, "creds.txt")
	if err := os.WriteFile(creds, []byte(`"app_billing" "backend secret"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadCredentials(creds)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := c.Password("app_billing"); !ok || p != "backend secret" {
		t.Errorf("password %q", p)
	}

	for name, body := range map[string]string{
		"plain":      `"u" "plaintext"`,
		"unquoted":   `u "x"`,
		"unterm":     `"u" "x`,
		"trailing":   `"u" "x" extra`,
		"one string": `"u"`,
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "_"))
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadUserlist(p); err == nil {
			t.Errorf("%s: LoadUserlist succeeded", name)
		}
	}
	if _, err := LoadUserlist(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing userlist accepted")
	}
	if _, err := LoadCredentials(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing credentials accepted")
	}
	if _, err := LoadCredentials(filepath.Join(dir, "unterm")); err == nil {
		t.Error("broken credentials accepted")
	}
}

type fakeHolders map[contracts.LockKey]Holder

func (f fakeHolders) ReadHolder(_ context.Context, k contracts.LockKey) (Holder, error) {
	if k == "broken" {
		return Holder{}, errors.New("redis down")
	}
	return f[k], nil
}

type hints []contracts.LockKey

func (h hints) Keys(contracts.ClientID) []contracts.LockKey { return h }

// TestPoolModeEpochsComeFromHolder checks the rule of docs/contracts.md
// section 6: in pool mode an epoch is passed only if fence:{T}:holder names
// this client; a cached hint about another client's key gives nothing.
func TestPoolModeEpochsComeFromHolder(t *testing.T) {
	e := contracts.Epoch{Generation: 2, Counter: 7}
	holders := fakeHolders{
		"mine":    {Found: true, Client: "pod-a", Epoch: e, PTTL: time.Second},
		"taken":   {Found: true, Client: "pod-b", Epoch: contracts.Epoch{Generation: 2, Counter: 8}, PTTL: time.Second},
		"expired": {Found: true, Client: "pod-a", Epoch: e, PTTL: 0},
	}
	src := HolderEpochSource{Hints: hints{"mine", "taken", "expired", "absent"}, Holders: holders}
	set, err := src.Epochs(context.Background(), "pod-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(set) != 1 || set["mine"] != e {
		t.Errorf("epochs %v", set)
	}
	if set, err := (HolderEpochSource{Hints: hints{}, Holders: holders}).Epochs(context.Background(), "pod-a"); err != nil || set != nil {
		t.Errorf("no hints: %v %v", set, err)
	}
	if _, err := (HolderEpochSource{Hints: hints{"broken"}, Holders: holders}).Epochs(context.Background(), "pod-a"); err == nil {
		t.Error("reader error swallowed")
	}
}

func TestHolderLockChecker(t *testing.T) {
	e := contracts.Epoch{Generation: 1, Counter: 3}
	holders := fakeHolders{
		"ok":       {Found: true, Client: "pod-a", Epoch: e, PTTL: time.Second},
		"other":    {Found: true, Client: "pod-b", Epoch: e, PTTL: time.Second},
		"newer":    {Found: true, Client: "pod-a", Epoch: contracts.Epoch{Generation: 1, Counter: 4}, PTTL: time.Second},
		"expiring": {Found: true, Client: "pod-a", Epoch: e, PTTL: 10 * time.Millisecond},
	}
	c := HolderLockChecker{Holders: holders}
	if err := c.CheckLocks(context.Background(), "pod-a", contracts.EpochSet{"ok": e}, 50*time.Millisecond); err != nil {
		t.Errorf("held lock: %v", err)
	}
	for key, reason := range map[contracts.LockKey]string{
		"other": LockReasonOtherClient, "newer": LockReasonEpoch, "expiring": LockReasonExpiring, "gone": LockReasonReleased,
	} {
		err := c.CheckLocks(context.Background(), "pod-a", contracts.EpochSet{key: e}, 50*time.Millisecond)
		var lost *LockLostError
		if !errors.As(err, &lost) || lost.Reason != reason || !errors.Is(err, ErrLockLost) || lost.Error() == "" {
			t.Errorf("%s: err = %v", key, err)
		}
	}
	err := c.CheckLocks(context.Background(), "pod-a", contracts.EpochSet{"broken": e}, 0)
	if err == nil || errors.Is(err, ErrLockLost) {
		t.Errorf("reader failure: %v", err)
	}
}

func TestClientIDResolvers(t *testing.T) {
	if _, err := StaticClientID("").ClientID(nil); err == nil {
		t.Error("empty static id accepted")
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	wrapped := addrConn{Conn: a, remote: net.TCPAddrFromAddrPort(netip.MustParseAddrPort("10.1.2.3:5555"))}
	id, err := SourceIPClientID{}.ClientID(wrapped)
	if err != nil || id != "10.1.2.3" {
		t.Errorf("source id %q %v", id, err)
	}
	if _, err := (SourceIPClientID{}).ClientID(a); err == nil {
		t.Error("pipe address accepted")
	}
}

type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }
