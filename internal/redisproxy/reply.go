package redisproxy

import (
	"context"
	"log/slog"
	"time"

	"github.com/IlyaChern12/rubicon/internal/resp"
)

// replyLoop is the reply side of a session. It takes one entry per command
// in pipeline order and writes the matching reply to the client. Push
// frames (RESP3 out-of-band messages) are forwarded whenever they arrive
// and never consume an entry.
func (s *session) replyLoop(ctx context.Context) {
	var buf []byte
	for e := range s.pending {
		var err error
		switch e.kind {
		case entReply:
			err = s.writeReply(e)
		case entClose:
			_ = s.cw.Flush()
			s.close()
			return
		case entPassthrough:
			if err := s.cw.Flush(); err == nil {
				s.copyVerbatim(buf)
			}
			s.close()
			return
		case entForward:
			buf, err = s.forwardReply(e, buf)
		default:
			err = s.valueReply(ctx, e)
		}
		if err != nil {
			s.close()
			return
		}
		if len(s.pending) == 0 {
			if err := s.cw.Flush(); err != nil {
				s.close()
				return
			}
		}
	}
	_ = s.cw.Flush()
}

func (s *session) writeReply(e entry) error {
	v := e.reply
	if e.null {
		v = resp.NullFor(resp.Proto(s.proto.Load()))
	}
	s.srv.metrics.command(e.cmd, e.result)
	return s.cw.WriteValue(v)
}

// forwardReply copies one reply without decoding it into a Value: the
// path every ordinary command takes.
func (s *session) forwardReply(e entry, buf []byte) ([]byte, error) {
	for {
		var k resp.Kind
		var err error
		buf, k, err = s.ur.ReadRaw(buf[:0])
		if err != nil {
			return buf, err
		}
		start := time.Now()
		if err := s.cw.WriteRaw(buf); err != nil {
			return buf, err
		}
		if k == resp.KindPush {
			continue
		}
		result := resOK
		if k == resp.KindError || k == resp.KindBulkError {
			result = resError
			if hasPrefix(buf, "-READONLY") {
				s.recheck.Store(true)
			}
		}
		s.srv.metrics.command(e.cmd, result)
		s.srv.metrics.addedLatency(e.spent + time.Since(start))
		return buf, nil
	}
}

func hasPrefix(b []byte, p string) bool {
	return len(b) >= len(p) && string(b[:len(p)]) == p
}

// readReply decodes the next reply, forwarding push frames on the way.
func (s *session) readReply() (resp.Value, error) {
	for {
		v, err := s.ur.ReadValue()
		if err != nil {
			return v, err
		}
		if v.Kind != resp.KindPush {
			return v, nil
		}
		if err := s.cw.WriteValue(v); err != nil {
			return v, err
		}
	}
}

func (s *session) valueReply(ctx context.Context, e entry) error {
	v, err := s.readReply()
	if err != nil {
		s.unconfirmed(e)
		if e.kind == entInternal {
			select {
			case s.internal <- internalReply{err: err}:
			default:
			}
		}
		return err
	}
	result := resOK
	if v.IsError() {
		result = resError
	}
	switch e.kind {
	case entInternal:
		s.internal <- internalReply{v: v}
		return nil
	case entDiscard:
		if v.IsError() {
			s.srv.log.Warn("upstream re-authentication failed", slog.String("err", string(v.Str)))
			return errUpstreamErr
		}
		return nil
	case entReplace:
		e.kind = entReply
		return s.writeReply(e)
	case entHello:
		if !v.IsError() && e.proto != 0 {
			s.setProto(e.proto)
		}
	case entReset:
		if !v.IsError() {
			s.setProto(resp.RESP2)
		}
	case entRelease:
		s.recordRelease(ctx, e, v)
	case entExtend:
		s.recordExtend(ctx, e.op, e.ttl, v)
	case entExec:
		s.finishExec(ctx, e, &v)
	}
	s.srv.metrics.command(e.cmd, result)
	return s.cw.WriteValue(v)
}

// finishExec rewrites the results of acquires queued inside MULTI.
func (s *session) finishExec(ctx context.Context, e entry, v *resp.Value) {
	if v.Kind != resp.KindArray || v.Nil {
		return
	}
	proto := resp.Proto(s.proto.Load())
	for i := range e.tx {
		t := &e.tx[i]
		if t.index >= len(v.Elems) {
			continue
		}
		reply, null, behind := s.finishAcquire(ctx, t.op, t.fl, t.ttl, v.Elems[t.index])
		if behind {
			s.recheck.Store(true)
		}
		if null {
			reply = resp.NullFor(proto)
		}
		v.Elems[t.index] = reply
	}
}

// copyVerbatim forwards everything from upstream until either side closes.
func (s *session) copyVerbatim(buf []byte) {
	for {
		var err error
		buf, _, err = s.ur.ReadRaw(buf[:0])
		if err != nil {
			return
		}
		if err := s.cw.WriteRaw(buf); err != nil {
			return
		}
		if s.ur.Buffered() == 0 {
			if err := s.cw.Flush(); err != nil {
				return
			}
		}
	}
}
