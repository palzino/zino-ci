package observability

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var (
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
)

const (
	TracerAPI    = "zino-ci/api"
	TracerDeploy = "zino-ci/deploy"
	TracerDB     = "zino-ci/db"
	MeterName    = "zino-ci"
)

func InitOTel(serviceName, serviceVersion, environment, collectorEndpoint string, sampleRate float64) error {
	ctx := context.Background()
	collectorEndpoint = resolveCollectorEndpoint(collectorEndpoint)

	res, err := newResource(ctx, serviceName, serviceVersion, environment)
	if err != nil {
		return fmt.Errorf("create resource: %w", err)
	}

	if err := setupTraceProvider(ctx, res, collectorEndpoint, sampleRate); err != nil {
		return fmt.Errorf("setup trace provider: %w", err)
	}
	if err := setupMeterProvider(ctx, res, collectorEndpoint); err != nil {
		return fmt.Errorf("setup meter provider: %w", err)
	}

	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	log.Printf("otel initialized service=%s version=%s env=%s collector=%s", serviceName, serviceVersion, environment, collectorEndpoint)
	return nil
}

func setupTraceProvider(ctx context.Context, res *resource.Resource, endpoint string, sampleRate float64) error {
	traceExporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpoint(endpoint),
		otlptracehttp.WithInsecure(),
		otlptracehttp.WithURLPath("/v1/traces"),
	)
	if err != nil {
		return fmt.Errorf("create trace exporter: %w", err)
	}

	tracerProvider = sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(traceExporter,
			sdktrace.WithBatchTimeout(5*time.Second),
			sdktrace.WithMaxExportBatchSize(512),
		),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(sampleRate))),
	)
	otel.SetTracerProvider(tracerProvider)
	return nil
}

func setupMeterProvider(ctx context.Context, res *resource.Resource, endpoint string) error {
	metricExporter, err := otlpmetrichttp.New(ctx,
		otlpmetrichttp.WithEndpoint(endpoint),
		otlpmetrichttp.WithInsecure(),
		otlpmetrichttp.WithURLPath("/v1/metrics"),
	)
	if err != nil {
		return fmt.Errorf("create metric exporter: %w", err)
	}

	meterProvider = sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter,
			sdkmetric.WithInterval(15*time.Second),
		)),
	)
	otel.SetMeterProvider(meterProvider)
	return nil
}

func ShutdownOTel(ctx context.Context) error {
	var errs []error
	if tracerProvider != nil {
		if err := tracerProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown tracer provider: %w", err))
		}
	}
	if meterProvider != nil {
		if err := meterProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown meter provider: %w", err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("otel shutdown errors: %v", errs)
	}
	return nil
}

// resolveCollectorEndpoint prefers OTEL_EXPORTER_OTLP_ENDPOINT when set.
func resolveCollectorEndpoint(configured string) string {
	if ep := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); ep != "" {
		return normalizeOTLPEndpoint(ep)
	}
	return configured
}

func normalizeOTLPEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}

	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}

	return strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
}
