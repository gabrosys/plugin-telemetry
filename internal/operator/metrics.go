package operator

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"time"

	"github.com/cloudnative-pg/machinery/pkg/log"
	"github.com/gabrosys/pgotlp/export"
	"github.com/gabrosys/pgotlp/selfmetrics"
	"github.com/gabrosys/pgotlp/settings"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gabrosys/plugin-telemetry/internal/clusterconfig"
	"github.com/gabrosys/plugin-telemetry/internal/metadata"
	"github.com/gabrosys/plugin-telemetry/internal/pluginmetrics"
	"github.com/gabrosys/plugin-telemetry/internal/sidecar"
	"github.com/gabrosys/plugin-telemetry/internal/version"
)

// Values of the service and operation attributes of the hook metrics.
const (
	serviceLifecycle = "lifecycle"
	serviceOperator  = "operator"

	operationCreate    = "create"
	operationEvaluate  = "evaluate"
	operationSetStatus = "set_status"
)

// Outcomes of SetStatusInCluster, as recorded, and of identity reconciles, as recorded or logged.
const (
	outcomeNoop     = "noop"
	outcomeStatus   = "status"
	outcomeOK       = "ok"
	outcomeApplied  = "applied"
	outcomeRemoved  = "removed"
	outcomeError    = "error"
	outcomeInTheWay = "in the way"
)

const pluginServiceName = "plugin-telemetry"

// scopeName is the instrumentation scope of the plugin's metrics.
const scopeName = "github.com/gabrosys/plugin-telemetry"

var errNoFiles = errors.New("the plugin's metrics exporter reads no files")

// PluginMetrics holds the plugin's self-metrics. A nil *PluginMetrics records nothing.
type PluginMetrics struct {
	reader *sdkmetric.ManualReader
	mp     *sdkmetric.MeterProvider
	// stats holds the export metrics the export loop records.
	stats *selfmetrics.Stats
	// The instruments are set once by NewPluginMetrics.
	hookCalls  metric.Int64Counter
	duration   metric.Float64Histogram
	reconciles metric.Int64Counter
	// initErr is the instrument setup failure Run returns.
	initErr error
}

// NewPluginMetrics returns the plugin's self-metrics and export metrics with their instruments
// registered on a MeterProvider that only Run reads.
func NewPluginMetrics() *PluginMetrics {
	m := &PluginMetrics{reader: sdkmetric.NewManualReader(), stats: selfmetrics.NewStats()}
	single := sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: []float64{}}}
	m.mp = selfmetrics.NewMeterProvider(m.reader, sdkmetric.NewView(sdkmetric.Instrument{Name: pluginmetrics.HookDuration}, single))
	meter := m.mp.Meter(scopeName, metric.WithInstrumentationVersion(version.Version))
	m.initErr = m.register(meter)
	if err := selfmetrics.RegisterExport(meter, m.stats); err != nil {
		m.initErr = errors.Join(m.initErr, fmt.Errorf("register export metrics: %w", err))
	}

	return m
}

// register creates the three plugin instruments on meter, with the unit and description of their
// catalogue entries.
func (m *PluginMetrics) register(meter metric.Meter) error {
	defs := map[string]selfmetrics.Metric{}
	for _, def := range pluginmetrics.Catalogue() {
		defs[def.Name] = def
	}
	var errs []error
	counter := func(name string) metric.Int64Counter {
		c, err := meter.Int64Counter(name, metric.WithUnit(defs[name].Unit), metric.WithDescription(defs[name].Description))
		if err != nil {
			errs = append(errs, fmt.Errorf("create counter %s: %w", name, err))
		}
		return c
	}
	m.hookCalls = counter(pluginmetrics.HookCalls)
	m.reconciles = counter(pluginmetrics.IdentityReconciles)
	h, err := meter.Float64Histogram(pluginmetrics.HookDuration, metric.WithUnit(defs[pluginmetrics.HookDuration].Unit),
		metric.WithDescription(defs[pluginmetrics.HookDuration].Description))
	if err != nil {
		errs = append(errs, fmt.Errorf("create histogram %s: %w", pluginmetrics.HookDuration, err))
	}
	m.duration = h

	return errors.Join(errs...)
}

// Hook records one hook call and its duration. A nil receiver records nothing.
func (m *PluginMetrics) Hook(ctx context.Context, service, operation, outcome string, d time.Duration) {
	if m == nil || m.initErr != nil {
		return
	}
	m.hookCalls.Add(ctx, 1, metric.WithAttributes(
		attribute.String("service", service),
		attribute.String("operation", operation),
		attribute.String("outcome", outcome)))
	m.duration.Record(ctx, d.Seconds(), metric.WithAttributes(
		attribute.String("service", service), attribute.String("operation", operation)))
}

// IdentityReconcile records one identity controller reconcile: outcome ok when err is nil, else
// outcome error with the reason of err. A nil receiver records nothing.
func (m *PluginMetrics) IdentityReconcile(ctx context.Context, err error) {
	if m == nil || m.initErr != nil {
		return
	}
	if err == nil {
		m.reconciles.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcomeOK)))

		return
	}
	m.reconciles.Add(ctx, 1, metric.WithAttributes(
		attribute.String("outcome", outcomeError), attribute.String("reason", failureReason(err))))
}

