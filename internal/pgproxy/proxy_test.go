package pgproxy

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

var update = flag.Bool("update", false, "rewrite golden files")

type unitEnv struct {
	srv        *Server
	fake       *fakePG
	addr       string
	epochs     *fakeEpochs
	locks      *fakeLocks
	health     *fakeHealth
	violations *fakeViolations
	sink       *fakeSink
}

func startUnit(t *testing.T, opts ...proxyOpt) *unitEnv {
	t.Helper()
	v, err := NewVerifier("secret", []byte("unit-salt"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	m, err := contracts.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	env := &unitEnv{
		fake:       &fakePG{},
		epochs:     &fakeEpochs{},
		locks:      &fakeLocks{},
		health:     &fakeHealth{},
		violations: &fakeViolations{},
		sink:       &fakeSink{},
	}
	env.epochs.set("pod-a", contracts.EpochSet{"lock:account:1": {Generation: 1, Counter: 2}})
	cfg := Config{
		GatewayID:  "gw-unit",
		ViaSecret:  []byte("unit-via"),
		Auth:       Userlist{"app": v, "refused": v},
		Upstream:   env.fake,
		ClientID:   StaticClientID("pod-a"),
		Epochs:     env.epochs,
		Locks:      env.locks,
		Health:     env.health,
		Tables:     tablePolicy{"public.accounts": contracts.ModeProtect, "public.notes": contracts.ModeObserve},
		Violations: env.violations,
		Journal:    env.sink,
		Metrics:    m,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, o := range opts {
		o(&cfg)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer scancel()
		_ = srv.Shutdown(sctx)
		cancel()
		<-done
	})
	env.srv, env.addr = srv, ln.Addr().String()
	return env
}

func (e *unitEnv) connect(t *testing.T) *pgconn.PgConn {
	t.Helper()
	c, err := e.dial("app", "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func (e *unitEnv) dial(user, password string) (*pgconn.PgConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pgconn.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s/app?sslmode=disable", user, password, e.addr))
}

var viaRe = regexp.MustCompile(`gw-unit\|[0-9a-f]+\|[0-9a-f]+`)

// checkGolden compares the messages the upstream received with a golden
// file. The via mark is random and is replaced with a placeholder.
func checkGolden(t *testing.T, name string, got []string) {
	t.Helper()
	text := viaRe.ReplaceAllString(strings.Join(got, "\n")+"\n", "<via>")
	text = regexp.MustCompile(`rubicon_(s|p|none)_[0-9a-z]+`).ReplaceAllString(text, "rubicon_${1}_N")
	path := filepath.Join("testdata", "golden", name+".golden")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if string(want) != text {
		t.Errorf("upstream messages differ from %s\ngot:\n%s\nwant:\n%s", path, text, want)
	}
}

func tags(results []*pgconn.Result) string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		if r.Err != nil {
			out = append(out, "error:"+pgCode(r.Err))
			continue
		}
		out = append(out, fmt.Sprintf("%s/%d", r.CommandTag, len(r.Rows)))
	}
	return strings.Join(out, "|")
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	if err != nil {
		return "other"
	}
	return ""
}

