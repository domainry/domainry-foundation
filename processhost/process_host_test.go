package processhost

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/domainry/domainry-foundation/logging"
	"github.com/domainry/domainry-foundation/telemetry"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestHostOwnsLoggerTelemetryAndHTTPBoundary(t *testing.T) {
	t.Setenv("LOG_ENCODING", "json")
	host, err := Open(t.Context(), Config{ServiceName: "test-process", ServiceVersion: "test", Telemetry: telemetry.Config{Exporter: telemetry.ExporterDisabled}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	response := httptest.NewRecorder()
	host.Handler("public", mux).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready", nil))
	if response.Code != http.StatusNoContent || response.Header().Get(telemetry.RequestIDHeader) == "" || response.Header().Get("X-Correlation-ID") != "" {
		t.Fatalf("response=%d headers=%v", response.Code, response.Header())
	}
	if err := host.Finish(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := host.Close(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestHostOwnsOneOpsMetricsRoute(t *testing.T) {
	t.Setenv("LOG_ENCODING", "json")
	host, err := Open(t.Context(), Config{ServiceName: "test-process", ServiceVersion: "test", Telemetry: telemetry.Config{Exporter: telemetry.ExporterDisabled}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background(), nil) })
	if err := host.RegisterMetricsProvider(MetricsProviderFunc(func(_ context.Context, writer io.Writer) error {
		_, err := io.WriteString(writer, "# HELP domainry_test_ready test readiness.\n# TYPE domainry_test_ready gauge\ndomainry_test_ready 1\n")
		return err
	})); err != nil {
		t.Fatal(err)
	}
	_, finishLibrary := telemetry.StartLibraryOperation(t.Context(), telemetry.LibraryTools, "invoke")
	finishLibrary(telemetry.LibraryOutcomeSuccess)
	if err := host.RegisterMetricsProvider(MetricsProviderFunc(func(context.Context, io.Writer) error { return nil })); err == nil {
		t.Fatal("duplicate metrics provider accepted")
	}

	for _, test := range []struct {
		listener string
		status   int
	}{
		{listener: "ops", status: http.StatusOK},
		{listener: "management", status: http.StatusOK},
		{listener: "public", status: http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		host.Handler(test.listener, http.NotFoundHandler()).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if response.Code != test.status {
			t.Fatalf("listener=%s status=%d body=%s", test.listener, response.Code, response.Body.String())
		}
		if test.status == http.StatusOK && (response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(response.Body.String(), "domainry_test_ready 1") || !strings.Contains(response.Body.String(), `domainry_library_operation_duration_seconds_count{library="tools",operation="invoke",outcome="success"}`)) {
			t.Fatalf("listener=%s headers=%v body=%q", test.listener, response.Header(), response.Body.String())
		}
	}
}

func TestHostMetricsFailureDoesNotLeakProviderError(t *testing.T) {
	host := &Host{}
	if err := host.RegisterMetricsProvider(MetricsProviderFunc(func(context.Context, io.Writer) error {
		return errors.New("secret database failure")
	})); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	host.Handler("ops", http.NotFoundHandler()).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusServiceUnavailable || response.Body.String() == "" || strings.Contains(response.Body.String(), "secret database failure") {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestFinishPreservesTypedStartupFailureStage(t *testing.T) {
	core, observed := observer.New(zap.ErrorLevel)
	logger := zap.New(core)
	previous := zap.L()
	zap.ReplaceGlobals(logger)
	t.Cleanup(func() { zap.ReplaceGlobals(previous) })

	host := &Host{logger: logger}
	err := host.Finish(t.Context(), nil, FailStartup(context.Canceled, logging.Failure{Stage: "listener_bind", Dependency: "public_listener", Retryable: true}))
	if err == nil {
		t.Fatal("startup error was lost")
	}
	entries := observed.FilterMessage("process_start_failed").All()
	if len(entries) != 1 {
		t.Fatalf("entries=%v", entries)
	}
	fields := entries[0].ContextMap()
	if fields["failure_stage"] != "listener_bind" || fields["dependency"] != "public_listener" || fields["retryable"] != true {
		t.Fatalf("fields=%v", fields)
	}
}
