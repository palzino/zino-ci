package observability

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelzap"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	logger         *zap.Logger
	loggerProvider *sdklog.LoggerProvider
	undoStdLog     func()
)

func InitLogger(serviceName, serviceVersion, environment, collectorEndpoint string) (*zap.Logger, error) {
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

	encoderConfig := zap.NewProductionEncoderConfig()
	encoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	encoderConfig.TimeKey = "timestamp"
	encoderConfig.MessageKey = "message"
	encoderConfig.LevelKey = "level"

	consoleCore := zapcore.NewCore(
		zapcore.NewJSONEncoder(encoderConfig),
		zapcore.Lock(os.Stderr),
		zapcore.InfoLevel,
	)
	otelCore := otelzap.NewCore(serviceName, otelzap.WithLoggerProvider(loggerProvider))

	logger = zap.New(zapcore.NewTee(consoleCore, otelCore), zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel)).
		With(
			zap.String("service", serviceName),
			zap.String("version", serviceVersion),
			zap.String("environment", environment),
		)

	undoStdLog = zap.RedirectStdLog(logger)
	logger.Info("otel_logger_initialized")
	return logger, nil
}

func L() *zap.Logger {
	if logger == nil {
		return zap.NewNop()
	}
	return logger
}

func ShutdownLogger(ctx context.Context) error {
	if undoStdLog != nil {
		undoStdLog()
	}
	if logger != nil {
		_ = logger.Sync()
	}
	if loggerProvider != nil {
		if err := loggerProvider.Shutdown(ctx); err != nil {
			return fmt.Errorf("shutdown logger provider: %w", err)
		}
	}
	log.Println("logger shutdown complete")
	return nil
}
