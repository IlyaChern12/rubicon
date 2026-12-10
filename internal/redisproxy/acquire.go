package redisproxy

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/IlyaChern12/rubicon/internal/contracts"
	"github.com/IlyaChern12/rubicon/internal/lockproto"
	"github.com/IlyaChern12/rubicon/internal/resp"
)

// masterOK reports whether a Lua acquire may run on this connection: the
// node has answered role:master, its master_replid is known, a generation
// was obtained for it, and it is the newest master the gateway knows of
// (docs/contracts.md, section 3). fatal means the connection points at a
// node that is no longer the master and the session must be closed so the
// client reconnects through Sentinel.
func (s *session) masterOK(ctx context.Context) (ok, fatal bool) {
	if s.recheck.Swap(false) {
		s.verified = false
	}
	gens := s.srv.deps.Generations
	cur, curGen := gens.Current()
	if s.verified && s.haveGen && s.replid == cur && s.gen == curGen {
		return true, false
	}
	if !s.verified || s.replid != cur {
		v, err := s.roundTrip(ctx, []byte("INFO"), []byte("replication"))
		if err != nil {
			return false, true
		}
		role, replid := parseReplication(v)
		if role != "master" {
			return false, true
		}
		if replid != s.replid {
			s.haveGen = false
		}
		s.verified, s.replid = true, replid
	}
	if !s.haveGen {
		gen, err := gens.Generation(ctx, s.replid)
		if err != nil {
			s.srv.log.Warn("generation unavailable", slog.String("replid", s.replid), slog.Any("err", err))
			return false, false
		}
		s.gen, s.haveGen = gen, true
	}
	cur, curGen = gens.Current()
	if s.replid != cur || s.gen != curGen {
		// Another master has been seen since: this node is a stale master
		// or a replica that has not caught up with the switch.
		return false, true
	}
	return true, false
}

// acquire runs a recognized acquire as the gateway's Lua script and answers
// the client in the format of the original command.
func (s *session) acquire(ctx context.Context, op lockproto.Op, idx int, start time.Time) error {
	if s.inMulti {
		return s.acquireInMulti(op, idx, start)
	}
	ok, fatal := s.masterOK(ctx)
	if !ok {
		s.srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultRejected)
		if err := s.reject(idx, replyTryAgain); err != nil {
			return err
		}
		if fatal {
			s.closing = true
			return s.push(entry{kind: entClose})
		}
		return nil
	}
	fl := flavorOf(op)
	ttl := s.srv.lease(op.Keys[0], op.TTL)
	sc := s.srv.scripts[fl]
	args := s.scriptArgs(op, fl, ttl, []byte("EVALSHA"), sc.sha)
	v, err := s.roundTrip(ctx, args...)
	if err != nil {
		return err
	}
	if v.ErrorCode() == "NOSCRIPT" {
		// Someone ran SCRIPT FLUSH since the handshake. The script did not
		// run, so sending the text is safe and loads it again.
		args[0], args[1] = []byte("EVAL"), sc.text
		if v, err = s.roundTrip(ctx, args...); err != nil {
			return err
		}
	}
	reply, null, behind := s.finishAcquire(ctx, op, fl, ttl, v)
	if behind {
		s.verified = false
	}
	e := entry{kind: entReply, cmd: idx, reply: reply, null: null, result: resOK}
	switch {
	case behind:
		e.result = resRejected
	case reply.IsError():
		e.result = resError
	}
	s.srv.metrics.addedLatency(time.Since(start))
	return s.push(e)
}

// acquireInMulti queues the script inside a transaction. A round trip is
// impossible here, so the master must already be verified; the result is
// rewritten when the EXEC reply arrives.
func (s *session) acquireInMulti(op lockproto.Op, idx int, start time.Time) error {
	cur, curGen := s.srv.deps.Generations.Current()
	if s.recheck.Load() || !s.verified || !s.haveGen || s.replid != cur || s.gen != curGen {
		s.srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultRejected)
		return s.reject(idx, replyTryAgain)
	}
	fl := flavorOf(op)
	ttl := s.srv.lease(op.Keys[0], op.TTL)
	sc := s.srv.scripts[fl]
	// EVAL rather than EVALSHA: a NOSCRIPT inside EXEC could not be retried.
	if err := s.uw.WriteCommand(s.scriptArgs(op, fl, ttl, []byte("EVAL"), sc.text)...); err != nil {
		return err
	}
	s.tx = append(s.tx, txAcquire{index: s.txCount, op: op, fl: fl, ttl: ttl})
	s.countTx()
	return s.push(entry{kind: entForward, cmd: idx, spent: time.Since(start)})
}