// TestSessionGolden runs message sequences and checks both what the client
// sees and what the upstream receives.
func TestSessionGolden(t *testing.T) {
	type step func(ctx context.Context, c *pgconn.PgConn) string
	simple := func(sql string) step {
		return func(ctx context.Context, c *pgconn.PgConn) string {
			res, err := c.Exec(ctx, sql).ReadAll()
			if err != nil {
				return "error:" + pgCode(err)
			}
			return tags(res)
		}
	}
	params := func(sql string, args ...string) step {
		return func(ctx context.Context, c *pgconn.PgConn) string {
			vals := make([][]byte, len(args))
			for i, a := range args {
				vals[i] = []byte(a)
			}
			r := c.ExecParams(ctx, sql, vals, nil, nil, nil).Read()
			if r.Err != nil {
				return "error:" + pgCode(r.Err)
			}
			return fmt.Sprintf("%s/%d", r.CommandTag, len(r.Rows))
		}
	}
	prepared := func(name, sql string) step {
		return func(ctx context.Context, c *pgconn.PgConn) string {
			if _, err := c.Prepare(ctx, name, sql, nil); err != nil {
				return "error:" + pgCode(err)
			}
			r := c.ExecPrepared(ctx, name, nil, nil, nil).Read()
			if r.Err != nil {
				return "error:" + pgCode(r.Err)
			}
			return fmt.Sprintf("%s/%d", r.CommandTag, len(r.Rows))
		}
	}
	tests := []struct {
		name  string
		setup func(e *unitEnv)
		steps []step
		want  []string
	}{
		{
			name:  "simple_autocommit_read",
			steps: []step{simple("SELECT 1")},
			want:  []string{"SELECT 1/1"},
		},
		{
			name:  "simple_block",
			steps: []step{simple("BEGIN"), simple("UPDATE accounts SET balance = 1"), simple("COMMIT")},
			want:  []string{"BEGIN/0", "UPDATE 1/0", "COMMIT/0"},
		},
		{
			name:  "simple_several_transactions",
			steps: []step{simple("SELECT 1; BEGIN; UPDATE accounts SET b = 1; COMMIT; UPDATE accounts SET b = 2")},
			want:  []string{"SELECT 1/1|BEGIN/0|UPDATE 1/0|COMMIT/0|UPDATE 1/0"},
		},
		{
			name:  "simple_lock_outside_block",
			steps: []step{simple("LOCK TABLE accounts"), simple("SET search_path = public"), simple("VACUUM accounts")},
			want:  []string{"SELECT 1/1", "SELECT 1/1", "SELECT 1/1"},
		},
		{
			name:  "simple_parse_error_and_empty",
			steps: []step{simple("SELEC 1"), simple("")},
			want:  []string{"error:42601", "/0"},
		},
		{
			name:  "extended_autocommit_write",
			steps: []step{params("UPDATE accounts SET balance = $1", "5")},
			want:  []string{"UPDATE 1/0"},
		},
		{
			name:  "extended_block",
			steps: []step{params("BEGIN"), params("SELECT 1"), params("UPDATE accounts SET balance = 2"), params("COMMIT")},
			want:  []string{"BEGIN/0", "SELECT 1/1", "UPDATE 1/0", "COMMIT/0"},
		},
		{
			name:  "extended_prepared",
			steps: []step{prepared("q1", "SELECT 1"), prepared("q2", "INSERT INTO notes VALUES (1)")},
			want:  []string{"SELECT 1/1", "INSERT 0 1/0"},
		},
		{
			name:  "precommit_lost_simple",
			setup: func(e *unitEnv) { e.locks.fail(&LockLostError{Key: "lock:account:1", Reason: LockReasonOtherClient}) },
			steps: []step{simple("BEGIN"), simple("UPDATE accounts SET balance = 1"), simple("COMMIT"), simple("SELECT 1")},
			want:  []string{"BEGIN/0", "UPDATE 1/0", "error:40001", "SELECT 1/1"},
		},
		{
			name:  "precommit_lost_autocommit_simple",
			setup: func(e *unitEnv) { e.locks.fail(errors.New("redis timeout")) },
			steps: []step{simple("UPDATE accounts SET balance = 1"), simple("UPDATE notes SET x = 1")},
			want:  []string{"error:40001", "UPDATE 1/0"},
		},
		{
			name:  "precommit_lost_extended",
			setup: func(e *unitEnv) { e.locks.fail(&LockLostError{Key: "lock:account:1", Reason: LockReasonExpiring}) },
			steps: []step{params("BEGIN"), params("UPDATE accounts SET balance = 1"), params("COMMIT"), params("SELECT 1")},
			want:  []string{"BEGIN/0", "UPDATE 1/0", "error:40001", "SELECT 1/1"},
		},
		{
			name:  "precommit_lost_autocommit_extended",
			setup: func(e *unitEnv) { e.locks.fail(&LockLostError{Key: "lock:account:1", Reason: LockReasonReleased}) },
			steps: []step{params("UPDATE accounts SET balance = 1"), params("SELECT 1")},
			want:  []string{"error:40001", "SELECT 1/1"},
		},
		{
			name:  "fail_closed_simple",
			setup: func(e *unitEnv) { e.health.down.Store(true) },
			steps: []step{simple("BEGIN"), simple("UPDATE accounts SET balance = 1"), simple("SELECT 1"), simple("ROLLBACK"), simple("INSERT INTO notes VALUES (1)")},
			want:  []string{"BEGIN/0", "error:40001", "error:25P02", "ROLLBACK/0", "INSERT 0 1/0"},
		},
		{
			name:  "fail_closed_extended",
			setup: func(e *unitEnv) { e.epochs.fail(errors.New("redis down")) },
			steps: []step{params("BEGIN"), params("DELETE FROM accounts"), params("ROLLBACK"), params("UPDATE accounts SET balance = 1")},
			want:  []string{"BEGIN/0", "error:40001", "ROLLBACK/0", "error:40001"},
		},
		{
			name:  "enter_violation",
			setup: func(e *unitEnv) { e.fake.enterError = true },
			steps: []step{simple("SELECT 1"), params("SELECT 1")},
			want:  []string{"error:40001", "error:40001"},
		},
		{
			name:  "extended_error_then_recovery",
			steps: []step{params("BEGIN"), params("SELECT fail_me"), params("SELECT 1"), params("ROLLBACK"), params("SELECT 2")},
			want:  []string{"BEGIN/0", "error:42000", "error:25P02", "ROLLBACK/0", "SELECT 1/1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := startUnit(t)
			if tt.setup != nil {
				tt.setup(e)
			}
			c := e.connect(t)
			ctx := ctxShort(t)
			got := make([]string, 0, len(tt.steps))
			for _, s := range tt.steps {
				got = append(got, s(ctx, c))
			}
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("client saw\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			if c.TxStatus() != 'I' {
				t.Errorf("client tx status %q", c.TxStatus())
			}
			checkGolden(t, tt.name, e.fake.log())
		})
	}
}

