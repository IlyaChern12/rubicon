package observability

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/IlyaChern12/rubicon/internal/contracts"
)

// demoMetrics are exported by demo/internal/pauses (a separate module) and
// by the Go runtime collector of the demo services.
var demoMetrics = []string{
	"demo_pause_injected_seconds",
	"demo_operations_total",
	"demo_lock_lost_total",
	"demo_jvm_gc_pause_seconds",
	"demo_jvm_safepoint_seconds",
	"demo_jvm_time_to_safepoint_seconds",
	"go_sched_pauses_total_gc_seconds",
}

// outboxMetrics are local to the journal code and not in the contract.
var outboxMetrics = []string{
	"rubicon_outbox_s3_errors_total",
	"rubicon_journal_events_dropped_total",
}

var (
	quoted     = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	identifier = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)
	duration   = regexp.MustCompile(`\[[^\]]*\]`)
)

// metricNames returns the series names an expression reads: identifiers
// that look like metrics (prefixed or recording rule names).
func metricNames(expr string) []string {
	expr = quoted.ReplaceAllString(expr, `""`)
	expr = duration.ReplaceAllString(expr, "")
	var out []string
	for _, id := range identifier.FindAllString(expr, -1) {
		if strings.HasPrefix(id, "rubicon_") || strings.HasPrefix(id, "demo_") ||
			strings.HasPrefix(id, "go_") || strings.Contains(id, ":") || id == "up" {
			out = append(out, id)
		}
	}
	return out
}