// scriptArgs builds EVAL/EVALSHA of an acquire script. The argument order
// follows the original command so the scripts read like the ones they
// replace: token first for SET NX, lease first for Redisson.
func (s *session) scriptArgs(op lockproto.Op, fl flavor, ttl time.Duration, cmd, body []byte) [][]byte {
	key := op.Keys[0]
	ms := itoa(ttl.Milliseconds())
	a1, a2 := op.Tokens[0], ms
	if fl == flavorRedisson {
		a1, a2 = ms, op.Tokens[0]
	}
	return [][]byte{
		cmd, body, []byte("3"),
		[]byte(key), []byte(key.EpochKey()), []byte(key.HolderKey()),
		a1, a2, itoa(s.gen), []byte(s.id), itoa(s.srv.deps.Now().UnixMilli()),
	}
}

// finishAcquire interprets the script result, records the acquisition and
// returns the reply the original command would have produced. null means
// "the null of the session protocol". behind means the script refused
// because another replica has seen a newer generation.
func (s *session) finishAcquire(ctx context.Context, op lockproto.Op, fl flavor, ttl time.Duration, v resp.Value) (reply resp.Value, null, behind bool) {
	srv := s.srv
	if v.IsError() {
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultError)
		return v, false, false
	}
	code, a, b, ok := scriptResult(v)
	if !ok {
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultError)
		srv.log.Error("unexpected acquire script reply", slog.String("kind", v.Kind.String()))
		return resp.ErrorValue("ERR " + contracts.ErrorMessagePrefix + " unexpected lock script reply"), false, false
	}
	key := op.Keys[0]
	now := srv.deps.Now()
	switch code {
	case resBehind:
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultRejected)
		return replyTryAgain, false, true
	case resBusy:
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultFail)
		switch fl {
		case flavorRedisson:
			return resp.Integer(a), false, false
		case flavorExtendOrAcquire:
			return resp.Integer(0), false, false
		default:
			return resp.Value{}, true, false
		}
	case resReentered:
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultOK)
		if srv.deps.Cache != nil {
			srv.deps.Cache.Extend(s.id, key, now.Add(ttl))
		}
		if fl == flavorExtendOrAcquire {
			srv.emit(ctx, contracts.Event{
				Type: contracts.EventLockExtended, ClientID: s.id, LockKey: key,
				Details: map[string]any{"lib": op.Lib, "ttl_ms": ttl.Milliseconds()},
			})
			return resp.Integer(a), false, false
		}
		return resp.Value{}, true, false
	}

	epoch := contracts.Epoch{Generation: a, Counter: b}
	srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultOK)
	if srv.deps.Cache != nil {
		srv.deps.Cache.Put(s.id, key, CacheEntry{Epoch: epoch, AcquiredAt: now, ExpiresAt: now.Add(ttl)})
	}
	srv.emit(ctx, contracts.Event{
		Type: contracts.EventLockAcquired, ClientID: s.id, LockKey: key, Epoch: epoch,
		Details: map[string]any{
			"lib":              op.Lib,
			"ttl_ms":           ttl.Milliseconds(),
			"requested_ttl_ms": op.TTL.Milliseconds(),
		},
	})
	switch fl {
	case flavorRedisson:
		return resp.Value{}, true, false
	case flavorExtendOrAcquire:
		return resp.Integer(1), false, false
	default:
		return replyOK, false, false
	}
}

// scriptResult unpacks {code, a[, b]} from an acquire script reply.
func scriptResult(v resp.Value) (code, a, b int64, ok bool) {
	n := len(v.Elems)
	if v.Kind != resp.KindArray || n < 2 || n > 3 {
		return 0, 0, 0, false
	}
	var nums [3]int64
	for i, e := range v.Elems {
		if e.Kind != resp.KindInteger {
			return 0, 0, 0, false
		}
		nums[i] = e.Int
	}
	if nums[0] == resAcquired && n != 3 {
		return 0, 0, 0, false
	}
	return nums[0], nums[1], nums[2], true
}

