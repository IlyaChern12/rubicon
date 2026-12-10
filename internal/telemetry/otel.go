package telemetry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/IlyaChern12/rubicon/internal/config"
)

// AttrGatewayID is the resource attribute that carries the gateway id, the
// same value as gateway_id in journal events.
const AttrGatewayID = attribute.Key("rubicon.gateway_id")

// Resource describes the process that emits traces.
type Resource struct {
	ServiceName string
	Version     string
	GatewayID   string
}

// Tracing is an installed tracer provider.
type Tracing struct {
	provider trace.TracerProvider
	shutdown func(context.Context) error
}

// TracerProvider returns the provider, a no-op one when tracing is off.
func (t *Tracing) TracerProvider() trace.TracerProvider { return t.provider }

// Shutdown flushes buffered spans and stops the exporter.
func (t *Tracing) Shutdown(ctx context.Context) error {
	if t.shutdown == nil {
		return nil
	}
	return t.shutdown(ctx)
}

// sampler applies the configured ratio to root spans and follows the parent
// decision otherwise, so a trace started by an instrumented client is kept
// or dropped as a whole.
func sampler(ratio float64) sdktrace.Sampler {
	switch {
	case ratio >= 1:
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case ratio <= 0:
		return sdktrace.ParentBased(sdktrace.NeverSample())
	default:
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	}
}

func newResource(r Resource) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{semconv.ServiceName(r.ServiceName)}
	if r.Version != "" {
		attrs = append(attrs, semconv.ServiceVersion(r.Version))
	}
	if r.GatewayID != "" {
		attrs = append(attrs, semconv.ServiceInstanceID(r.GatewayID), AttrGatewayID.String(r.GatewayID))
	}
	res, err := resource.Merge(resource.Default(), resource.NewWithAttributes(semconv.SchemaURL, attrs...))
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}
	return res, nil
}

// exporterOptions accepts "host:port" (plaintext, as on the stand) or a URL
// with http or https scheme.
func exporterOptions(endpoint string) []otlptracegrpc.Option {
	if strings.Contains(endpoint, "://") {
		return []otlptracegrpc.Option{otlptracegrpc.WithEndpointURL(endpoint)}
	}
	return []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(endpoint), otlptracegrpc.WithInsecure()}
}

// SetupTracing builds the tracer provider from the telemetry section of the
// configuration and installs it, with W3C trace context propagation, as the
// global provider the proxies take their tracers from. With an empty
// OTLPEndpoint spans are not recorded at all.
func SetupTracing(ctx context.Context, cfg config.Telemetry, r Resource) (*Tracing, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	if cfg.OTLPEndpoint == "" {
		t := &Tracing{provider: noop.NewTracerProvider()}
		otel.SetTracerProvider(t.provider)
		return t, nil
	}
	if r.ServiceName == "" {
		r.ServiceName = cfg.ServiceName
	}
	if r.ServiceName == "" {
		return nil, errors.New("telemetry: service name is required")
	}
	res, err := newResource(r)
	if err != nil {
		return nil, err
	}
	// The gRPC connection is established lazily, so a collector that is not
	// up yet does not prevent the gateway from starting.
	exp, err := otlptracegrpc.New(ctx, exporterOptions(cfg.OTLPEndpoint)...)
	if err != nil {
		return nil, fmt.Errorf("telemetry: otlp exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler(cfg.TraceSampleRatio)),
		sdktrace.WithBatcher(exp,
			sdktrace.WithBatchTimeout(2*time.Second),
			sdktrace.WithMaxQueueSize(8192)),
	)
	otel.SetTracerProvider(tp)
	return &Tracing{provider: tp, shutdown: tp.Shutdown}, nil
}
