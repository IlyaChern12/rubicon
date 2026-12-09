package lockproto

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

func args(s ...string) [][]byte {
	out := make([][]byte, len(s))
	for i, a := range s {
		out[i] = []byte(a)
	}
	return out
}

func readScript(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "scripts", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFR01_ParseSet(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    Kind
		ttl     time.Duration
		ttlArg  int
		seconds bool
	}{
		{"go-redis px", []string{"set", "k", "tok", "px", "1500", "nx"}, Acquire, 1500 * time.Millisecond, 4, false},
		{"redsync ex", []string{"set", "k", "tok", "ex", "8", "nx"}, Acquire, 8 * time.Second, 4, true},
		{"nx first", []string{"SET", "k", "tok", "NX", "PX", "30000"}, Acquire, 30 * time.Second, 5, false},
		{"no nx", []string{"SET", "k", "v", "PX", "100"}, None, 0, 0, false},
		{"no ttl", []string{"SET", "k", "v", "NX", "GET"}, None, 0, 0, false},
		{"nx without lease", []string{"SET", "k", "v", "NX"}, None, 0, 0, false},
		{"xx", []string{"SET", "k", "v", "XX", "PX", "100", "NX"}, None, 0, 0, false},
		{"keepttl", []string{"SET", "k", "v", "NX", "KEEPTTL", "PX", "1"}, None, 0, 0, false},
		{"double nx", []string{"SET", "k", "v", "NX", "NX", "PX", "1"}, None, 0, 0, false},
		{"double px", []string{"SET", "k", "v", "NX", "PX", "1", "EX", "1"}, None, 0, 0, false},
		{"px missing value", []string{"SET", "k", "v", "NX", "NX", "PX"}, None, 0, 0, false},
		{"zero ttl", []string{"SET", "k", "v", "NX", "PX", "0"}, None, 0, 0, false},
		{"negative ttl", []string{"SET", "k", "v", "NX", "PX", "-5"}, None, 0, 0, false},
		{"bad ttl", []string{"SET", "k", "v", "NX", "PX", "1s"}, None, 0, 0, false},
		{"huge ex", []string{"SET", "k", "v", "NX", "EX", "9223372036854775"}, None, 0, 0, false},
		{"get", []string{"GET", "k"}, None, 0, 0, false},
		{"empty", nil, None, 0, 0, false},
	}
	r := NewRecognizer(0)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := r.Classify(args(tt.args...))
			if c.Op.Kind != tt.want {
				t.Fatalf("kind = %v, want %v", c.Op.Kind, tt.want)
			}
			if tt.want == None {
				return
			}
			op := c.Op
			if op.TTL != tt.ttl || op.TTLArg != tt.ttlArg || op.TTLSeconds != tt.seconds {
				t.Fatalf("ttl = %v arg %d seconds %v", op.TTL, op.TTLArg, op.TTLSeconds)
			}
			if op.Lib != contracts.LibRedsync || len(op.Keys) != 1 || op.Keys[0] != "k" || string(op.Tokens[0]) != "tok" {
				t.Fatalf("op = %+v", op)
			}
		})
	}
}

