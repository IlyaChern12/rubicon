package lockproto

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

// DefaultMaxLearned bounds the number of script hashes a Recognizer
// remembers.
const DefaultMaxLearned = 4096

// Recognizer classifies Redis commands. It remembers the SHA1 of every
// script it has seen as text (EVAL, SCRIPT LOAD), so that later EVALSHA
// calls are classified the same way. It is safe for concurrent use; one
// Recognizer is shared by all sessions of a gateway.
type Recognizer struct {
	mu         sync.RWMutex
	known      map[string]Script
	maxLearned int
}

// NewRecognizer returns a Recognizer that knows the redsync scripts and
// remembers up to maxLearned other hashes (DefaultMaxLearned if not
// positive).
func NewRecognizer(maxLearned int) *Recognizer {
	if maxLearned <= 0 {
		maxLearned = DefaultMaxLearned
	}
	r := &Recognizer{maxLearned: maxLearned}
	r.reset()
	return r
}

func (r *Recognizer) reset() {
	r.known = map[string]Script{
		SHA1Hex([]byte(redsyncDeleteScript)):         ScriptRedsyncRelease,
		SHA1Hex([]byte(redsyncTouchScript)):          ScriptRedsyncExtend,
		SHA1Hex([]byte(redsyncTouchWithSetNXScript)): ScriptRedsyncExtendSetNX,
	}
}

// Learn records the script text and returns its hash and classification.
func (r *Recognizer) Learn(script []byte) (string, Script) {
	sha := SHA1Hex(script)
	r.mu.RLock()
	s, ok := r.known[sha]
	r.mu.RUnlock()
	if ok {
		return sha, s
	}
	s = classifyText(script)
	r.mu.Lock()
	if len(r.known) >= r.maxLearned {
		// Clients re-send the text after NOSCRIPT, so forgetting everything
		// costs one round trip per script and keeps the map bounded without
		// LRU bookkeeping on the hot path.
		r.reset()
	}
	r.known[sha] = s
	r.mu.Unlock()
	return sha, s
}

// Lookup returns the classification of a script hash and whether the
// recognizer has seen the script.
func (r *Recognizer) Lookup(sha string) (Script, bool) {
	r.mu.RLock()
	s, ok := r.known[strings.ToLower(sha)]
	r.mu.RUnlock()
	return s, ok
}

// Classify inspects a command. It allocates only for lock operations and
// scripts; other commands return the zero Command.
func (r *Recognizer) Classify(args [][]byte) Command {
	if len(args) == 0 {
		return Command{}
	}
	name := args[0]
	switch {
	case resp.EqualFold(name, "SET"):
		return Command{Op: parseSet(args)}
	case resp.EqualFold(name, "EVAL"):
		if len(args) < 3 {
			return Command{Script: true}
		}
		sha, s := r.Learn(args[1])
		return Command{Script: true, SHA: sha, Op: scriptOp(s, args)}
	case resp.EqualFold(name, "EVALSHA"):
		if len(args) < 3 {
			return Command{Script: true}
		}
		sha := strings.ToLower(string(args[1]))
		s, ok := r.Lookup(sha)
		if !ok {
			return Command{Script: true, SHA: sha, UnknownSHA: true}
		}
		return Command{Script: true, SHA: sha, Op: scriptOp(s, args)}
	case resp.EqualFold(name, "SCRIPT"):
		if len(args) == 3 && resp.EqualFold(args[1], "LOAD") {
			sha, _ := r.Learn(args[2])
			return Command{SHA: sha}
		}
		if len(args) >= 2 && resp.EqualFold(args[1], "FLUSH") {
			r.mu.Lock()
			r.reset()
			r.mu.Unlock()
		}
	}
	return Command{}
}