// extend forwards an extension, raising its lease to the recommendation
// when that is longer.
func (s *session) extend(op lockproto.Op, idx int, start time.Time) error {
	var ttl time.Duration
	for _, k := range op.Keys {
		ttl = max(ttl, s.srv.lease(k, op.TTL))
	}
	var err error
	if ttl > op.TTL && op.TTLArg >= 0 {
		args := slices.Clone(s.cmd.Args)
		args[op.TTLArg] = itoa(ttl.Milliseconds())
		err = s.uw.WriteCommand(args...)
	} else {
		ttl = op.TTL
		err = s.uw.WriteRaw(s.cmd.Raw)
	}
	if err != nil {
		return err
	}
	s.countTx()
	if s.inMulti {
		return s.push(entry{kind: entForward, cmd: idx, spent: time.Since(start)})
	}
	return s.push(entry{kind: entExtend, cmd: idx, op: op, ttl: ttl, spent: time.Since(start)})
}

// recordRelease runs on the reply side after a release reply.
func (s *session) recordRelease(ctx context.Context, en entry, v resp.Value) {
	srv, op := s.srv, en.op
	if v.IsError() {
		s.unconfirmed(en)
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultError)
		return
	}
	if !lockproto.Released(op, v) {
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultFail)
		return
	}
	srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultOK)
	key := op.Keys[0]
	ev := contracts.Event{Type: contracts.EventLockReleased, ClientID: s.id, LockKey: key, Details: map[string]any{"lib": op.Lib}}
	if srv.deps.Cache != nil {
		if e, ok := srv.deps.Cache.Remove(s.id, key); ok {
			ev.Epoch = e.Epoch
			hold := srv.deps.Now().Sub(e.AcquiredAt)
			srv.observeHold(key, hold)
			ev.Details["hold_ms"] = hold.Milliseconds()
		}
	}
	if en.rel != nil {
		en.rel.acked, en.rel.epoch = true, ev.Epoch
		srv.deps.Releases.add(en.rel)
	}
	srv.emit(ctx, ev)
}

// newRelease copies what a replay needs out of the command buffer.
func (s *session) newRelease(op lockproto.Op) *release {
	if s.srv.deps.Releases == nil || len(op.Keys) == 0 || len(op.Tokens) == 0 {
		return nil
	}
	r := &release{key: op.Keys[0], token: string(op.Tokens[0])}
	if op.Script != lockproto.ScriptRedissonRelease {
		return r
	}
	// EVAL script numkeys lock channel [latch] message lease field [publish ...]
	args := s.cmd.Args
	nk, err := strconv.Atoi(string(args[2]))
	if err != nil || nk < 2 || len(args) < 3+nk+3 {
		return nil
	}
	r.redisson, r.channel, r.message, r.publish = true, string(args[4]), string(args[3+nk]), "PUBLISH"
	if argv := args[3+nk:]; len(argv) > 3 && resp.EqualFold(argv[3], "SPUBLISH") {
		r.publish = "SPUBLISH"
	}
	return r
}

// unconfirmed remembers a release that was sent but got no answer, or an
// error: the owner is done with the lock, whatever became of the command.
func (s *session) unconfirmed(e entry) {
	if e.kind == entRelease && e.rel != nil {
		s.srv.deps.Releases.add(e.rel)
	}
}

// recordExtend runs on the reply side after an extension reply.
func (s *session) recordExtend(ctx context.Context, op lockproto.Op, ttl time.Duration, v resp.Value) {
	srv := s.srv
	if v.IsError() {
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultError)
		return
	}
	now := srv.deps.Now()
	for i, ok := range lockproto.Extended(op, v) {
		if !ok {
			srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultFail)
			continue
		}
		srv.metrics.lockOp(op.Lib, op.Kind, contracts.ResultOK)
		key := op.Keys[i]
		if srv.deps.Cache != nil {
			srv.deps.Cache.Extend(s.id, key, now.Add(ttl))
		}
		srv.emit(ctx, contracts.Event{
			Type: contracts.EventLockExtended, ClientID: s.id, LockKey: key,
			Details: map[string]any{"lib": op.Lib, "ttl_ms": ttl.Milliseconds()},
		})
	}
}
