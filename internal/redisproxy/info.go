package redisproxy

import (
	"bytes"

	"github.com/IlyaChern12/rubicon/internal/resp"
)

// parseReplication extracts role and master_replid from an INFO
// replication reply: a bulk string on RESP2 connections, a verbatim
// string with a txt: prefix after HELLO 3.
func parseReplication(v resp.Value) (role, replid string) {
	var text []byte
	switch v.Kind {
	case resp.KindBulkString:
		text = v.Str
	case resp.KindVerbatim:
		if len(v.Str) >= 4 {
			text = v.Str[4:]
		}
	default:
		return "", ""
	}
	return parseReplicationText(text)
}

func parseReplicationText(text []byte) (role, replid string) {
	for line := range bytes.SplitSeq(text, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		k, val, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		switch string(k) {
		case "role":
			role = string(val)
		case "master_replid":
			replid = string(val)
		}
	}
	return role, replid
}