func TestFR01_ScriptCatalog(t *testing.T) {
	ch := "redisson_lock__channel:{k}"
	tests := []struct {
		file   string
		args   []string
		kind   Kind
		script Script
		keys   []contracts.LockKey
		tokens []string
		ttl    time.Duration
	}{
		{"redsync-v4.18.2/release.lua", []string{"1", "k", "tok"}, Release, ScriptRedsyncRelease, []contracts.LockKey{"k"}, []string{"tok"}, 0},
		{"redsync-v4.18.2/extend.lua", []string{"1", "k", "tok", "8000"}, Extend, ScriptRedsyncExtend, []contracts.LockKey{"k"}, []string{"tok"}, 8 * time.Second},
		{"redsync-v4.18.2/extend_setnx.lua", []string{"1", "k", "tok", "3000"}, ExtendOrAcquire, ScriptRedsyncExtendSetNX, []contracts.LockKey{"k"}, []string{"tok"}, 3 * time.Second},
		{"redisson-3.17.7/lock.lua", []string{"1", "k", "30000", "u:1"}, Acquire, ScriptRedissonAcquire, []contracts.LockKey{"k"}, []string{"u:1"}, 30 * time.Second},
		{"redisson-3.17.7/renew.lua", []string{"1", "k", "30000", "u:1"}, Extend, ScriptRedissonExtend, []contracts.LockKey{"k"}, []string{"u:1"}, 30 * time.Second},
		{"redisson-3.17.7/unlock.lua", []string{"2", "k", ch, "0", "30000", "u:1"}, Release, ScriptRedissonRelease, []contracts.LockKey{"k"}, []string{"u:1"}, 0},
		{"redisson-4.x/lock.lua", []string{"1", "k", "30000", "u:1"}, Acquire, ScriptRedissonAcquire, []contracts.LockKey{"k"}, []string{"u:1"}, 30 * time.Second},
		{"redisson-4.x/unlock.lua", []string{"3", "k", ch, "latch", "0", "30000", "u:1", "PUBLISH", "5000"}, Release, ScriptRedissonRelease, []contracts.LockKey{"k"}, []string{"u:1"}, 0},
		{"redisson-4.x/renew_batch.lua", []string{"2", "a", "b", "30000", "u:1", "u:2"}, Extend, ScriptRedissonExtendBatch, []contracts.LockKey{"a", "b"}, []string{"u:1", "u:2"}, 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			text := readScript(t, tt.file)
			r := NewRecognizer(0)
			c := r.Classify(args(append([]string{"EVAL", text}, tt.args...)...))
			if !c.Script || c.SHA != SHA1Hex([]byte(text)) {
				t.Fatalf("script = %v sha = %q", c.Script, c.SHA)
			}
			checkOp(t, c.Op, tt.kind, tt.script, tt.keys, tt.tokens, tt.ttl)

			// The same script by hash, now that the recognizer has seen it.
			c = r.Classify(args(append([]string{"EVALSHA", strings.ToUpper(c.SHA)}, tt.args...)...))
			if c.UnknownSHA {
				t.Fatal("hash not learned from EVAL")
			}
			checkOp(t, c.Op, tt.kind, tt.script, tt.keys, tt.tokens, tt.ttl)
			if c.Op.TTLArg >= 0 && c.Op.TTL == 0 {
				t.Fatal("TTLArg set without TTL")
			}
		})
	}
	// Every file in the catalog must be covered by the table above.
	files, err := filepath.Glob("testdata/scripts/*/*.lua")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(tests) {
		t.Fatalf("%d script files, %d test cases", len(files), len(tests))
	}
}

func checkOp(t *testing.T, op Op, kind Kind, script Script, keys []contracts.LockKey, tokens []string, ttl time.Duration) {
	t.Helper()
	if op.Kind != kind || op.Script != script || op.Lib != script.Lib() {
		t.Fatalf("op = %v/%v/%s, want %v/%v", op.Kind, op.Script, op.Lib, kind, script)
	}
	if len(op.Keys) != len(keys) {
		t.Fatalf("keys = %v, want %v", op.Keys, keys)
	}
	for i := range keys {
		if op.Keys[i] != keys[i] || string(op.Tokens[i]) != tokens[i] {
			t.Fatalf("key %d = %q/%q, want %q/%q", i, op.Keys[i], op.Tokens[i], keys[i], tokens[i])
		}
	}
	if op.TTL != ttl {
		t.Fatalf("ttl = %v, want %v", op.TTL, ttl)
	}
}

