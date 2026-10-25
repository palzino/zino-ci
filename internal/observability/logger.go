// Copied from zinohub/internal/observability @ dbdf16fcdbc31f2db4dc1c2be735a1706bd70aba. Port changes upstream and copy; do not edit in place.
package observability

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

var loggerProvider *sdklog.LoggerProvider

type teeHandler struct {
	handlers []slog.Handler
}

func (t *teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range t.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (t *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range t.handlers {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		next[i] = h.WithAttrs(attrs)
	}
	return &teeHandler{handlers: next}
}

func (t *teeHandler) WithGroup(name string) slog.Handler {
	next := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		next[i] = h.WithGroup(name)
	}
	return &teeHandler{handlers: next}
}

type minLevelHandler struct {
	handler  slog.Handler
	minLevel slog.Level
}

func (h *minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.minLevel && h.handler.Enabled(ctx, level)
}

func (h *minLevelHandler) Handle(ctx context.Context, r slog.Record) error {
	return h.handler.Handle(ctx, r)
}

func (h *minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &minLevelHandler{handler: h.handler.WithAttrs(attrs), minLevel: h.minLevel}
}

func (h *minLevelHandler) WithGroup(name string) slog.Handler {
	return &minLevelHandler{handler: h.handler.WithGroup(name), minLevel: h.minLevel}
}

// InitLogger tees slog to stderr and, when a collector is set, OTel logs.
func InitLogger(serviceName, serviceVersion, environment, collectorEndpoint string) (*slog.Logger, error) {
	textHandler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level:     slog.LevelInfo,
		AddSource: true,
	})
	base := slog.New(textHandler).With(
		"service", serviceName,
		"version", serviceVersion,
		"environment", environment,
	)
	if collectorEndpoint == "" {
		log.Printf("ERROR: OTLP log export disabled: no collector endpoint set (set OTEL_EXPORTER_OTLP_ENDPOINT); logs are stderr-only")
		return base, nil
	}

	ctx := context.Background()

	res, err := newResource(ctx, serviceName, serviceVersion, environment)
	if err != nil {
		return nil, fmt.Errorf("create resource: %w", err)
	}

	logExporter, err := otlploghttp.New(ctx,
		otlploghttp.WithEndpoint(collectorEndpoint),
		otlploghttp.WithInsecure(),
		otlploghttp.WithURLPath("/v1/logs"),
	)
	if err != nil {
		return nil, fmt.Errorf("create log exporter: %w", err)
	}

	loggerProvider = sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter,
			sdklog.WithExportInterval(5*time.Second),
			sdklog.WithExportMaxBatchSize(512),
		)),
	)

	otelHandler := &minLevelHandler{
		handler: otelslog.NewHandler(serviceName,
			otelslog.WithLoggerProvider(loggerProvider),
			otelslog.WithSource(true),
		),
		minLevel: slog.LevelDebug,
	}

	logger := slog.New(&teeHandler{handlers: []slog.Handler{otelHandler, textHandler}})
	logger = logger.With(
		"service", serviceName,
		"version", serviceVersion,
		"environment", environment,
	)

	log.Printf("otel logger initialized service=%s version=%s env=%s", serviceName, serviceVersion, environment)
	return logger, nil
}

func ShutdownLogger(ctx context.Context) error {
	if loggerProvider != nil {
		if err := loggerProvider.Shutdown(ctx); err != nil {
			return fmt.Errorf("shutdown logger provider: %w", err)
		}
	}
	log.Println("logger shutdown complete")
	return nil
}
