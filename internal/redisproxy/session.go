package redisproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/lockproto"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

var (
	errClosed      = errors.New("session closed")
	errClosing     = errors.New("session closing after reply")
	errNotMaster   = errors.New("upstream is not a master")
	errRoundTrip   = errors.New("upstream round trip timed out")
	errUpstreamErr = errors.New("upstream refused handshake")
)

// Replies the gateway produces itself.
var (
	replyOK        = resp.SimpleString("OK")
	replyTryAgain  = resp.ErrorValue(contracts.RedisErrorTryAgain + " " + contracts.ErrorMessagePrefix + " lock service master is not verified, retry")
	replyNoScript  = resp.ErrorValue("NOSCRIPT No matching script. Please use EVAL.")
	replyNoAuth    = resp.ErrorValue("NOAUTH Authentication required.")
	replyWrongPass = resp.ErrorValue("WRONGPASS invalid username-password pair or user is disabled.")
)

// rejectedCommand is sent instead of a command the gateway refuses inside
// MULTI. Redis rejects the unknown name at queue time and flags the
// transaction, so EXEC fails as it would have if Redis itself had refused
// the original command.
var rejectedCommand = []byte("RUBICON.REJECTED")

// entryKind says what the reply side does for one pipelined command.
type entryKind uint8

const (
	entForward     entryKind = iota // pass one upstream reply through
	entReply                        // write a reply made by the gateway
	entReplace                      // drop one upstream reply, write a gateway reply
	entInternal                     // hand one upstream reply to the command side
	entDiscard                      // drop the reply to the gateway's own command
	entHello                        // pass through; on success switch protocol
	entReset                        // pass through; on success back to RESP2
	entRelease                      // pass through; record the release
	entExtend                       // pass through; record the extension
	entExec                         // pass through; finish acquires queued in MULTI
	entPassthrough                  // from here on copy upstream verbatim
	entClose                        // flush and close the session
)

// entry is queued by the command side for every command sent upstream or
// answered locally, in order, so that replies keep the pipeline order even
// when the gateway rewrites or answers a command.
type entry struct {
	kind   entryKind
	cmd    int
	result int
	null   bool
	proto  resp.Proto
	reply  resp.Value
	op     lockproto.Op
	ttl    time.Duration
	tx     []txAcquire
	rel    *release // of a release, when the server keeps a ReleaseLog
	spent  time.Duration
}

// txAcquire is an acquire rewritten inside MULTI; its result is the
// index-th element of the EXEC reply.
type txAcquire struct {
	index int
	op    lockproto.Op
	fl    flavor
	ttl   time.Duration
}

type internalReply struct {
	v   resp.Value
	err error
}

// session is one client connection and its own upstream connection. The
// command side (run) reads client commands and writes upstream; the reply
// side (replyLoop) reads upstream replies and writes to the client. They
// meet only through pending, internal and the atomics.
type session struct {
	srv    *Server
	id     contracts.ClientID
	client net.Conn
	cr     *resp.Reader
	cw     *resp.Writer
	up     net.Conn
	ur     *resp.Reader
	uw     *resp.Writer

	pending   chan entry
	internal  chan internalReply
	done      chan struct{}
	closeOnce sync.Once

	proto atomic.Int32
	// recheck asks the command side to verify the master again before the
	// next acquire: set on READONLY and when a script reports that this
	// gateway's generation is behind.
	recheck atomic.Bool

	// Command side only.
	cmd         resp.Command
	authed      bool
	verified    bool
	haveGen     bool
	replid      string
	gen         int64
	inMulti     bool
	txCount     int
	tx          []txAcquire
	passthrough bool
	closing     bool
}

func newSession(srv *Server, conn net.Conn, id contracts.ClientID) *session {
	s := &session{
		srv:      srv,
		id:       id,
		client:   conn,
		cr:       resp.NewReader(conn, srv.limits),
		cw:       resp.NewWriter(conn),
		pending:  make(chan entry, srv.cfg.MaxPipeline),
		internal: make(chan internalReply, 1),
		done:     make(chan struct{}),
	}
	s.setProto(resp.RESP2)
	return s
}

func (s *session) setProto(p resp.Proto) {
	if p == resp.RESP3 {
		s.proto.Store(3)
	} else {
		s.proto.Store(2)
	}
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.client.Close()
		if s.up != nil {
			_ = s.up.Close()
		}
	})
}

