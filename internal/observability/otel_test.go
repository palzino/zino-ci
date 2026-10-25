package observability

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The collector endpoint resolution lives in internal/config; these tests pin
// the observability side of the contract: empty resolves to disabled, never a
// localhost default.
func TestInitOTelWithoutEndpointIsDisabled(t *testing.T) {
	tracerProvider = nil
	meterProvider = nil

	if err := InitOTel("zino-ci-test", "test", "test", "", 1); err != nil {
		t.Fatalf("InitOTel() error = %v", err)
	}
	if tracerProvider != nil || meterProvider != nil {
		t.Fatal("expected no providers when the collector endpoint is empty")
	}
}

func TestInitLoggerWithoutEndpointIsStderrOnly(t *testing.T) {
	loggerProvider = nil

	slogLogger, err := InitLogger("zino-ci-test", "test", "test", "")
	if err != nil {
		t.Fatalf("InitLogger() error = %v", err)
	}
	if loggerProvider != nil {
		t.Fatal("expected no log provider when the collector endpoint is empty")
	}
	if slogLogger == nil {
		t.Fatal("expected a usable stderr-only logger")
	}
}

type captureHandler struct {
	records []slog.Record
	level   slog.Level
}

func (h *captureHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r)
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

// The tee must send Debug to the OTel handler and Info to stderr.
func TestTeeHandlerLevels(t *testing.T) {
	otelSide := &captureHandler{level: slog.LevelDebug}
	stderrSide := &captureHandler{level: slog.LevelInfo}
	handler := &teeHandler{handlers: []slog.Handler{
		&minLevelHandler{handler: otelSide, minLevel: slog.LevelDebug},
		stderrSide,
	}}
	logger := slog.New(handler)

	logger.Debug("debug message")
	logger.Info("info message")

	if len(otelSide.records) != 2 {
		t.Fatalf("expected Debug and Info on the OTel handler, got %d records", len(otelSide.records))
	}
	if len(stderrSide.records) != 1 || stderrSide.records[0].Level != slog.LevelInfo {
		t.Fatalf("expected only Info on the stderr handler, got %d records", len(stderrSide.records))
	}
}

// The instruments still declare their own second-scale boundaries. Since the
// package now also applies DurationSecondsView, this exercises the instrument
// declaration under a provider that has no view, so a regression in either
// half is visible: see TestMeterProviderAppliesDurationSecondsView for the view.
func TestJobDurationBucketsComeFromTheInstrument(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	prevProvider := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(prevProvider) })

	initMetrics()

	const value = 4.75 // would stick at ~4.75s p95 on OTel's default buckets
	jobDuration.Record(context.Background(), value)

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}

	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "zino_ci_job_duration_seconds" {
				continue
			}
			if m.Unit != "s" {
				t.Fatalf("expected unit \"s\", got %q", m.Unit)
			}
			histogram, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("unexpected data type %T", m.Data)
			}
			if len(histogram.DataPoints) != 1 {
				t.Fatalf("expected 1 data point, got %d", len(histogram.DataPoints))
			}
			point := histogram.DataPoints[0]
			if !slices.Equal(point.Bounds, deployDurationBuckets) {
				t.Fatalf("expected instrument-level buckets %v, got %v", deployDurationBuckets, point.Bounds)
			}
			// 4.75 lands in the (2.5, 5] bucket instead of merging into the
			// first default bucket above 0 (5s).
			if point.BucketCounts[2] != 1 {
				t.Fatalf("expected 4.75 in the (2.5, 5] bucket, got counts %v", point.BucketCounts)
			}
			return
		}
	}
	t.Fatal("zino_ci_job_duration_seconds was not collected")
}
