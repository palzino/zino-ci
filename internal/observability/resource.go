// Copied from zinohub/internal/observability @ dbdf16fcdbc31f2db4dc1c2be735a1706bd70aba. Port changes upstream and copy; do not edit in place.
package observability

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.31.0"
)

func newResource(ctx context.Context, serviceName, serviceVersion, environment string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion(serviceVersion),
		semconv.ServiceInstanceID(serviceInstanceID()),
		semconv.DeploymentEnvironmentName(environment),
	}

	if namespace := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAMESPACE")); namespace != "" {
		attrs = append(attrs, semconv.ServiceNamespace(namespace))
	}

	res, err := resource.New(
		ctx,
		resource.WithFromEnv(),
		resource.WithAttributes(attrs...),
	)
	if err != nil {
		if errors.Is(err, resource.ErrPartialResource) || errors.Is(err, resource.ErrSchemaURLConflict) {
			log.Printf("OpenTelemetry resource warning: %v", err)
			return res, nil
		}
		return nil, fmt.Errorf("build resource: %w", err)
	}

	return res, nil
}

func serviceInstanceID() string {
	if instanceID := strings.TrimSpace(os.Getenv("OTEL_SERVICE_INSTANCE_ID")); instanceID != "" {
		return instanceID
	}

	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unknown-host"
	}

	return fmt.Sprintf("%s-%d", hostname, os.Getpid())
}
