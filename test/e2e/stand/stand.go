// Package stand drives the compose stand from deploy/compose for the
// end-to-end tests and the demo: it starts and stops it under its own
// project name, publishes mappings, runs the scenario driver and the
// checker, injects faults and reads the fence schema.
package stand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// ComposeFile is the stand definition relative to the repository root.
const ComposeFile = "deploy/compose/compose.yaml"

// EnvComposeFile overrides the location of the compose file.
const EnvComposeFile = "RUBICON_COMPOSE_FILE"

// Profiles of the compose file.
const (
	ProfileBase    = "base"
	ProfileGateway = "gateway"
	ProfilePool    = "pool"
	ProfileTools   = "tools"
)

// hostPorts are published by the stand; tests set them to 0 so that Docker
// picks free ports and a running dev stand does not collide.
var hostPorts = []string{
	"MINIO_CONSOLE_PORT", "TOXIPROXY_API_PORT",
	"INVENTORY_A_PORT", "INVENTORY_B_PORT", "MANUAL_A_PORT", "MANUAL_B_PORT",
	"BILLING_A_PORT", "BILLING_B_PORT",
	"INVENTORY_GW_A_PORT", "INVENTORY_GW_B_PORT", "BILLING_GW_A_PORT", "BILLING_GW_B_PORT",
	"INVENTORY_POOL_A_PORT", "INVENTORY_POOL_B_PORT",
}

// Options configure New.
type Options struct {
	// Project is the compose project name.
	Project string
	// LockTTL and LockWait are passed to the demo services.
	LockTTL  time.Duration
	LockWait time.Duration
	// FreePorts publishes every host port on a free port.
	FreePorts bool
	// Env adds variables for compose interpolation.
	Env map[string]string
	// Log receives the commands being run; nil discards them.
	Log io.Writer
}

// Stand is one compose project.
type Stand struct {
	Project  string
	File     string
	LockTTL  time.Duration
	env      []string
	log      io.Writer
	profiles []string
}

// New locates the compose file and prepares the environment.
func New(opts Options) (*Stand, error) {
	file, err := findComposeFile()
	if err != nil {
		return nil, err
	}
	if opts.Project == "" {
		return nil, errors.New("stand: project name is required")
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	env := append(os.Environ(), "COMPOSE_PROJECT_NAME="+opts.Project)
	if opts.LockTTL > 0 {
		env = append(env, "DEMO_LOCK_TTL="+opts.LockTTL.String())
	}
	if opts.LockWait > 0 {
		env = append(env, "DEMO_LOCK_WAIT="+opts.LockWait.String())
	}
	if opts.FreePorts {
		for _, p := range hostPorts {
			env = append(env, p+"=0")
		}
	}
	keys := make([]string, 0, len(opts.Env))
	for k := range opts.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+opts.Env[k])
	}
	return &Stand{Project: opts.Project, File: file, LockTTL: opts.LockTTL, env: env, log: opts.Log}, nil
}

func findComposeFile() (string, error) {
	if f := os.Getenv(EnvComposeFile); f != "" {
		return filepath.Abs(f)
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("stand: %w", err)
	}
	for {
		f := filepath.Join(dir, ComposeFile)
		if _, err := os.Stat(f); err == nil {
			return f, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("stand: %s not found above the working directory; set %s", ComposeFile, EnvComposeFile)
		}
		dir = parent
	}
}

// Error is a failed docker command with its output.
type Error struct {
	Args   []string
	Err    error
	Stderr string
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if len(msg) > 2000 {
		msg = "..." + msg[len(msg)-2000:]
	}
	return fmt.Sprintf("docker %s: %v: %s", strings.Join(e.Args, " "), e.Err, msg)
}

func (e *Error) Unwrap() error { return e.Err }

// Docker runs a docker command with the stand environment.
func (s *Stand) Docker(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // G204: test harness, arguments are built here
	cmd.Env = s.env
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	_, _ = fmt.Fprintf(s.log, "+ docker %s\n", strings.Join(args, " "))
	if err := cmd.Run(); err != nil {
		return out.String(), &Error{Args: args, Err: err, Stderr: errb.String()}
	}
	return out.String(), nil
}

// Compose runs docker compose with the profiles passed to Up.
func (s *Stand) Compose(ctx context.Context, args ...string) (string, error) {
	return s.ComposeIn(ctx, nil, args...)
}

// ComposeIn is Compose with stdin.
func (s *Stand) ComposeIn(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	full := []string{"compose", "-f", s.File}
	for _, p := range s.profiles {
		full = append(full, "--profile", p)
	}
	return s.Docker(ctx, stdin, append(full, args...)...)
}