type ruleFile struct {
	Groups []struct {
		Name  string `yaml:"name"`
		Rules []struct {
			Record      string            `yaml:"record"`
			Alert       string            `yaml:"alert"`
			Expr        string            `yaml:"expr"`
			Labels      map[string]string `yaml:"labels"`
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"rules"`
	} `yaml:"groups"`
}

func readYAML(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// known returns every series name a query may use: contract metrics with
// histogram suffixes, demo metrics, recording rules and up.
func known(t *testing.T) map[string]bool {
	t.Helper()
	k := map[string]bool{"up": true}
	add := func(name string) {
		for _, s := range []string{"", "_bucket", "_count", "_sum"} {
			k[name+s] = true
		}
	}
	for _, d := range contracts.MetricDescs() {
		add(d.Name)
	}
	for _, m := range slices.Concat(demoMetrics, outboxMetrics) {
		add(m)
	}
	var rec ruleFile
	readYAML(t, "prometheus/rules/recording.yml", &rec)
	for _, g := range rec.Groups {
		for _, r := range g.Rules {
			k[r.Record] = true
		}
	}
	return k
}

func checkExpr(t *testing.T, where, expr string, k map[string]bool) {
	t.Helper()
	if strings.TrimSpace(expr) == "" {
		t.Errorf("%s: empty expression", where)
		return
	}
	for _, m := range metricNames(expr) {
		if !k[m] {
			t.Errorf("%s: unknown series %q", where, m)
		}
	}
}

func TestRulesUseContractMetrics(t *testing.T) {
	k := known(t)
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"prometheus/rules/recording.yml", "prometheus/rules/alerts.yml"} {
		var rf ruleFile
		readYAML(t, f, &rf)
		for _, g := range rf.Groups {
			for _, r := range g.Rules {
				name := r.Record + r.Alert
				checkExpr(t, f+": "+name, r.Expr, k)
				if r.Alert == "" {
					if strings.Count(r.Record, ":") != 2 {
						t.Errorf("%s: recording rule %q is not level:metric:operation", f, r.Record)
					}
					continue
				}
				if !slices.Contains([]string{"info", "warning", "critical"}, r.Labels["severity"]) {
					t.Errorf("%s: alert %s has severity %q", f, r.Alert, r.Labels["severity"])
				}
				if r.Labels["scenario"] == "" || r.Annotations["summary"] == "" || r.Annotations["description"] == "" {
					t.Errorf("%s: alert %s needs a scenario label, summary and description", f, r.Alert)
				}
				// NFR-11: the README maps every alert to its chaos scenario.
				if !strings.Contains(string(readme), "`"+r.Alert+"`") {
					t.Errorf("alert %s is not described in README.md", r.Alert)
				}
			}
		}
	}
}

type panel struct {
	ID         int                      `json:"id"`
	Type       string                   `json:"type"`
	Title      string                   `json:"title"`
	Datasource *datasource              `json:"datasource"`
	GridPos    struct{ X, Y, W, H int } `json:"gridPos"`
	Targets    []struct {
		Datasource *datasource `json:"datasource"`
		Expr       string      `json:"expr"`
		RawSQL     string      `json:"rawSql"`
	} `json:"targets"`
	Panels []panel `json:"panels"`
}

type datasource struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

type dashboard struct {
	UID           string  `json:"uid"`
	Title         string  `json:"title"`
	SchemaVersion int     `json:"schemaVersion"`
	Editable      bool    `json:"editable"`
	Panels        []panel `json:"panels"`
}

func provisionedDatasources(t *testing.T) map[string]string {
	t.Helper()
	var f struct {
		Datasources []struct {
			UID  string `yaml:"uid"`
			Type string `yaml:"type"`
		} `yaml:"datasources"`
	}
	readYAML(t, "grafana/provisioning/datasources/datasources.yml", &f)
	out := map[string]string{}
	for _, d := range f.Datasources {
		out[d.UID] = d.Type
	}
	return out
}

func TestDashboards(t *testing.T) {
	k := known(t)
	ds := provisionedDatasources(t)
	files, err := filepath.Glob("grafana/dashboards/*.json")
	if err != nil || len(files) != 4 {
		t.Fatalf("dashboards: %v %v", files, err)
	}
	uids := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var d dashboard
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if d.UID == "" || d.Title == "" || d.SchemaVersion < 39 || d.Editable {
			t.Errorf("%s: uid %q title %q schema %d editable %v", f, d.UID, d.Title, d.SchemaVersion, d.Editable)
		}
		if prev, dup := uids[d.UID]; dup {
			t.Errorf("%s and %s share uid %s", prev, f, d.UID)
		}
		uids[d.UID] = f

		ids := map[int]bool{}
		var cells [][24]bool
		for _, p := range flatten(d.Panels) {
			where := f + ": " + p.Title
			if ids[p.ID] {
				t.Errorf("%s: duplicate panel id %d", where, p.ID)
			}
			ids[p.ID] = true
			g := p.GridPos
			if g.W <= 0 || g.H <= 0 || g.X < 0 || g.X+g.W > 24 {
				t.Errorf("%s: grid position %+v", where, g)
			}
			for y := g.Y; y < g.Y+g.H; y++ {
				for len(cells) <= y {
					cells = append(cells, [24]bool{})
				}
				for x := g.X; x < min(g.X+g.W, 24); x++ {
					if cells[y][x] {
						t.Errorf("%s: overlaps another panel at %d,%d", where, x, y)
					}
					cells[y][x] = true
				}
			}
			if p.Type == "row" || p.Type == "alertlist" {
				continue
			}
			if p.Datasource == nil || ds[p.Datasource.UID] != p.Datasource.Type {
				t.Errorf("%s: data source %+v is not provisioned", where, p.Datasource)
			}
			if len(p.Targets) == 0 {
				t.Errorf("%s: no queries", where)
			}
			for _, q := range p.Targets {
				if q.Datasource == nil || ds[q.Datasource.UID] != q.Datasource.Type {
					t.Errorf("%s: query data source %+v is not provisioned", where, q.Datasource)
					continue
				}
				switch q.Datasource.UID {
				case "prometheus":
					checkExpr(t, where, q.Expr, k)
				case "fence":
					if !strings.Contains(q.RawSQL, "fence.") {
						t.Errorf("%s: SQL does not read the fence schema", where)
					}
				}
			}
		}
	}
}

func flatten(ps []panel) []panel {
	var out []panel
	for i := range ps {
		out = append(out, ps[i])
		out = append(out, flatten(ps[i].Panels)...)
	}
	return out
}

// The demo targets must use the port the compose file gives the pause
// telemetry, and the gateways the ops port of the gateway configuration.
func TestTargetsMatchCompose(t *testing.T) {
	var compose struct {
		Pause map[string]string `yaml:"x-pause-env"`
	}
	readYAML(t, "compose.yaml", &compose)
	port := strings.TrimPrefix(compose.Pause["PAUSES_METRICS_ADDR"], ":")
	if port == "" {
		t.Fatal("no PAUSES_METRICS_ADDR in compose.yaml")
	}
	var groups []struct {
		Targets []string `yaml:"targets"`
	}
	readYAML(t, "prometheus/targets/demo.yml", &groups)
	n := 0
	for _, g := range groups {
		for _, target := range g.Targets {
			n++
			if !strings.HasSuffix(target, ":"+port) {
				t.Errorf("demo target %s, want port %s", target, port)
			}
		}
	}
	if n != 6 {
		t.Errorf("%d demo targets, want 6", n)
	}
	var gw struct {
		Listeners struct {
			Ops struct {
				Addr string `yaml:"addr"`
			} `yaml:"ops"`
		} `yaml:"listeners"`
	}
	readYAML(t, "../compose/gateway/rubicon.yaml", &gw)
	readYAML(t, "prometheus/targets/gateways.yml", &groups)
	for _, g := range groups {
		for _, target := range g.Targets {
			if !strings.HasSuffix(target, gw.Listeners.Ops.Addr) {
				t.Errorf("gateway target %s, ops listener %s", target, gw.Listeners.Ops.Addr)
			}
		}
	}
}

func TestMetricNames(t *testing.T) {
	got := metricNames(`sum by (le) (rate(rubicon_lock_hold_seconds_bucket{pattern=~"lock:.*"}[5m])) / up and pattern:x:p99 > 0.5`)
	want := []string{"rubicon_lock_hold_seconds_bucket", "up", "pattern:x:p99"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