func (s *session) run(ctx context.Context) {
	defer s.close()
	log := s.srv.log.With(slog.String("client_id", string(s.id)))
	if err := s.connect(ctx); err != nil {
		log.Warn("upstream connection failed", slog.Any("err", err))
		return
	}
	replyDone := make(chan struct{})
	go func() {
		defer close(replyDone)
		defer func() {
			if r := recover(); r != nil {
				log.Error("reply loop panic", slog.Any("panic", r))
			}
		}()
		s.replyLoop(ctx)
	}()
	err := s.commandLoop(ctx)
	close(s.pending)
	if err != nil && !errors.Is(err, resp.ErrProtocol) && !errors.Is(err, errClosing) {
		// The client is gone or the upstream broke: nobody is waiting for
		// the remaining replies.
		s.close()
	}
	<-replyDone
	for e := range s.pending {
		s.unconfirmed(e)
	}
	if err != nil && !isDisconnect(err) {
		log.Debug("session ended", slog.Any("err", err))
	}
}

func isDisconnect(err error) bool {
	var ne net.Error
	return errors.Is(err, errClosed) || errors.Is(err, errClosing) || errors.Is(err, net.ErrClosed) || (errors.As(err, &ne) && ne.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// connect dials the master and runs the handshake: AUTH as the gateway
// user, INFO replication to check role and master_replid, SCRIPT LOAD of
// the acquire scripts. The generation is fetched last; a failure there
// leaves the session usable, only acquires are refused until it succeeds.
func (s *session) connect(ctx context.Context) error {
	err := s.handshake(ctx)
	// A refused handshake on a reachable node (bad credentials, a replica)
	// is a configuration or failover matter, not an outage; anything else
	// means Redis cannot serve this gateway right now.
	s.srv.setRedisAvailable(err == nil || errors.Is(err, errUpstreamErr) || errors.Is(err, errNotMaster))
	return err
}

func (s *session) handshake(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.srv.cfg.UpstreamTimeout)
	defer cancel()
	conn, err := s.srv.deps.Dialer.DialMaster(ctx)
	if err != nil {
		return fmt.Errorf("dial master: %w", err)
	}
	s.up = conn
	s.ur = resp.NewReader(conn, s.srv.limits)
	s.uw = resp.NewWriter(conn)
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	auth := s.srv.cfg.UpstreamAuth
	if auth.Password != "" {
		if auth.Username != "" {
			_ = s.uw.WriteCommandString("AUTH", auth.Username, auth.Password)
		} else {
			_ = s.uw.WriteCommandString("AUTH", auth.Password)
		}
	}
	_ = s.uw.WriteCommandString("INFO", "replication")
	for _, sc := range s.srv.scripts {
		_ = s.uw.WriteCommand([]byte("SCRIPT"), []byte("LOAD"), sc.text)
	}
	if err := s.uw.Flush(); err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	if auth.Password != "" {
		v, err := s.ur.ReadValue()
		if err != nil {
			return fmt.Errorf("handshake auth: %w", err)
		}
		if v.IsError() {
			return fmt.Errorf("%w: auth: %s", errUpstreamErr, v.Str)
		}
	}
	info, err := s.ur.ReadValue()
	if err != nil {
		return fmt.Errorf("handshake info: %w", err)
	}
	for _, sc := range s.srv.scripts {
		v, err := s.ur.ReadValue()
		if err != nil {
			return fmt.Errorf("handshake script load: %w", err)
		}
		if v.IsError() || !bytes.Equal(v.Str, sc.sha) {
			return fmt.Errorf("%w: script load: %s", errUpstreamErr, v.Str)
		}
	}
	_ = conn.SetDeadline(time.Time{})

	role, replid := parseReplication(info)
	if role != "master" {
		return fmt.Errorf("%w: role %q", errNotMaster, role)
	}
	s.verified, s.replid = true, replid
	if gen, err := s.srv.deps.Generations.Generation(ctx, replid); err != nil {
		s.srv.log.Warn("generation unavailable, acquires will be refused", slog.String("replid", replid), slog.Any("err", err))
	} else {
		s.gen, s.haveGen = gen, true
	}
	return nil
}

func (s *session) commandLoop(ctx context.Context) error {
	idle := s.srv.cfg.IdleTimeout
	for {
		if idle > 0 && !s.passthrough {
			_ = s.client.SetReadDeadline(time.Now().Add(idle))
		} else {
			_ = s.client.SetReadDeadline(time.Time{})
		}
		err := s.cr.ReadCommand(&s.cmd)
		if err != nil {
			if errors.Is(err, resp.ErrProtocol) && !s.passthrough {
				_ = s.push(entry{kind: entReply, reply: resp.ErrorValue("ERR Protocol error: " + err.Error()), cmd: len(cmdNames), result: resError})
				_ = s.push(entry{kind: entClose})
			}
			return err
		}
		if len(s.cmd.Args) == 0 {
			continue
		}
		start := time.Now()
		if err := s.dispatch(ctx, start); err != nil {
			return err
		}
		if s.closing {
			return errClosing
		}
		if s.cr.Buffered() == 0 {
			if err := s.uw.Flush(); err != nil {
				return err
			}
		}
	}
}

// push queues an entry. A full queue means the client pipelines faster than
// Redis answers; the upstream buffer is flushed first so that the replies
// that will free the queue are actually requested.
func (s *session) push(e entry) error {
	select {
	case s.pending <- e:
		return nil
	default:
	}
	if err := s.uw.Flush(); err != nil {
		return err
	}
	select {
	case s.pending <- e:
		return nil
	case <-s.done:
		return errClosed
	}
}

// roundTrip sends a command of the gateway's own on the session's upstream
// connection, behind whatever the client has pipelined, and waits for its
// reply. The client's later commands wait meanwhile; this is the price of
// knowing the outcome of an acquire before answering it.
func (s *session) roundTrip(ctx context.Context, args ...[]byte) (resp.Value, error) {
	if err := s.uw.WriteCommand(args...); err != nil {
		return resp.Value{}, err
	}
	if err := s.push(entry{kind: entInternal}); err != nil {
		return resp.Value{}, err
	}
	if err := s.uw.Flush(); err != nil {
		return resp.Value{}, err
	}
	t := time.NewTimer(s.srv.cfg.UpstreamTimeout)
	defer t.Stop()
	select {
	case r := <-s.internal:
		return r.v, r.err
	case <-s.done:
		return resp.Value{}, errClosed
	case <-ctx.Done():
		return resp.Value{}, ctx.Err()
	case <-t.C:
		// The reply may still arrive and would be taken for the answer to
		// the next round trip, so the session cannot continue.
		return resp.Value{}, errRoundTrip
	}
}

func (s *session) forward(idx int, start time.Time) error {
	if err := s.uw.WriteRaw(s.cmd.Raw); err != nil {
		return err
	}
	s.countTx()
	return s.push(entry{kind: entForward, cmd: idx, spent: time.Since(start)})
}

func (s *session) reply(idx int, v resp.Value, result int) error {
	return s.push(entry{kind: entReply, cmd: idx, reply: v, result: result})
}

// reject answers a command with an error without running it. Inside MULTI
// the transaction is spoiled as well (see rejectedCommand).
func (s *session) reject(idx int, v resp.Value) error {
	if !s.inMulti {
		return s.reply(idx, v, resRejected)
	}
	if err := s.uw.WriteCommand(rejectedCommand); err != nil {
		return err
	}
	s.countTx()
	return s.push(entry{kind: entReplace, cmd: idx, reply: v, result: resRejected})
}

func (s *session) countTx() {
	if s.inMulti {
		s.txCount++
	}
}

func (s *session) dispatch(ctx context.Context, start time.Time) error {
	c := &s.cmd
	if s.passthrough {
		// Replies can no longer be matched to commands, so an acquire cannot
		// be rewritten; Redis answers the substitute with an error and the
		// client sees a failed attempt instead of an unfenced lock.
		if k := s.srv.deps.Recognizer.Classify(c.Args).Op.Kind; k == lockproto.Acquire || k == lockproto.ExtendOrAcquire {
			return s.uw.WriteCommand(rejectedCommand)
		}
		return s.uw.WriteRaw(c.Raw)
	}
	idx := cmdIndex(c.Args[0])
	if s.srv.authRequired() && !s.authed && !c.Is("AUTH") && !c.Is("HELLO") && !c.Is("QUIT") {
		return s.reply(idx, replyNoAuth, resRejected)
	}
	switch {
	case c.Is("AUTH"):
		return s.handleAuth(idx)
	case c.Is("HELLO"):
		return s.handleHello(idx, start)
	case c.Is("RESET"):
		return s.handleReset(idx, start)
	case c.Is("MULTI"):
		err := s.forward(idx, start)
		s.inMulti, s.txCount, s.tx = true, 0, nil
		return err
	case c.Is("EXEC"):
		s.inMulti = false
		tx := s.tx
		s.tx = nil
		if err := s.uw.WriteRaw(c.Raw); err != nil {
			return err
		}
		return s.push(entry{kind: entExec, cmd: idx, tx: tx, spent: time.Since(start)})
	case c.Is("DISCARD"):
		s.inMulti, s.tx = false, nil
		return s.forward(idx, start)
	case c.Is("SUBSCRIBE"), c.Is("PSUBSCRIBE"), c.Is("SSUBSCRIBE"), c.Is("MONITOR"):
		return s.enterPassthrough()
	}

	cl := s.srv.deps.Recognizer.Classify(c.Args)
	if cl.UnknownSHA {
		return s.reject(idx, replyNoScript)
	}
	switch cl.Op.Kind {
	case lockproto.Acquire, lockproto.ExtendOrAcquire:
		return s.acquire(ctx, cl.Op, idx, start)
	case lockproto.Release:
		if err := s.uw.WriteRaw(c.Raw); err != nil {
			return err
		}
		s.countTx()
		if s.inMulti {
			// The reply is QUEUED; a lock released in a transaction simply
			// expires from the cache.
			return s.push(entry{kind: entForward, cmd: idx, spent: time.Since(start)})
		}
		return s.push(entry{kind: entRelease, cmd: idx, op: cl.Op, rel: s.newRelease(cl.Op), spent: time.Since(start)})
	case lockproto.Extend:
		return s.extend(cl.Op, idx, start)
	}
	return s.forward(idx, start)
}

// enterPassthrough switches the session to verbatim copying for the
// subscriber mode and MONITOR, where Redis sends messages nobody asked
// for. Client libraries keep subscriptions on dedicated connections, so
// nothing is lost for lock traffic; the session stays verbatim until it
// closes.
func (s *session) enterPassthrough() error {
	if err := s.uw.WriteRaw(s.cmd.Raw); err != nil {
		return err
	}
	s.passthrough = true
	return s.push(entry{kind: entPassthrough})
}

func (s *session) handleAuth(idx int) error {
	a := s.cmd.Args
	var user, pass []byte
	switch len(a) {
	case 2:
		pass = a[1]
	case 3:
		user, pass = a[1], a[2]
	default:
		return s.reply(idx, resp.ErrorValue("ERR wrong number of arguments for 'auth' command"), resError)
	}
	// AUTH is answered by the gateway and never forwarded: the upstream
	// connection is already authenticated as the gateway user.
	if !s.srv.checkAuth(user, pass) {
		return s.reply(idx, replyWrongPass, resRejected)
	}
	s.authed = true
	return s.reply(idx, replyOK, resOK)
}

// handleHello checks HELLO ... AUTH locally and forwards HELLO without the
// credentials, so that Redis switches the protocol of the upstream
// connection together with the client's.
func (s *session) handleHello(idx int, start time.Time) error {
	a := s.cmd.Args
	out := [][]byte{a[0]}
	var proto resp.Proto
	authOK := false
	if len(a) > 1 {
		out = append(out, a[1])
		switch string(a[1]) {
		case "2":
			proto = resp.RESP2
		case "3":
			proto = resp.RESP3
		}
		for i := 2; i < len(a); i++ {
			switch {
			case resp.EqualFold(a[i], "AUTH") && i+2 < len(a):
				if !s.srv.checkAuth(a[i+1], a[i+2]) {
					return s.reply(idx, replyWrongPass, resRejected)
				}
				authOK = true
				i += 2
			default:
				out = append(out, a[i])
			}
		}
	}
	if authOK {
		s.authed = true
	}
	if s.srv.authRequired() && !s.authed {
		return s.reply(idx, resp.ErrorValue("NOAUTH HELLO must be called with the client already authenticated, otherwise the HELLO <proto> AUTH <user> <pass> option can be used to authenticate the client and select the RESP protocol version at the same time"), resRejected)
	}
	if err := s.uw.WriteCommand(out...); err != nil {
		return err
	}
	return s.push(entry{kind: entHello, cmd: idx, proto: proto, spent: time.Since(start)})
}

// handleReset forwards RESET and then authenticates the upstream connection
// again, since RESET logs the connection back in as the default user.
func (s *session) handleReset(idx int, start time.Time) error {
	if err := s.uw.WriteRaw(s.cmd.Raw); err != nil {
		return err
	}
	if err := s.push(entry{kind: entReset, cmd: idx, spent: time.Since(start)}); err != nil {
		return err
	}
	s.inMulti, s.tx = false, nil
	if s.srv.authRequired() {
		s.authed = false
	}
	auth := s.srv.cfg.UpstreamAuth
	if auth.Password == "" {
		return nil
	}
	var err error
	if auth.Username != "" {
		err = s.uw.WriteCommandString("AUTH", auth.Username, auth.Password)
	} else {
		err = s.uw.WriteCommandString("AUTH", auth.Password)
	}
	if err != nil {
		return err
	}
	return s.push(entry{kind: entDiscard})
}
