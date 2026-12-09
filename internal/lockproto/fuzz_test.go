package lockproto

import (
	"bytes"
	"testing"

	"github.com/IlyaChern12/rubicon/internal/resp"
)

// FuzzClassify feeds arbitrary requests to the recognizer. It must not
// panic, and every recognized operation must point at arguments that exist.
func FuzzClassify(f *testing.F) {
	seeds := []string{
		"*6\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n$2\r\nNX\r\n$2\r\nPX\r\n$3\r\n100\r\n",
		"*4\r\n$7\r\nEVALSHA\r\n$40\r\ne950836ed1e694540c503ef9972b8de518044d3b\r\n$1\r\n1\r\n$1\r\nk\r\n",
		"*5\r\n$4\r\nEVAL\r\n$5\r\nKEYS[\r\n$1\r\n1\r\n$1\r\nk\r\n$1\r\nt\r\n",
		"*3\r\n$6\r\nSCRIPT\r\n$4\r\nLOAD\r\n$8\r\nreturn 1\r\n",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	r := NewRecognizer(64)
	f.Fuzz(func(t *testing.T, in []byte) {
		var c resp.Command
		if err := resp.NewReader(bytes.NewReader(in), resp.Limits{MaxBulk: 1 << 14, MaxElems: 64}).ReadCommand(&c); err != nil {
			return
		}
		got := r.Classify(c.Args)
		op := got.Op
		if op.Kind == None {
			return
		}
		if len(op.Keys) == 0 || len(op.Keys) != len(op.Tokens) {
			t.Fatalf("op without keys: %+v", op)
		}
		if op.TTLArg >= len(c.Args) {
			t.Fatalf("TTLArg %d out of %d args", op.TTLArg, len(c.Args))
		}
		if op.Kind != Release && (op.TTLArg < 0 || op.TTL <= 0) {
			t.Fatalf("%v without lease", op.Kind)
		}
	})
}