// parseSet recognizes SET key value NX PX|EX ttl with the options in any
// order. Anything else, including XX, GET, KEEPTTL, EXAT, PXAT, repeated
// options and SET NX without a lease, is not an acquire.
func parseSet(args [][]byte) Op {
	if len(args) < 6 {
		return Op{}
	}
	var nx bool
	ttlArg := -1
	seconds := false
	for i := 3; i < len(args); i++ {
		a := args[i]
		switch {
		case resp.EqualFold(a, "NX"):
			if nx {
				return Op{}
			}
			nx = true
		case resp.EqualFold(a, "PX"), resp.EqualFold(a, "EX"):
			if ttlArg >= 0 || i+1 >= len(args) {
				return Op{}
			}
			seconds = resp.EqualFold(a, "EX")
			i++
			ttlArg = i
		default:
			return Op{}
		}
	}
	if !nx || ttlArg < 0 {
		return Op{}
	}
	n, ok := positive(args[ttlArg])
	if !ok {
		return Op{}
	}
	ttl := time.Duration(n) * time.Millisecond
	if seconds {
		if n > int64(time.Duration(1<<62)/time.Second) {
			return Op{}
		}
		ttl = time.Duration(n) * time.Second
	}
	return Op{
		Kind:       Acquire,
		Lib:        contracts.LibRedsync,
		Keys:       []contracts.LockKey{contracts.LockKey(args[1])},
		Tokens:     [][]byte{args[2]},
		TTL:        ttl,
		TTLArg:     ttlArg,
		TTLSeconds: seconds,
	}
}

// scriptOp maps a classified EVAL or EVALSHA to an operation, checking that
// the command carries the keys and arguments the script reads.
func scriptOp(s Script, args [][]byte) Op {
	if s == ScriptNone {
		return Op{}
	}
	numKeys, ok := positive(args[2])
	if !ok || numKeys > int64(len(args)-3) {
		return Op{}
	}
	nk := int(numKeys)
	keys := args[3 : 3+nk]
	argv := args[3+nk:]
	argIndex := func(i int) int { return 3 + nk + i - 1 } // ARGV is 1-based

	op := Op{Script: s, Lib: s.Lib(), TTLArg: -1}
	switch s {
	case ScriptRedsyncRelease:
		if len(argv) < 1 {
			return Op{}
		}
		op.Kind = Release
		op.Keys, op.Tokens = oneKey(keys[0], argv[0])
	case ScriptRedsyncExtend, ScriptRedsyncExtendSetNX:
		if len(argv) < 2 {
			return Op{}
		}
		op.Kind = Extend
		if s == ScriptRedsyncExtendSetNX {
			op.Kind = ExtendOrAcquire
		}
		op.Keys, op.Tokens = oneKey(keys[0], argv[0])
		op.TTLArg = argIndex(2)
	case ScriptRedissonAcquire, ScriptRedissonExtend:
		if len(argv) < 2 {
			return Op{}
		}
		op.Kind = Acquire
		if s == ScriptRedissonExtend {
			op.Kind = Extend
		}
		op.Keys, op.Tokens = oneKey(keys[0], argv[1])
		op.TTLArg = argIndex(1)
	case ScriptRedissonExtendBatch:
		if len(argv) < nk+1 {
			return Op{}
		}
		op.Kind = Extend
		op.Keys = make([]contracts.LockKey, nk)
		op.Tokens = make([][]byte, nk)
		for i := range nk {
			op.Keys[i] = contracts.LockKey(keys[i])
			op.Tokens[i] = argv[i+1]
		}
		op.TTLArg = argIndex(1)
	case ScriptRedissonRelease:
		if len(argv) < 3 {
			return Op{}
		}
		op.Kind = Release
		op.Keys, op.Tokens = oneKey(keys[0], argv[2])
	}
	if op.TTLArg >= 0 {
		n, ok := positive(args[op.TTLArg])
		if !ok {
			return Op{}
		}
		op.TTL = time.Duration(n) * time.Millisecond
	}
	return op
}

func oneKey(key, token []byte) ([]contracts.LockKey, [][]byte) {
	return []contracts.LockKey{contracts.LockKey(key)}, [][]byte{token}
}

// positive parses a strictly positive decimal that fits a millisecond
// duration.
func positive(b []byte) (int64, bool) {
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil || n <= 0 || n > int64(time.Duration(1<<62)/time.Millisecond) {
		return 0, false
	}
	return n, true
}