// reasonUnknown is the reason of an error with no known cause.
const reasonUnknown = "Unknown"

// apiReasons are the status reasons metav1 defines, but Unknown; they bound the reason attribute.
var apiReasons = map[metav1.StatusReason]struct{}{
	metav1.StatusReasonUnauthorized:          {},
	metav1.StatusReasonForbidden:             {},
	metav1.StatusReasonNotFound:              {},
	metav1.StatusReasonAlreadyExists:         {},
	metav1.StatusReasonConflict:              {},
	metav1.StatusReasonGone:                  {},
	metav1.StatusReasonInvalid:               {},
	metav1.StatusReasonServerTimeout:         {},
	metav1.StatusReasonStoreReadError:        {},
	metav1.StatusReasonTimeout:               {},
	metav1.StatusReasonTooManyRequests:       {},
	metav1.StatusReasonBadRequest:            {},
	metav1.StatusReasonMethodNotAllowed:      {},
	metav1.StatusReasonNotAcceptable:         {},
	metav1.StatusReasonRequestEntityTooLarge: {},
	metav1.StatusReasonUnsupportedMediaType:  {},
	metav1.StatusReasonInternalError:         {},
	metav1.StatusReasonExpired:               {},
	metav1.StatusReasonServiceUnavailable:    {},
}

// failureReason names why err failed: the API status reason when the API defines it, Timeout for a
// deadline, else Unknown. A server-supplied reason outside the API's list is Unknown.
func failureReason(err error) string {
	if reason := apierrors.ReasonForError(err); reason != metav1.StatusReasonUnknown {
		if _, ok := apiReasons[reason]; ok {
			return string(reason)
		}

		return reasonUnknown
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return string(metav1.StatusReasonTimeout)
	}

	return reasonUnknown
}

// Run exports the metrics over OTLP with s until ctx ends. The resource is service.name
// plugin-telemetry, service.namespace and k8s.namespace.name from POD_NAMESPACE, k8s.pod.name from
// POD_NAME and service.instance.id <namespace>.<pod>.plugin-telemetry.
func (m *PluginMetrics) Run(ctx context.Context, s settings.Exporter) error {
	if m.initErr != nil {
		return m.initErr
	}
	exp, err := export.NewExporter(ctx, s, func(string) ([]byte, error) { return nil, errNoFiles })
	if err != nil {
		return fmt.Errorf("create metrics exporter: %w", err)
	}

	rnd := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())) //nolint:gosec // jitter, not security
	instance, err := sidecar.Instance(os.Getenv, os.Hostname)
	if err != nil {
		log.FromContext(ctx).Info("naming the instance unknown", "error", err.Error())
	}
	loop := export.NewLoop(m.reader, pluginResource(os.Getenv, instance), rnd, m.stats, exp, s.Interval, s.MaxPointsPerRequest)

	runErr := loop.Run(ctx)
	if err := m.mp.Shutdown(context.WithoutCancel(ctx)); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("shut down meter provider: %w", err))
	}
	if runErr != nil {
		return fmt.Errorf("run metrics export: %w", runErr)
	}

	return nil
}

// pluginResource builds the resource of the plugin's metrics from the downward-API env and the instance name.
func pluginResource(getenv func(string) string, instance string) *resource.Resource {
	namespace, pod := getenv("POD_NAMESPACE"), getenv("POD_NAME")

	attrs := []attribute.KeyValue{
		semconv.ServiceName(pluginServiceName),
		semconv.ServiceNamespace(namespace),
		semconv.ServiceInstanceID(namespace + "." + instance + "." + pluginServiceName),
	}
	if namespace != "" {
		attrs = append(attrs, semconv.K8SNamespaceName(namespace))
	}
	if pod != "" {
		attrs = append(attrs, semconv.K8SPodName(pod))
	}

	return resource.NewWithAttributes(semconv.SchemaURL, attrs...)
}

// MetricsExporter returns the exporter settings for --metrics-endpoint, a base URL, and
// --metrics-interval. It reports false when the endpoint is empty, and fails with the settings
// message when the result is invalid.
func MetricsExporter(endpoint string, interval time.Duration) (settings.Exporter, bool, error) {
	if endpoint == "" {
		return settings.Exporter{}, false, nil
	}

	// Validate also checks the PostgreSQL settings, which the plugin does not use.
	s := settings.Defaults()
	s.Postgres.Host, s.Postgres.User = metadata.SocketDir, metadata.MetricsExporterRole
	s.Exporter.Endpoint = clusterconfig.SignalURL(endpoint)
	s.Exporter.Interval = interval
	s.Exporter.Timeout = settings.DefaultExporterTimeout(interval)
	if err := s.Validate(); err != nil {
		return settings.Exporter{}, false, fmt.Errorf("invalid metrics export settings: %w", err)
	}

	return s.Exporter, true, nil
}
