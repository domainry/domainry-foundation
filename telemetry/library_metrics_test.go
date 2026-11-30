package telemetry

import (
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestLibraryMetricsAreBoundedAndProcessOwned(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { _ = provider.Shutdown(t.Context()); otel.SetTracerProvider(previous) })

	metrics := NewLibraryMetrics(2)
	ctx, finish := metrics.Start(t.Context(), LibraryTools, "invoke")
	if ctx == nil {
		t.Fatal("library operation did not return a context")
	}
	finish(LibraryOutcomeSuccess)
	finish(LibraryOutcomeError)
	_, finish = metrics.Start(t.Context(), LibraryConnectors, "call")
	finish(LibraryOutcomeUnavailable)
	_, finish = metrics.Start(t.Context(), "tenant-owned", "dynamic.provider/key")
	finish("arbitrary")
	output := metrics.OpenMetrics()
	for _, required := range []string{
		`domainry_library_operation_in_flight{library="tools",operation="invoke"} 0`,
		`domainry_library_operation_duration_seconds_count{library="tools",operation="invoke",outcome="success"} 1`,
		`domainry_library_operation_duration_seconds_count{library="connectors",operation="call",outcome="unavailable"} 1`,
		`domainry_library_telemetry_dropped_series_total 1`,
	} {
		if !strings.Contains(output, required) {
			t.Fatalf("metrics missing %q:\n%s", required, output)
		}
	}
	for _, forbidden := range []string{"tenant-owned", "dynamic.provider/key", "arbitrary"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("unbounded label %q leaked into metrics", forbidden)
		}
	}
	ended := recorder.Ended()
	if len(ended) != 3 {
		t.Fatalf("library spans=%d, want one per bounded operation", len(ended))
	}
	attributes := traceAttributeMap(ended[0])
	if attributes["domainry.library"] != "tools" || attributes["domainry.operation.key"] != "library.tools.invoke" || attributes["domainry.operation.kind"] != "library" || attributes["domainry.span.kind"] != "library" {
		t.Fatalf("library classification=%#v", attributes)
	}
}
