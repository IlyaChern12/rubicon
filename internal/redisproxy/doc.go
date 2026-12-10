// Package redisproxy is the RESP proxy of the gateway. It forwards every
// client connection to its own connection to the Redis master and rewrites
// lock acquisition into a Lua script that also issues the lock epoch.
package redisproxy