func TestRedsyncHashesKnownUpfront(t *testing.T) {
	r := NewRecognizer(0)
	for sha, want := range map[string]Script{
		"e950836ed1e694540c503ef9972b8de518044d3b": ScriptRedsyncRelease,
		"d75bb8b5bd13532ddedd17762e772346e39b321e": ScriptRedsyncExtend,
		"b6b55c439e02c6f52ffb8be7ec8c0d0ac816ea79": ScriptRedsyncExtendSetNX,
	} {
		if got, ok := r.Lookup(sha); !ok || got != want {
			t.Errorf("Lookup(%s) = %v, %v", sha, got, ok)
		}
	}
}

func TestScriptArgumentChecks(t *testing.T) {
	lock := readScript(t, "redisson-4.x/lock.lua")
	release := readScript(t, "redsync-v4.18.2/release.lua")
	tests := []struct {
		name string
		args []string
	}{
		{"numkeys zero", []string{"EVAL", lock, "0", "30000", "u:1"}},
		{"numkeys too big", []string{"EVAL", lock, "3", "k", "30000"}},
		{"numkeys not a number", []string{"EVAL", lock, "x", "k", "30000", "u:1"}},
		{"missing argv", []string{"EVAL", lock, "1", "k", "30000"}},
		{"bad ttl", []string{"EVAL", lock, "1", "k", "soon", "u:1"}},
		{"release without token", []string{"EVAL", release, "1", "k"}},
		{"short eval", []string{"EVAL", lock}},
		{"short evalsha", []string{"EVALSHA", "abc"}},
	}
	r := NewRecognizer(0)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := r.Classify(args(tt.args...))
			if c.Op.Kind != None {
				t.Fatalf("kind = %v, want None", c.Op.Kind)
			}
			if !c.Script {
				t.Fatal("Script = false for EVAL")
			}
		})
	}
	for _, tt := range []struct {
		file string
		argv []string
	}{
		{"redsync-v4.18.2/extend.lua", []string{"1", "k", "tok"}},
		{"redisson-3.17.7/unlock.lua", []string{"2", "k", "ch", "0", "30000"}},
		{"redisson-4.x/renew_batch.lua", []string{"2", "a", "b", "30000", "u:1"}},
	} {
		c := r.Classify(args(append([]string{"EVAL", readScript(t, tt.file)}, tt.argv...)...))
		if c.Op.Kind != None {
			t.Errorf("%s with %v: kind = %v", tt.file, tt.argv, c.Op.Kind)
		}
	}
}

func TestUnknownScripts(t *testing.T) {
	r := NewRecognizer(0)
	c := r.Classify(args("EVALSHA", "0123456789abcdef0123456789abcdef01234567", "1", "k"))
	if !c.UnknownSHA || c.Op.Kind != None {
		t.Fatalf("unknown EVALSHA = %+v", c)
	}
	other := "return redis.call('GET', KEYS[1])"
	c = r.Classify(args("EVAL", other, "1", "k"))
	if c.Op.Kind != None || c.UnknownSHA {
		t.Fatalf("unrelated EVAL = %+v", c)
	}
	c = r.Classify(args("EVALSHA", SHA1Hex([]byte(other)), "1", "k"))
	if c.UnknownSHA || c.Op.Kind != None {
		t.Fatalf("learned unrelated EVALSHA = %+v", c)
	}
	// Same commands, other argument positions: not the Redisson acquire.
	shifted := "if (redis.call('exists', KEYS[1]) == 0) then redis.call('hincrby', KEYS[1], ARGV[1], 1); redis.call('pexpire', KEYS[1], ARGV[2]); return nil; end; return redis.call('pttl', KEYS[1]);"
	if c := r.Classify(args("EVAL", shifted, "1", "k", "u:1", "100")); c.Op.Kind != None {
		t.Fatalf("shifted acquire recognized as %v", c.Op.Kind)
	}
	big := "-- " + strings.Repeat("x", 5000) + "\nreturn redis.call('GET', KEYS[1])"
	if c := r.Classify(args("EVAL", big, "1", "k")); c.Op.Kind != None {
		t.Fatal("large script classified")
	}
}

