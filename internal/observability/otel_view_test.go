package observability

import (
	"context"
	"slices"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Guards the wiring, not the constant: deleting WithView from newMeterProvider
// leaves every unit-"s" histogram on OTel's default ms-scale buckets, and the
// DB histogram that arrived with otelpgx v0.11.1 would report ~4.75s p95 for
// sub-second queries. This is the regression the live alert caught.
func TestMeterProviderAppliesDurationSecondsView(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := newMeterProvider(resource.Default(), reader)

	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() { otel.SetMeterProvider(prev) })

	meter := otel.Meter("observability-test")
	histogram, err := meter.Float64Histogram("test.duration", metric.WithUnit("s"))
	if err != nil {
		t.Fatalf("create histogram: %v", err)
	}
	histogram.Record(context.Background(), 1.5)

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatalf("collect: %v", err)
	}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || len(hist.DataPoints) == 0 {
				continue
			}
			if !slices.Equal(hist.DataPoints[0].Bounds, DurationSecondsBuckets) {
				t.Fatalf("bounds = %v, want DurationSecondsBuckets (%d bounds); DurationSecondsView not applied?",
					hist.DataPoints[0].Bounds, len(DurationSecondsBuckets))
			}
			return
		}
	}
	t.Fatal("unit-s histogram not found in collected metrics")
}
