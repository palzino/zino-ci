package observability

import "testing"

func TestTraceIDFromTraceparent(t *testing.T) {
	const want = "4bf92f3577b34da6a3ce929d0e0e4736"
	got := TraceIDFromTraceparent("00-" + want + "-00f067aa0ba902b7-01")
	if got != want {
		t.Fatalf("TraceIDFromTraceparent() = %q, want %q", got, want)
	}
	if TraceIDFromTraceparent("") != "" {
		t.Fatal("expected empty trace ID for empty traceparent")
	}
	if TraceIDFromTraceparent("invalid") != "" {
		t.Fatal("expected empty trace ID for invalid traceparent")
	}
}
