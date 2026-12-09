package lockproto

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // Redis names scripts by SHA1; this is not a security use
	"encoding/hex"
	"strings"
)

// Lua texts of the redsync v4 scripts (scripts.go of
// github.com/go-redsync/redsync/v4, MIT license). Their SHA1 sums are known
// to the recognizer from the start, so EVALSHA from redsync is recognized
// even before the gateway has seen the text.
const (
	redsyncDeleteScript = `
	local val = redis.call("GET", KEYS[1])
	if val == ARGV[1] then
		return redis.call("DEL", KEYS[1])
	elseif val == false then
		return -1
	else
		return 0
	end
`
	redsyncTouchWithSetNXScript = `
	if redis.call("GET", KEYS[1]) == ARGV[1] then
		return redis.call("PEXPIRE", KEYS[1], ARGV[2])
	elseif redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2], "NX") then
		return 1
	else
		return 0
	end
`
	redsyncTouchScript = `
	if redis.call("GET", KEYS[1]) == ARGV[1] then
		return redis.call("PEXPIRE", KEYS[1], ARGV[2])
	else
		return 0
	end
`
)

// SHA1Hex returns the script name Redis uses for EVALSHA.
func SHA1Hex(script []byte) string {
	sum := sha1.Sum(script) //nolint:gosec // see import
	return hex.EncodeToString(sum[:])
}

// normalize lowercases the script and drops whitespace and semicolons and
// unifies quotes, so that formatting differences between library versions
// do not matter. Lua keywords stay distinguishable because the comparison
// is only made against fragments that contain no keywords.
func normalize(script []byte) string {
	var b strings.Builder
	b.Grow(len(script))
	for _, c := range script {
		switch c {
		case ' ', '\t', '\n', '\r', ';':
			continue
		case '"':
			c = '\''
		default:
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// signature is a set of fragments of the normalized text that must all be
// present, and fragments that must all be absent, for a script to be
// classified. Fragments pin the KEYS and ARGV positions the proxy relies
// on: a script that calls the same commands with other arguments is not
// recognized and is forwarded as is.
type signature struct {
	script  Script
	need    []string
	without []string
}

// signatures are checked in order; the first match wins. Redisson scripts
// are matched by their structure rather than by exact text because the
// text changes between releases (see testdata/scripts/README.md).
var signatures = []signature{
	{
		script: ScriptRedsyncExtendSetNX,
		need: []string{
			"redis.call('get',keys[1])==argv[1]",
			"redis.call('pexpire',keys[1],argv[2])",
			"redis.call('set',keys[1],argv[1],'px',argv[2],'nx')",
		},
	},
	{
		script:  ScriptRedsyncExtend,
		need:    []string{"redis.call('get',keys[1])==argv[1]", "redis.call('pexpire',keys[1],argv[2])"},
		without: []string{"'set'", "'del'"},
	},
	{
		script:  ScriptRedsyncRelease,
		need:    []string{"redis.call('get',keys[1])", "==argv[1]", "redis.call('del',keys[1])"},
		without: []string{"'pexpire'", "'set'", "'hexists'"},
	},
	{
		script: ScriptRedissonAcquire,
		need: []string{
			"redis.call('exists',keys[1])==0",
			"redis.call('hincrby',keys[1],argv[2],1)",
			"redis.call('pexpire',keys[1],argv[1])",
			"redis.call('pttl',keys[1])",
		},
		without: []string{"'del'", "'publish'", "'set'", "keys[2]"},
	},
	{
		script: ScriptRedissonExtendBatch,
		need: []string{
			"#keys",
			"redis.call('hexists',keys[i],argv[i+1])==1",
			"redis.call('pexpire',keys[i],argv[1])",
		},
		without: []string{"'del'", "'hincrby'"},
	},
	{
		script: ScriptRedissonExtend,
		need: []string{
			"redis.call('hexists',keys[1],argv[2])==1",
			"redis.call('pexpire',keys[1],argv[1])",
		},
		without: []string{"'del'", "'hincrby'", "#keys"},
	},
	{
		script: ScriptRedissonRelease,
		need: []string{
			"redis.call('hexists',keys[1],argv[3])==0",
			"redis.call('hincrby',keys[1],argv[3],-1)",
			"redis.call('del',keys[1])",
		},
	},
}

// classifyText returns the lock script the text implements, or ScriptNone.
func classifyText(script []byte) Script {
	// Cheap filter before normalizing: every lock script calls redis.call
	// with a key and none of them is large.
	if len(script) > 4096 || !bytes.Contains(script, []byte("KEYS[")) {
		return ScriptNone
	}
	n := normalize(script)
	for _, sig := range signatures {
		if matches(n, sig) {
			return sig.script
		}
	}
	return ScriptNone
}

func matches(n string, sig signature) bool {
	for _, f := range sig.need {
		if !strings.Contains(n, f) {
			return false
		}
	}
	for _, f := range sig.without {
		if strings.Contains(n, f) {
			return false
		}
	}
	return true
}
