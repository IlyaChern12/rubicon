package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/IlyaChern12/rubicon/internal/config"
)

func TestSamplerRatio(t *testing.T) {
	tests := []struct {
		ratio float64
		want  string
	}{
		{1, "AlwaysOnSampler"},
		{2, "AlwaysOnSampler"},
		{0, "AlwaysOffSampler"},
		{-1, "AlwaysOffSampler"},
		{0.25, "TraceIDRatioBased{0.25}"},
	}
	for _, tt := range tests {
		if got := sampler(tt.ratio).Description(); !strings.Contains(got, tt.want) || !strings.HasPrefix(got, "ParentBased") {
			t.Errorf("sampler(%v) = %s, want parent based %s", tt.ratio, got, tt.want)
		}
	}
}

func TestResourceCarriesGatewayID(t *testing.T) {
	res, err := newResource(Resource{ServiceName: "rubicon", Version: "v0.1.0", GatewayID: "gateway-1"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[attribute.Key]string{}
	for _, kv := range res.Attributes() {
		got[kv.Key] = kv.Value.String()
	}
	for k, want := range map[attribute.Key]string{
		"service.name":        "rubicon",
		"service.version":     "v0.1.0",
		"service.instance.id": "gateway-1",
		AttrGatewayID:         "gateway-1",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
}

func TestSetupTracingDisabled(t *testing.T) {
	tr, err := SetupTracing(context.Background(), config.Telemetry{ServiceName: "rubicon"}, Resource{})
	if err != nil {
		t.Fatal(err)
	}
	_, span := tr.TracerProvider().Tracer("t").Start(context.Background(), "op")
	if span.SpanContext().IsValid() {
		t.Fatal("disabled tracing produced a recording span")
	}
	if err := tr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSetupTracingInstallsProvider(t *testing.T) {
	for _, endpoint := range []string{"127.0.0.1:1", "http://127.0.0.1:1"} {
		cfg := config.Telemetry{OTLPEndpoint: endpoint, ServiceName: "rubicon", TraceSampleRatio: 1}
		tr, err := SetupTracing(context.Background(), cfg, Resource{GatewayID: "gw-1", Version: "dev"})
		if err != nil {
			t.Fatal(err)
		}
		if otel.GetTracerProvider() != tr.TracerProvider() {
			t.Fatal("provider not installed globally")
		}
		_, span := otel.Tracer("t").Start(context.Background(), "op")
		if !span.SpanContext().IsSampled() {
			t.Fatal("span not sampled at ratio 1")
		}
		span.End()
		// Nothing listens on port 1: shutdown must still return within
		// its deadline rather than hang the gateway's exit.
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_ = tr.Shutdown(ctx)
		cancel()
	}
	if _, err := SetupTracing(context.Background(), config.Telemetry{OTLPEndpoint: "x:1"}, Resource{}); err == nil {
		t.Fatal("accepted an empty service name")
	}
}

func TestTraceHandlerAddsIDs(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(config.Telemetry{LogLevel: slog.LevelInfo, LogFormat: config.LogJSON}, &buf).With("component", "test")

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	ctx, span := tp.Tracer("t").Start(context.Background(), "txn")
	log.InfoContext(ctx, "inside", "n", 1)
	span.End()
	log.Info("outside")
	log.DebugContext(ctx, "filtered")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines: %q", lines)
	}
	var in, out map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &in); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &out); err != nil {
		t.Fatal(err)
	}
	sc := span.SpanContext()
	if in[LogTraceID] != sc.TraceID().String() || in[LogSpanID] != sc.SpanID().String() || in["component"] != "test" {
		t.Fatalf("record inside span: %v", in)
	}
	if _, ok := out[LogTraceID]; ok {
		t.Fatalf("record outside span has a trace id: %v", out)
	}
	if TraceID(ctx) != sc.TraceID().String() || TraceID(context.Background()) != "" {
		t.Fatal("TraceID")
	}
}

func TestTraceHandlerGroupsAndText(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(config.Telemetry{LogLevel: slog.LevelDebug, LogFormat: config.LogText}, &buf).WithGroup("g")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3},
		SpanID:     trace.SpanID{4, 5, 6},
		TraceFlags: trace.FlagsSampled,
	})
	log.DebugContext(trace.ContextWithSpanContext(context.Background(), sc), "msg", "k", "v")
	if s := buf.String(); !strings.Contains(s, "g.trace_id=0102030") || !strings.Contains(s, "g.k=v") {
		t.Fatalf("text record %q", s)
	}
}
