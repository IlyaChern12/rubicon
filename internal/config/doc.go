// Package config loads and validates rubicon.yaml, the configuration of the
// Rubicon gateway.
//
// Load reads the file, applies defaults, overrides values from RUBICON_*
// environment variables and validates the result. The variable name of a
// field is built from its YAML path: listeners.redis.addr becomes
// RUBICON_LISTENERS_REDIS_ADDR. A configuration that fails validation must
// stop the process.
package config
