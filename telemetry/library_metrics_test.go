package telemetry

import (
	"strings"
	"testing"
)

func TestLibraryMetricsAreBoundedAndProcessOwned(t *testing.T) {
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
}
