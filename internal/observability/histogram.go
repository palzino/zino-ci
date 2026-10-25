package observability

import (
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// DurationSecondsBuckets matches zinohub and zinodex: second-scale bounds so
// unit-"s" histograms are not quantized into OTel's default ms-scale buckets.
//
// This was deliberately absent until otelpgx v0.11.1 started emitting
// db.client.operation.duration in seconds: until then every unit-"s"
// instrument here passed its own boundaries and otelhttp supplied its own, so
// a view would have been dead configuration. It is not dead any more — without
// it the DB histogram falls back to the SDK defaults (le 0…10000) and its p95
// sticks near 4.75s, the same bug fixed in Zinohub dbdf16f.
var DurationSecondsBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75,
	1, 2.5, 5, 7.5, 10, 25, 50, 100, 250, 500,
}

// DurationSecondsBucketsOption sets second-scale explicit buckets on a histogram.
func DurationSecondsBucketsOption() metric.HistogramOption {
	return metric.WithExplicitBucketBoundaries(DurationSecondsBuckets...)
}

// DurationSecondsView forces second-scale buckets for every histogram with unit "s",
// including instrumentation this package does not configure per-instrument.
func DurationSecondsView() sdkmetric.View {
	return sdkmetric.NewView(
		sdkmetric.Instrument{
			Kind: sdkmetric.InstrumentKindHistogram,
			Unit: "s",
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: DurationSecondsBuckets,
			},
		},
	)
}
