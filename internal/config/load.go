package config

import (
	"bytes"
	"encoding"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// EnvPrefix starts the name of every override variable.
const EnvPrefix = "RUBICON_"

// EnvConfigPath names the configuration file when --config is not given.
const EnvConfigPath = "RUBICON_CONFIG"

// maxFileBytes guards against reading something that is clearly not a
// configuration file.
const maxFileBytes = 1 << 20

// LookupEnv has the signature of os.LookupEnv; tests pass a map lookup.
type LookupEnv func(key string) (string, bool)

// Load reads the file at path (skipped when path is empty), applies
// environment overrides and validates the result.
func Load(path string, lookup LookupEnv) (Config, error) {
	cfg := Default()
	if path != "" {
		if err := decodeFile(path, &cfg); err != nil {
			return Config{}, err
		}
	}
	if err := applyEnv(&cfg, lookup); err != nil {
		return Config{}, err
	}
	if cfg.GatewayID == "" {
		host, err := os.Hostname()
		if err != nil {
			return Config{}, fmt.Errorf("config: gateway_id is empty and host name is unknown: %w", err)
		}
		cfg.GatewayID = host
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodeFile(path string, cfg *Config) error {
	f, err := os.Open(path) //nolint:gosec // the path comes from the operator, not from a client
	if err != nil {
		return fmt.Errorf("config: open: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only file

	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return fmt.Errorf("config: read %s: %w", path, err)
	}
	if len(data) > maxFileBytes {
		return fmt.Errorf("config: %s is larger than %d bytes", path, maxFileBytes)
	}
	if err := Decode(data, cfg); err != nil {
		return fmt.Errorf("config: %s: %w", path, err)
	}
	return nil
}

// Decode parses YAML into cfg. Unknown fields and extra documents are errors,
// so a typo or a stray "---" does not silently fall back to a default.
func Decode(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode yaml: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("decode yaml: more than one document")
	}
	return nil
}

// EnvVars returns the names of all override variables in field order.
func EnvVars() []string {
	var names []string
	_ = walk(reflect.ValueOf(new(Config)).Elem(), EnvPrefix, func(name string, _ reflect.Value) error {
		names = append(names, name)
		return nil
	})
	return append(names, contracts.EnvClientID)
}

func applyEnv(cfg *Config, lookup LookupEnv) error {
	if lookup == nil {
		return nil
	}
	err := walk(reflect.ValueOf(cfg).Elem(), EnvPrefix, func(name string, v reflect.Value) error {
		s, ok := lookup(name)
		if !ok {
			return nil
		}
		if err := setFromString(v, s); err != nil {
			return fmt.Errorf("config: %s=%q: %w", name, redactIfSecret(v, s), err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The sidecar contract fixes this variable name, see docs/contracts.md.
	if id, ok := lookup(contracts.EnvClientID); ok {
		cfg.ClientIdentity.ClientID = id
	}
	return nil
}

// walk calls fn for every leaf field with the variable name derived from
// the YAML path.
func walk(v reflect.Value, prefix string, fn func(name string, v reflect.Value) error) error {
	t := v.Type()
	for i := range t.NumField() {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if tag == "" || tag == "-" {
			continue
		}
		name := prefix + strings.ToUpper(strings.ReplaceAll(tag, "-", "_"))
		fv := v.Field(i)
		if fv.Kind() == reflect.Struct && !reflect.PointerTo(fv.Type()).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
			if err := walk(fv, name+"_", fn); err != nil {
				return err
			}
			continue
		}
		if err := fn(name, fv); err != nil {
			return err
		}
	}
	return nil
}

func setFromString(v reflect.Value, s string) error {
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		if err := u.UnmarshalText([]byte(s)); err != nil {
			return fmt.Errorf("parse: %w", err)
		}
		return nil
	}
	if v.Type() == reflect.TypeFor[time.Duration]() {
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("parse duration: %w", err)
		}
		v.SetInt(int64(d))
		return nil
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return fmt.Errorf("parse bool: %w", err)
		}
		v.SetBool(b)
	case reflect.Int, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return fmt.Errorf("parse integer: %w", err)
		}
		v.SetInt(n)
	case reflect.Float64:
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("parse number: %w", err)
		}
		v.SetFloat(f)
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("unsupported list type %s", v.Type())
		}
		var items []string
		for item := range strings.SplitSeq(s, ",") {
			if item = strings.TrimSpace(item); item != "" {
				items = append(items, item)
			}
		}
		v.Set(reflect.ValueOf(items).Convert(v.Type()))
	default:
		return fmt.Errorf("unsupported type %s", v.Type())
	}
	return nil
}

func redactIfSecret(v reflect.Value, s string) string {
	if v.Type() == reflect.TypeFor[Secret]() {
		return Secret(s).String()
	}
	return s
}
