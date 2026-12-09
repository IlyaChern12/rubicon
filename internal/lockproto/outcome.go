package lockproto

import "github.com/IlyaChern12/rubicon/internal/resp"

// Released reports whether the reply to a release operation means the
// lock is gone. A partial release of a re-entered Redisson lock (reply 0)
// is not a release.
func Released(op Op, reply resp.Value) bool {
	if op.Kind != Release {
		return false
	}
	return reply.Kind == resp.KindInteger && reply.Int == 1
}

// Extended reports, for every key of an extend operation, whether the
// lease was prolonged.
func Extended(op Op, reply resp.Value) []bool {
	if op.Kind != Extend {
		return nil
	}
	out := make([]bool, len(op.Keys))
	switch {
	case op.Script == ScriptRedissonExtendBatch && reply.Kind == resp.KindArray:
		for i := range min(len(out), len(reply.Elems)) {
			e := reply.Elems[i]
			out[i] = e.Kind == resp.KindInteger && e.Int == 1
		}
	case reply.Kind == resp.KindInteger && reply.Int == 1 && len(out) > 0:
		out[0] = true
	case reply.Kind == resp.KindBoolean && reply.Int == 1 && len(out) > 0:
		// Lua true becomes a RESP3 boolean on connections after HELLO 3.
		out[0] = true
	}
	return out
}
