package lockproto

import (
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// Kind is the kind of lock operation a command performs.
type Kind int

// Lock operation kinds.
const (
	// None is any command that is not a recognized lock operation.
	None Kind = iota
	// Acquire takes a lock that is not held, or re-enters a Redisson lock
	// held by the same thread.
	Acquire
	// Extend prolongs the lease of a lock the caller holds.
	Extend
	// Release gives a lock up.
	Release
	// ExtendOrAcquire prolongs the lease if the caller holds the lock and
	// takes it again if it has expired meanwhile: the redsync touch script
	// with SetNXOnExtend.
	ExtendOrAcquire
)

func (k Kind) String() string {
	switch k {
	case Acquire:
		return contracts.OpAcquire
	case Extend:
		return contracts.OpExtend
	case Release:
		return contracts.OpRelease
	case ExtendOrAcquire:
		return "extend_or_acquire"
	default:
		return "none"
	}
}

// Script identifies a recognized lock script of a client library.
type Script int

// Recognized scripts.
const (
	ScriptNone Script = iota
	// ScriptRedsyncRelease is GET == token then DEL. Replies 1 when the key
	// was deleted, 0 when another token holds it, -1 when it is gone.
	ScriptRedsyncRelease
	// ScriptRedsyncExtend is GET == token then PEXPIRE ARGV[2].
	ScriptRedsyncExtend
	// ScriptRedsyncExtendSetNX is ScriptRedsyncExtend that falls back to
	// SET NX PX when the key is gone.
	ScriptRedsyncExtendSetNX
	// ScriptRedissonAcquire is RLock.tryLockInnerAsync: HINCRBY the thread
	// field and PEXPIRE when the hash is absent or already has the field,
	// otherwise reply PTTL.
	ScriptRedissonAcquire
	// ScriptRedissonExtend is the watchdog renewal of one lock.
	ScriptRedissonExtend
	// ScriptRedissonExtendBatch is the renewal of many locks in one call
	// introduced with the renewal scheduler of Redisson 3.36.
	ScriptRedissonExtendBatch
	// ScriptRedissonRelease is RLock.unlockInnerAsync with or without the
	// unlock latch key of newer versions.
	ScriptRedissonRelease
)

func (s Script) String() string {
	switch s {
	case ScriptRedsyncRelease:
		return "redsync-release"
	case ScriptRedsyncExtend:
		return "redsync-extend"
	case ScriptRedsyncExtendSetNX:
		return "redsync-extend-setnx"
	case ScriptRedissonAcquire:
		return "redisson-acquire"
	case ScriptRedissonExtend:
		return "redisson-extend"
	case ScriptRedissonExtendBatch:
		return "redisson-extend-batch"
	case ScriptRedissonRelease:
		return "redisson-release"
	default:
		return "none"
	}
}

// Lib returns the client library label of the script.
func (s Script) Lib() string {
	switch s {
	case ScriptRedsyncRelease, ScriptRedsyncExtend, ScriptRedsyncExtendSetNX:
		return contracts.LibRedsync
	case ScriptRedissonAcquire, ScriptRedissonExtend, ScriptRedissonExtendBatch, ScriptRedissonRelease:
		return contracts.LibRedisson
	default:
		return contracts.LibUnknown
	}
}

// Op describes a recognized lock operation.
type Op struct {
	Kind   Kind
	Script Script
	// Lib is the metric label of the client library.
	Lib string
	// Keys are the lock keys; Tokens[i] is the value that proves ownership
	// of Keys[i]: the lock value for redsync, the uuid:threadId field for
	// Redisson.
	Keys   []contracts.LockKey
	Tokens [][]byte
	// TTL is the lease the client asked for; zero for releases.
	TTL time.Duration
	// TTLArg is the index in the command arguments of the lease, so that the
	// proxy can raise it in place, or -1.
	TTLArg int
	// TTLSeconds is set when the lease argument is in seconds (SET EX).
	TTLSeconds bool
}

// Command describes what the recognizer found in one command, lock
// operation or not.
type Command struct {
	Op Op
	// Script is true for EVAL and EVALSHA.
	Script bool
	// SHA is the lowercase hex SHA1 of the script for EVAL, EVALSHA and
	// SCRIPT LOAD.
	SHA string
	// UnknownSHA is set for EVALSHA of a script the recognizer has never
	// seen as text. It may be a lock script loaded through another gateway
	// replica, so it must not reach Redis unseen.
	UnknownSHA bool
}
