package processhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/domainry/domainry-foundation/telemetry"
)

const maxMetricsResponseBytes = 8 << 20

// MetricsProvider writes one low-cardinality Prometheus text snapshot. A
// process registers exactly one provider; processhost remains the sole owner
// of the listener route and response policy.
type MetricsProvider interface {
	WritePrometheus(context.Context, io.Writer) error
}

type MetricsProviderFunc func(context.Context, io.Writer) error

func (function MetricsProviderFunc) WritePrometheus(ctx context.Context, writer io.Writer) error {
	return function(ctx, writer)
}

// RegisterMetricsProvider registers the process-owned aggregate. Module and
// library metrics must be composed behind this provider instead of opening
// additional listeners or independently registering /metrics routes.
func (host *Host) RegisterMetricsProvider(provider MetricsProvider) error {
	if host == nil {
		return errors.New("process host is required")
	}
	if provider == nil {
		return errors.New("metrics provider is required")
	}
	host.metricsMu.Lock()
	defer host.metricsMu.Unlock()
	if host.metricsProvider != nil {
		return errors.New("metrics provider is already registered")
	}
	host.metricsProvider = provider
	return nil
}

func (host *Host) withMetrics(listenerGroup string, next http.Handler) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	listenerGroup = strings.TrimSpace(listenerGroup)
	if listenerGroup != "ops" && listenerGroup != "management" {
		return next
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/metrics" {
			next.ServeHTTP(writer, request)
			return
		}
		host.metricsMu.RLock()
		provider := host.metricsProvider
		host.metricsMu.RUnlock()
		if provider == nil {
			next.ServeHTTP(writer, request)
			return
		}
		telemetry.RecordHTTPRoute(request, "/metrics")
		buffer := &bytes.Buffer{}
		limited := &limitedWriter{writer: buffer, remaining: maxMetricsResponseBytes}
		if err := provider.WritePrometheus(request.Context(), limited); err != nil {
			telemetry.RecordHTTPStatusError(writer, http.StatusServiceUnavailable, "metrics.collection_failed", err)
			http.Error(writer, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		if _, err := io.WriteString(limited, telemetry.LibraryOpenMetrics(request.Context())); err != nil {
			telemetry.RecordHTTPStatusError(writer, http.StatusServiceUnavailable, "metrics.collection_failed", err)
			http.Error(writer, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(buffer.Bytes())
	})
}

type limitedWriter struct {
	mu        sync.Mutex
	writer    io.Writer
	remaining int
}

func (writer *limitedWriter) Write(payload []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if len(payload) > writer.remaining {
		return 0, fmt.Errorf("metrics response exceeds %d bytes", maxMetricsResponseBytes)
	}
	written, err := writer.writer.Write(payload)
	writer.remaining -= written
	return written, err
}
