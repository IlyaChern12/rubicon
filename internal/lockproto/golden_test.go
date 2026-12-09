package lockproto

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

// TestFR01_RecordedTraffic classifies the commands of real redsync and
// Redisson-style sessions recorded with MONITOR and compares the result
// with the golden file.
func TestFR01_RecordedTraffic(t *testing.T) {
	f, err := os.Open("testdata/traffic/redsync_redisson.monitor")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	r := NewRecognizer(0)
	var out strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		a, ok, err := parseMonitorLine(sc.Text())
		if err != nil {
			t.Fatalf("%q: %v", sc.Text(), err)
		}
		if !ok {
			continue
		}
		c := r.Classify(a)
		op := c.Op
		switch {
		case op.Kind != None:
			fmt.Fprintf(&out, "%-8s %-17s %-22s %-8s key=%s token=%s ttl=%v\n",
				strings.ToLower(string(a[0])), op.Kind, op.Script, op.Lib, op.Keys[0], op.Tokens[0], op.TTL)
		case c.UnknownSHA:
			fmt.Fprintf(&out, "%-8s unknown-sha\n", strings.ToLower(string(a[0])))
		default:
			fmt.Fprintf(&out, "%-8s none\n", strings.ToLower(string(a[0])))
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	const golden = "testdata/traffic/redsync_redisson.golden"
	if *update {
		if err := os.WriteFile(golden, []byte(out.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != string(want) {
		t.Fatalf("classification differs from %s (run with -update after checking):\n%s", golden, out.String())
	}
}

// parseMonitorLine extracts the arguments of a client command from a line
// of MONITOR output. Commands issued by scripts ([0 lua]) are skipped.
func parseMonitorLine(line string) ([][]byte, bool, error) {
	_, rest, ok := strings.Cut(line, " [")
	if !ok {
		return nil, false, nil
	}
	src, rest, ok := strings.Cut(rest, "] ")
	if !ok {
		return nil, false, fmt.Errorf("no closing bracket")
	}
	if strings.HasSuffix(src, " lua") {
		return nil, false, nil
	}
	var out [][]byte
	for rest != "" {
		rest = strings.TrimLeft(rest, " ")
		if rest == "" {
			break
		}
		if rest[0] != '"' {
			return nil, false, fmt.Errorf("argument does not start with a quote")
		}
		end := 1
		for end < len(rest) && rest[end] != '"' {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(rest) {
			return nil, false, fmt.Errorf("unterminated argument")
		}
		s, err := unquoteMonitor(rest[1:end])
		if err != nil {
			return nil, false, err
		}
		out = append(out, []byte(s))
		rest = rest[end+1:]
	}
	return out, len(out) > 0, nil
}

// unquoteMonitor reverses the escaping of sdscatrepr.
func unquoteMonitor(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("dangling backslash")
		}
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'x':
			if i+2 >= len(s) {
				return "", fmt.Errorf("short hex escape")
			}
			v, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
			if err != nil {
				return "", fmt.Errorf("hex escape: %w", err)
			}
			b.WriteByte(byte(v))
			i += 2
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String(), nil
}
