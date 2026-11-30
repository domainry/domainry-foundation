package telemetry

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const defaultLibraryMetricSeries = 256

var libraryDurationBuckets = [...]float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

const (
	LibraryFoundation = "foundation"
	LibraryConnectors = "connectors"
	LibraryTools      = "tools"
	LibraryORM        = "orm"

	LibraryOutcomeSuccess     = "success"
	LibraryOutcomeInvalid     = "invalid"
	LibraryOutcomeDenied      = "denied"
	LibraryOutcomeConflict    = "conflict"
	LibraryOutcomeRateLimited = "rate_limited"
	LibraryOutcomeUnavailable = "unavailable"
	LibraryOutcomeTimeout     = "timeout"
	LibraryOutcomeUncertain   = "uncertain"
	LibraryOutcomeError       = "error"
)

type libraryMetricSeries struct {
	Library, Operation, Outcome string
	Count                       uint64
	Sum                         float64
	Buckets                     []uint64
}

// LibraryMetrics is one process-owned, bounded collector shared by embedded
// libraries. It is exported only through the host process metrics endpoint;
// libraries never open listeners or appear as standalone Monitoring targets.
type LibraryMetrics struct {
	mu            sync.RWMutex
	maxSeries     int
	series        map[string]libraryMetricSeries
	inFlight      map[string]int64
	droppedSeries uint64
}

func NewLibraryMetrics(maxSeries int) *LibraryMetrics {
	if maxSeries < 1 {
		maxSeries = defaultLibraryMetricSeries
	}
	return &LibraryMetrics{maxSeries: maxSeries, series: map[string]libraryMetricSeries{}, inFlight: map[string]int64{}}
}

var defaultLibraryMetrics = NewLibraryMetrics(defaultLibraryMetricSeries)

// StartLibraryOperation starts one bounded internal span and metric timer.
// library and operation must be code-owned constants, never tenant, resource,
// provider, tool, table, URL, or payload identities.
func StartLibraryOperation(ctx context.Context, library, operation string) (context.Context, func(string)) {
	return defaultLibraryMetrics.Start(ctx, library, operation)
}

func (metrics *LibraryMetrics) Start(ctx context.Context, library, operation string) (context.Context, func(string)) {
	if ctx == nil {
		ctx = context.Background()
	}
	library, operation = boundedLibrary(library), boundedLibraryOperation(operation)
	key := library + "\x00" + operation
	metrics.mu.Lock()
	metrics.inFlight[key]++
	metrics.mu.Unlock()
	ctx, span := otel.Tracer("github.com/domainry/domainry-foundation/telemetry/library").Start(
		ctx,
		"library."+operation,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("domainry.library", library),
			attribute.String("domainry.operation.key", "library."+library+"."+operation),
			attribute.String("domainry.operation.kind", "library"),
			attribute.String("domainry.span.kind", "library"),
		),
	)
	started := time.Now()
	var once sync.Once
	return ctx, func(outcome string) {
		once.Do(func() {
			outcome = boundedLibraryOutcome(outcome)
			duration := time.Since(started)
			metrics.finish(library, operation, outcome, duration)
			span.SetAttributes(attribute.String("domainry.outcome", outcome))
			if outcome != LibraryOutcomeSuccess {
				span.SetStatus(codes.Error, outcome)
			}
			span.End()
		})
	}
}

func (metrics *LibraryMetrics) finish(library, operation, outcome string, duration time.Duration) {
	if metrics == nil {
		return
	}
	operationKey := library + "\x00" + operation
	seriesKey := operationKey + "\x00" + outcome
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if metrics.inFlight[operationKey] > 0 {
		metrics.inFlight[operationKey]--
	}
	series, found := metrics.series[seriesKey]
	if !found && len(metrics.series) >= metrics.maxSeries {
		metrics.droppedSeries++
		return
	}
	if !found {
		series = libraryMetricSeries{Library: library, Operation: operation, Outcome: outcome, Buckets: make([]uint64, len(libraryDurationBuckets))}
	}
	series.Count++
	seconds := duration.Seconds()
	series.Sum += seconds
	for index, bound := range libraryDurationBuckets {
		if seconds <= bound {
			series.Buckets[index]++
		}
	}
	metrics.series[seriesKey] = series
}