// Up starts the services of the profiles (all of them when services is
// empty), builds what is missing and waits until they are healthy. Later
// commands see the profiles too, plus tools for the scenario driver and the
// checker, which only run on demand.
func (s *Stand) Up(ctx context.Context, profiles []string, services ...string) error {
	withTools := append(slices.Clone(profiles), ProfileTools)
	s.profiles = withTools
	defer func() { s.profiles = withTools }()
	if _, err := s.Compose(ctx, "build", "scenario"); err != nil {
		return fmt.Errorf("stand build tools: %w", err)
	}
	s.profiles = profiles
	args := append([]string{"up", "-d", "--build", "--wait", "--wait-timeout", "900"}, services...)
	if _, err := s.Compose(ctx, args...); err != nil {
		logs, _ := s.Compose(ctx, "logs", "--tail", "40")
		return fmt.Errorf("stand up: %w\n%s", err, logs)
	}
	return nil
}

// Down removes the stand with its volumes.
func (s *Stand) Down(ctx context.Context) error {
	s.profiles = []string{ProfileBase, ProfileGateway, ProfilePool, ProfileTools}
	_, err := s.Compose(ctx, "down", "-v", "--remove-orphans", "--timeout", "5")
	return err
}

// Port returns host:port published for a container port of a service.
func (s *Stand) Port(ctx context.Context, service string, port int) (string, error) {
	out, err := s.Compose(ctx, "port", service, fmt.Sprint(port))
	if err != nil {
		return "", err
	}
	addr := strings.TrimSpace(out)
	if addr == "" {
		return "", fmt.Errorf("stand: %s:%d is not published", service, port)
	}
	return strings.Replace(addr, "0.0.0.0:", "127.0.0.1:", 1), nil
}

// URL returns the host URL of a demo service published on container port
// 8080.
func (s *Stand) URL(ctx context.Context, service string) (string, error) {
	addr, err := s.Port(ctx, service, 8080)
	if err != nil {
		return "", err
	}
	return "http://" + addr, nil
}

// SQL runs statements as the superuser on the primary and returns the
// unaligned output without headers.
func (s *Stand) SQL(ctx context.Context, sql string) (string, error) {
	out, err := s.ComposeIn(ctx, strings.NewReader(sql),
		"exec", "-T", "postgres-primary", "psql", "-U", "postgres", "-d", "demo",
		"-X", "-A", "-t", "-q", "-v", "ON_ERROR_STOP=1", "-f", "-")
	return strings.TrimSpace(out), err
}

// PsqlAs connects from inside the network with a URL and runs one
// statement. It returns the error output of psql, which is what the tests
// look at.
func (s *Stand) PsqlAs(ctx context.Context, url, sql string) (string, error) {
	out, err := s.Compose(ctx, "exec", "-T", "postgres-primary",
		"psql", url, "-X", "-A", "-t", "-q", "-v", "ON_ERROR_STOP=1", "-c", sql)
	return strings.TrimSpace(out), err
}

// Logs returns the recent log lines of a service.
func (s *Stand) Logs(ctx context.Context, service string, since time.Time) (string, error) {
	args := []string{"logs", "--no-color", "--no-log-prefix"}
	if !since.IsZero() {
		args = append(args, "--since", since.UTC().Format(time.RFC3339))
	}
	return s.Compose(ctx, append(args, service)...)
}

// Kill sends SIGKILL to a service, like a crashed process or node.
func (s *Stand) Kill(ctx context.Context, services ...string) error {
	_, err := s.Compose(ctx, append([]string{"kill", "-s", "SIGKILL"}, services...)...)
	return err
}

// Start starts stopped services and waits until they are healthy.
func (s *Stand) Start(ctx context.Context, services ...string) error {
	args := append([]string{"up", "-d", "--no-deps", "--wait", "--wait-timeout", "120"}, services...)
	_, err := s.Compose(ctx, args...)
	return err
}

// ContainerImage returns the image ID a running service container uses.
func (s *Stand) ContainerImage(ctx context.Context, service string) (string, error) {
	id, err := s.Compose(ctx, "ps", "-q", service)
	if err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("stand: %s is not running", service)
	}
	out, err := s.Docker(ctx, nil, "inspect", "--format", "{{.Image}}", id)
	return strings.TrimSpace(out), err
}

// ImageID returns the ID of a local image reference.
func (s *Stand) ImageID(ctx context.Context, ref string) (string, error) {
	out, err := s.Docker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", ref)
	return strings.TrimSpace(out), err
}

// Service is the part of a resolved compose service the tests compare.
type Service struct {
	Image       string            `json:"image"`
	Entrypoint  []string          `json:"entrypoint"`
	Command     []string          `json:"command"`
	Environment map[string]string `json:"environment"`
	Build       *struct {
		Context    string `json:"context"`
		Dockerfile string `json:"dockerfile"`
		Target     string `json:"target"`
	} `json:"build"`
}

// Config returns the resolved services of all profiles.
func (s *Stand) Config(ctx context.Context) (map[string]Service, error) {
	saved := s.profiles
	s.profiles = []string{ProfileBase, ProfileGateway, ProfilePool, ProfileTools}
	defer func() { s.profiles = saved }()
	out, err := s.Compose(ctx, "config", "--format", "json")
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Services map[string]Service `json:"services"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		return nil, fmt.Errorf("stand: compose config: %w", err)
	}
	return cfg.Services, nil
}
