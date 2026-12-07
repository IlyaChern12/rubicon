package contracts

import "strings"

// ClientID identifies a client instance. In sidecar mode it is the value of
// RUBICON_CLIENT_ID (the pod name); behind a pool it is the source address
// taken from the PROXY protocol v2 header. Both listeners of one gateway
// produce the same ClientID for the same source.
type ClientID string

// LockKey is a lock key chosen by the application, for example
// "lock:account:42".
type LockKey string

// EnvClientID is the environment variable that carries the client identity
// in sidecar mode.
const EnvClientID = "RUBICON_CLIENT_ID"

// RedisErrorTryAgain is the error code the gateway returns instead of
// running a Lua acquire on a connection whose master is not verified: role
// and master_replid have not been checked since the connection was opened
// or broken, or no generation has been obtained for that master_replid yet.
// redsync and Redisson treat it as a failed attempt and retry.
const RedisErrorTryAgain = "TRYAGAIN"

// Fields of the fence:{T}:holder hash. In pool mode the gateway reads the
// client's epoch from it before fence.enter (field client equals ClientID).
const (
	HolderFieldClient     = "client"
	HolderFieldToken      = "token"
	HolderFieldGeneration = "gen"
	HolderFieldCounter    = "cnt"
	HolderFieldAcquiredMS = "acquired_ms"
	HolderFieldTTLMS      = "ttl_ms"
)

// HashTag returns the tag T of a lock key: the contents of the first {...}
// pair if it exists and is non-empty, otherwise the whole key. This is the
// Redis Cluster hash tag rule, so service keys built from T land in the same
// slot as the lock key whenever the key has a tag.
func HashTag(key string) string {
	open := strings.IndexByte(key, '{')
	if open < 0 {
		return key
	}
	closing := strings.IndexByte(key[open+1:], '}')
	if closing <= 0 {
		return key
	}
	return key[open+1 : open+1+closing]
}

// Tag returns HashTag of the key.
func (k LockKey) Tag() string {
	return HashTag(string(k))
}

// EpochKey returns the name of the epoch counter fence:{T}:epoch.
func (k LockKey) EpochKey() string {
	return "fence:{" + k.Tag() + "}:epoch"
}

// HolderKey returns the name of the holder hash fence:{T}:holder.
func (k LockKey) HolderKey() string {
	return "fence:{" + k.Tag() + "}:holder"
}
