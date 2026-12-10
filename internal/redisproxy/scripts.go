package redisproxy

import (
	"strconv"

	"github.com/IlyaChern12/rubicon/internal/lockproto"
)

// The acquire scripts take KEYS = {lock key, fence:{T}:epoch,
// fence:{T}:holder}; the service keys share the hash tag of the lock key.
// ARGV[3..5] are the generation, the ClientID and the gateway clock in
// milliseconds.
//
// Every script first compares the generation with the one recorded in the
// holder hash. A larger recorded generation means another gateway replica
// has already seen a newer master, so this one is behind: the script
// refuses with {-1, gen} before touching anything and the proxy answers
// TRYAGAIN. This does not replace the master check of the connection
// (docs/contracts.md, section 3); it only keeps a lagging replica from
// issuing an epoch from an older generation for a key someone already
// acquired under a newer one.

// scriptSetNX replaces SET K token NX PX ttl. ARGV[1] is the token and
// ARGV[2] the lease in milliseconds. Reply: {1, gen, cnt} on success,
// {0, pttl} when the lock is held.
const scriptSetNX = `local hg = tonumber(redis.call('HGET', KEYS[3], 'gen') or '0')
if hg > tonumber(ARGV[3]) then
  return {-1, hg}
end
if not redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
  return {0, redis.call('PTTL', KEYS[1])}
end
local cnt = redis.call('INCR', KEYS[2])
redis.call('HSET', KEYS[3], 'client', ARGV[4], 'token', ARGV[1], 'gen', ARGV[3], 'cnt', cnt, 'acquired_ms', ARGV[5], 'ttl_ms', ARGV[2])
return {1, tonumber(ARGV[3]), cnt}
`

// scriptRedisson replaces the RLock acquire. ARGV[1] is the lease and
// ARGV[2] the uuid:threadId field. A re-entry by the same thread keeps the
// epoch of the first acquire. Reply: {1, gen, cnt} for a new owner,
// {2, gen, cnt} for a re-entry, {0, pttl} when another thread holds it.
const scriptRedisson = `local hg = tonumber(redis.call('HGET', KEYS[3], 'gen') or '0')
if hg > tonumber(ARGV[3]) then
  return {-1, hg}
end
if redis.call('EXISTS', KEYS[1]) == 0 then
  redis.call('HINCRBY', KEYS[1], ARGV[2], 1)
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
  local cnt = redis.call('INCR', KEYS[2])
  redis.call('HSET', KEYS[3], 'client', ARGV[4], 'token', ARGV[2], 'gen', ARGV[3], 'cnt', cnt, 'acquired_ms', ARGV[5], 'ttl_ms', ARGV[1])
  return {1, tonumber(ARGV[3]), cnt}
end
if redis.call('HEXISTS', KEYS[1], ARGV[2]) == 1 then
  redis.call('HINCRBY', KEYS[1], ARGV[2], 1)
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
  return {2, tonumber(redis.call('HGET', KEYS[3], 'gen') or '0'), tonumber(redis.call('HGET', KEYS[3], 'cnt') or '0')}
end
return {0, redis.call('PTTL', KEYS[1])}
`

// scriptExtendOrAcquire replaces the redsync touch script with
// SetNXOnExtend: extend when the token still holds the key, otherwise
// acquire as scriptSetNX does. Reply: {2, pexpire result} for an
// extension, otherwise as scriptSetNX.
const scriptExtendOrAcquire = `if redis.call('GET', KEYS[1]) == ARGV[1] then
  return {2, redis.call('PEXPIRE', KEYS[1], ARGV[2])}
end
local hg = tonumber(redis.call('HGET', KEYS[3], 'gen') or '0')
if hg > tonumber(ARGV[3]) then
  return {-1, hg}
end
if not redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
  return {0, redis.call('PTTL', KEYS[1])}
end
local cnt = redis.call('INCR', KEYS[2])
redis.call('HSET', KEYS[3], 'client', ARGV[4], 'token', ARGV[1], 'gen', ARGV[3], 'cnt', cnt, 'acquired_ms', ARGV[5], 'ttl_ms', ARGV[2])
return {1, tonumber(ARGV[3]), cnt}
`

// Script result codes.
const (
	resBehind   = -1
	resBusy     = 0
	resAcquired = 1
	// resReentered is a Redisson re-entry, or an extension for
	// scriptExtendOrAcquire.
	resReentered = 2
)

// script is a gateway Lua script with its precomputed EVALSHA name.
type script struct {
	text []byte
	sha  []byte
}

func newScript(text string) script {
	return script{text: []byte(text), sha: []byte(lockproto.SHA1Hex([]byte(text)))}
}

// flavor selects the acquire script for a recognized operation.
type flavor int

const (
	flavorSetNX flavor = iota
	flavorRedisson
	flavorExtendOrAcquire
)

type scripts [3]script

func loadScripts() scripts {
	return scripts{
		flavorSetNX:           newScript(scriptSetNX),
		flavorRedisson:        newScript(scriptRedisson),
		flavorExtendOrAcquire: newScript(scriptExtendOrAcquire),
	}
}

func flavorOf(op lockproto.Op) flavor {
	switch {
	case op.Script == lockproto.ScriptRedissonAcquire:
		return flavorRedisson
	case op.Kind == lockproto.ExtendOrAcquire:
		return flavorExtendOrAcquire
	default:
		return flavorSetNX
	}
}

func itoa(n int64) []byte { return strconv.AppendInt(nil, n, 10) }
