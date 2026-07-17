package observability

import "strings"

// TraceIDFromTraceparent extracts the trace ID from a W3C traceparent header value.
func TraceIDFromTraceparent(traceparent string) string {
	parts := strings.Split(strings.TrimSpace(traceparent), "-")
	if len(parts) < 3 || len(parts[1]) != 32 {
		return ""
	}
	return parts[1]
}