// LibraryOpenMetrics returns the process aggregate. It intentionally omits an
// EOF marker because the host endpoint owns response framing.
func LibraryOpenMetrics(context.Context) string { return defaultLibraryMetrics.OpenMetrics() }

func (metrics *LibraryMetrics) OpenMetrics() string {
	if metrics == nil {
		return ""
	}
	metrics.mu.RLock()
	series := make([]libraryMetricSeries, 0, len(metrics.series))
	for _, value := range metrics.series {
		value.Buckets = append([]uint64(nil), value.Buckets...)
		series = append(series, value)
	}
	inFlight := make(map[string]int64, len(metrics.inFlight))
	for key, value := range metrics.inFlight {
		inFlight[key] = value
	}
	dropped := metrics.droppedSeries
	metrics.mu.RUnlock()
	sort.Slice(series, func(i, j int) bool {
		if series[i].Library != series[j].Library {
			return series[i].Library < series[j].Library
		}
		if series[i].Operation != series[j].Operation {
			return series[i].Operation < series[j].Operation
		}
		return series[i].Outcome < series[j].Outcome
	})
	keys := make([]string, 0, len(inFlight))
	for key := range inFlight {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var output strings.Builder
	output.WriteString("# HELP domainry_library_operation_in_flight Current process-local library operations by bounded library and operation.\n# TYPE domainry_library_operation_in_flight gauge\n")
	for _, key := range keys {
		library, operation, _ := strings.Cut(key, "\x00")
		fmt.Fprintf(&output, "domainry_library_operation_in_flight{library=%q,operation=%q} %d\n", library, operation, inFlight[key])
	}
	output.WriteString("# HELP domainry_library_operation_duration_seconds Embedded library operation duration by bounded outcome.\n# TYPE domainry_library_operation_duration_seconds histogram\n")
	for _, value := range series {
		labels := fmt.Sprintf("library=%q,operation=%q,outcome=%q", value.Library, value.Operation, value.Outcome)
		for index, bound := range libraryDurationBuckets {
			fmt.Fprintf(&output, "domainry_library_operation_duration_seconds_bucket{%s,le=%q} %d\n", labels, strconv.FormatFloat(bound, 'f', -1, 64), value.Buckets[index])
		}
		fmt.Fprintf(&output, "domainry_library_operation_duration_seconds_bucket{%s,le=\"+Inf\"} %d\n", labels, value.Count)
		fmt.Fprintf(&output, "domainry_library_operation_duration_seconds_sum{%s} %.9f\n", labels, value.Sum)
		fmt.Fprintf(&output, "domainry_library_operation_duration_seconds_count{%s} %d\n", labels, value.Count)
	}
	output.WriteString("# HELP domainry_library_telemetry_dropped_series_total Library metric series dropped after the process cardinality budget was exhausted.\n# TYPE domainry_library_telemetry_dropped_series_total counter\n")
	fmt.Fprintf(&output, "domainry_library_telemetry_dropped_series_total %d\n", dropped)
	return output.String()
}

func boundedLibrary(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case LibraryFoundation, LibraryConnectors, LibraryTools, LibraryORM:
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return "unknown"
	}
}

func boundedLibraryOperation(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || len(value) > 64 {
		return "other"
	}
	for _, current := range value {
		if current >= 'a' && current <= 'z' || current >= '0' && current <= '9' || current == '_' {
			continue
		}
		return "other"
	}
	return value
}

func boundedLibraryOutcome(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case LibraryOutcomeSuccess, LibraryOutcomeInvalid, LibraryOutcomeDenied, LibraryOutcomeConflict, LibraryOutcomeRateLimited,
		LibraryOutcomeUnavailable, LibraryOutcomeTimeout, LibraryOutcomeUncertain, LibraryOutcomeError:
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return LibraryOutcomeError
	}
}