func TestScriptLoadAndFlush(t *testing.T) {
	r := NewRecognizer(0)
	text := readScript(t, "redisson-3.17.7/lock.lua")
	c := r.Classify(args("SCRIPT", "LOAD", text))
	if c.SHA != SHA1Hex([]byte(text)) {
		t.Fatalf("SCRIPT LOAD sha = %q", c.SHA)
	}
	if s, ok := r.Lookup(c.SHA); !ok || s != ScriptRedissonAcquire {
		t.Fatalf("after SCRIPT LOAD: %v, %v", s, ok)
	}
	r.Classify(args("script", "flush"))
	if _, ok := r.Lookup(c.SHA); ok {
		t.Fatal("SCRIPT FLUSH did not forget learned hashes")
	}
	if _, ok := r.Lookup("e950836ed1e694540c503ef9972b8de518044d3b"); !ok {
		t.Fatal("SCRIPT FLUSH forgot redsync hashes")
	}
	if c := r.Classify(args("SCRIPT", "EXISTS", c.SHA)); c.SHA != "" {
		t.Fatal("SCRIPT EXISTS treated as LOAD")
	}
}

func TestLearnedBound(t *testing.T) {
	r := NewRecognizer(8)
	var first string
	for i := range 20 {
		sha, _ := r.Learn([]byte("return " + strings.Repeat("1", i+1)))
		if i == 0 {
			first = sha
		}
	}
	r.mu.RLock()
	n := len(r.known)
	r.mu.RUnlock()
	if n > 8 {
		t.Fatalf("%d hashes remembered, limit 8", n)
	}
	if _, ok := r.Lookup(first); ok {
		t.Fatal("oldest hash survived the reset")
	}
	sha, _ := r.Learn([]byte("return 1"))
	if sha2, _ := r.Learn([]byte("return 1")); sha2 != sha {
		t.Fatal("hash not stable")
	}
}

func TestOutcome(t *testing.T) {
	rel := Op{Kind: Release, Script: ScriptRedissonRelease, Keys: []contracts.LockKey{"k"}}
	tests := []struct {
		name string
		got  bool
		want bool
	}{
		{"released", Released(rel, resp.Integer(1)), true},
		{"re-entered", Released(rel, resp.Integer(0)), false},
		{"not held", Released(rel, resp.NullFor(resp.RESP2)), false},
		{"redsync gone", Released(Op{Kind: Release}, resp.Integer(-1)), false},
		{"not a release", Released(Op{Kind: Extend}, resp.Integer(1)), false},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %v, want %v", tt.name, tt.got, tt.want)
		}
	}

	ext := Op{Kind: Extend, Keys: []contracts.LockKey{"k"}}
	if got := Extended(ext, resp.Integer(1)); !got[0] {
		t.Error("extend 1 not extended")
	}
	if got := Extended(ext, resp.Value{Kind: resp.KindBoolean, Int: 1}); !got[0] {
		t.Error("RESP3 true not extended")
	}
	if got := Extended(ext, resp.Integer(0)); got[0] {
		t.Error("extend 0 extended")
	}
	batch := Op{Kind: Extend, Script: ScriptRedissonExtendBatch, Keys: []contracts.LockKey{"a", "b", "c"}}
	got := Extended(batch, resp.ArrayOf(resp.Integer(1), resp.Integer(0)))
	if !got[0] || got[1] || got[2] {
		t.Errorf("batch = %v", got)
	}
	if Extended(rel, resp.Integer(1)) != nil {
		t.Error("release reported as extend")
	}
}

func TestNames(t *testing.T) {
	for k := None; k <= ExtendOrAcquire; k++ {
		if k.String() == "" {
			t.Errorf("empty name for kind %d", k)
		}
	}
	for s := ScriptNone; s <= ScriptRedissonRelease; s++ {
		if s.String() == "" || s.Lib() == "" {
			t.Errorf("empty name for script %d", s)
		}
	}
	if ScriptNone.Lib() != contracts.LibUnknown {
		t.Error("ScriptNone has a library")
	}
}