func TestPipelineAndBatchCounting(t *testing.T) {
	e := startUnit(t)
	c := e.connect(t)
	ctx := ctxShort(t)

	p := c.StartPipeline(ctx)
	p.SendQueryParams("UPDATE accounts SET b = 1", nil, nil, nil, nil)
	p.SendQueryParams("SELECT 1", nil, nil, nil, nil)
	p.SendPipelineSync()
	p.SendQueryParams("SELECT fail_me", nil, nil, nil, nil)
	p.SendQueryParams("SELECT 2", nil, nil, nil, nil)
	p.SendPipelineSync()
	p.SendQueryParams("BEGIN", nil, nil, nil, nil)
	p.SendQueryParams("SELECT 3", nil, nil, nil, nil)
	p.SendQueryParams("COMMIT", nil, nil, nil, nil)
	p.SendPipelineSync()
	if err := p.Sync(); err != nil {
		t.Fatal(err)
	}
	var syncs, errs, results int
	for syncs < 3 {
		res, err := p.GetResults()
		if err != nil {
			errs++
			continue
		}
		switch r := res.(type) {
		case *pgconn.ResultReader:
			if _, err := r.Close(); err != nil {
				errs++
			} else {
				results++
			}
		case *pgconn.PipelineSync:
			syncs++
		case nil:
			t.Fatalf("pipeline ended early: syncs=%d errs=%d results=%d\n%s", syncs, errs, results, strings.Join(e.fake.log(), "\n"))
		}
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if errs != 1 || results != 5 {
		t.Errorf("errors=%d results=%d", errs, results)
	}
	var enters int
	for _, m := range e.fake.log() {
		if strings.Contains(m, `"Query":"SELECT fence.enter`) {
			enters++
		}
	}
	if enters != 3 {
		t.Errorf("fence.enter prepared %d times, want 3 (one per transaction)", enters)
	}
	if r := c.ExecParams(ctx, "SELECT 4", nil, nil, nil, nil).Read(); r.Err != nil {
		t.Fatalf("session broken after pipeline: %v", r.Err)
	}
}

func TestAuthentication(t *testing.T) {
	e := startUnit(t)
	if _, err := e.dial("app", "wrong"); pgCode(err) != "28P01" {
		t.Errorf("wrong password: %v", err)
	}
	if _, err := e.dial("nobody", "secret"); pgCode(err) != "28P01" {
		t.Errorf("unknown role: %v", err)
	}
	if _, err := e.dial("refused", "secret"); pgCode(err) != "08006" {
		t.Errorf("upstream failure: %v", err)
	}
	c := e.connect(t)
	if c.ParameterStatus("server_version") != "17.0" {
		t.Errorf("parameter status not forwarded: %q", c.ParameterStatus("server_version"))
	}
	if c.PID() == 4242 {
		t.Error("upstream backend key leaked to the client")
	}
}

func TestCancelForwarded(t *testing.T) {
	e := startUnit(t)
	c := e.connect(t)
	if err := c.CancelRequest(ctxShort(t)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.fake.mu.Lock()
		n := e.fake.cancels
		e.fake.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancel request not forwarded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNotificationsAndNotices(t *testing.T) {
	e := startUnit(t)
	var notes []string
	ctx := ctxShort(t)
	c, err := pgconn.ConnectConfig(ctx, func() *pgconn.Config {
		cfg, err := pgconn.ParseConfig(fmt.Sprintf("postgres://app:secret@%s/app?sslmode=disable", e.addr))
		if err != nil {
			t.Fatal(err)
		}
		cfg.OnNotification = func(_ *pgconn.PgConn, n *pgconn.Notification) { notes = append(notes, n.Payload) }
		return cfg
	}())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, "NOTIFY ch, 'p'").ReadAll(); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 {
		t.Errorf("notifications: %v", notes)
	}
}

func TestEventsAndViolations(t *testing.T) {
	e := startUnit(t)
	e.fake.enterError = true
	c := e.connect(t)
	_, _ = c.Exec(ctxShort(t), "SELECT 1").ReadAll()
	waitUntil(t, func() bool { return len(e.violations.list()) == 1 })
	v := e.violations.list()[0]
	if v.ClientID != "pod-a" || v.Field("reason") != contracts.ReasonStaleEpoch || v.GatewayID != "gw-unit" {
		t.Errorf("violation %+v", v)
	}

	e2 := startUnit(t)
	e2.health.down.Store(true)
	c2 := e2.connect(t)
	_, _ = c2.Exec(ctxShort(t), "INSERT INTO notes VALUES (1); INSERT INTO notes VALUES (2)").ReadAll()
	_, _ = c2.Exec(ctxShort(t), "DELETE FROM accounts").ReadAll()
	got := e2.sink.types()
	if len(got) != 2 || got[0] != contracts.EventFailClosed || got[1] != contracts.EventFailClosed {
		t.Errorf("events %v", got)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestShutdownDrainsIdleSessions(t *testing.T) {
	e := startUnit(t)
	c := e.connect(t)
	ctx := ctxShort(t)
	if _, err := c.Exec(ctx, "BEGIN").ReadAll(); err != nil {
		t.Fatal(err)
	}
	idle := e.connect(t)
	_ = idle
	done := make(chan error, 1)
	go func() {
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done <- e.srv.Shutdown(sctx)
	}()
	waitUntil(t, func() bool { return e.srv.ActiveSessions() == 1 })
	if _, err := c.Exec(ctx, "COMMIT").ReadAll(); err != nil {
		t.Fatalf("commit during drain: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e.srv.ActiveSessions() != 0 {
		t.Error("sessions left after shutdown")
	}
	if err := e.srv.Serve(context.Background(), nil); !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve after Shutdown: %v", err)
	}
}

func TestShutdownTimeoutClosesBusySessions(t *testing.T) {
	e := startUnit(t)
	c := e.connect(t)
	if _, err := c.Exec(ctxShort(t), "BEGIN").ReadAll(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := e.srv.Shutdown(ctx); err == nil {
		t.Error("shutdown with a busy session must report the timeout")
	}
}

// TestShutdownWhileConnecting: a connection that arrives just as Shutdown
// begins is either waited for or refused. Run with -race.
func TestShutdownWhileConnecting(t *testing.T) {
	for i := range 100 {
		t.Run("", func(t *testing.T) {
			e := startUnit(t)
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				var d net.Dialer
				conn, err := d.DialContext(context.Background(), "tcp", e.addr)
				if err != nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
				_ = conn.Close()
			}()
			time.Sleep(time.Duration(i) * 5 * time.Microsecond)
			if err := e.srv.Shutdown(ctxShort(t)); err != nil {
				t.Error(err)
			}
			<-closed
			if e.srv.start(nil, func() {}) {
				t.Error("a connection was accepted after Shutdown")
			}
		})
	}
}

func TestMaxConnectionsAndIdleTimeout(t *testing.T) {
	e := startUnit(t, func(c *Config) {
		c.MaxConnections = 1
		c.IdleTimeout = 200 * time.Millisecond
	})
	c := e.connect(t)
	if _, err := e.dial("app", "secret"); pgCode(err) != "53300" {
		t.Errorf("second connection: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	if _, err := c.Exec(ctxShort(t), "SELECT 1").ReadAll(); err == nil {
		t.Error("idle session was not closed")
	}
}

func TestConfigValidation(t *testing.T) {
	base := Config{
		GatewayID: "g", ViaSecret: []byte("s"), Auth: Userlist{},
		Upstream: &fakePG{}, ClientID: StaticClientID("c"),
	}
	if _, err := New(base); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	mutations := []func(*Config){
		func(c *Config) { c.GatewayID = "" },
		func(c *Config) { c.ViaSecret = nil },
		func(c *Config) { c.Auth = nil },
		func(c *Config) { c.Upstream = nil },
		func(c *Config) { c.ClientID = nil },
		func(c *Config) { c.DefaultMode = "strict" },
	}
	for i, mut := range mutations {
		cfg := base
		mut(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("mutation %d accepted", i)
		}
	}
}

func TestDefaultModeWithoutTablePolicy(t *testing.T) {
	e := startUnit(t, func(c *Config) {
		c.Tables = nil
		c.DefaultMode = contracts.ModeProtect
	})
	e.health.down.Store(true)
	c := e.connect(t)
	if _, err := c.Exec(ctxShort(t), "UPDATE anything SET x = 1").ReadAll(); pgCode(err) != "40001" {
		t.Errorf("default protect mode: %v", err)
	}
	if _, err := c.Exec(ctxShort(t), "SELECT 1").ReadAll(); err != nil {
		t.Errorf("read: %v", err)
	}
	if n := e.locks.count(); n != 0 {
		t.Errorf("pre-commit check ran %d times without epochs", n)
	}
}
