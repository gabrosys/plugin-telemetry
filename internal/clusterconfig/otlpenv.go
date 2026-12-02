package clusterconfig

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gabrosys/plugin-telemetry/api/v1alpha1"
	"github.com/gabrosys/plugin-telemetry/internal/settings"
)

const (
	envPrefix        = "OTEL_EXPORTER_OTLP_"
	envMetricsPrefix = "OTEL_EXPORTER_OTLP_METRICS_"
	envLogsPrefix    = "OTEL_EXPORTER_OTLP_LOGS_"
	envServiceName   = "OTEL_SERVICE_NAME"
	envResourceAttrs = "OTEL_RESOURCE_ATTRIBUTES"

	metricsPath = "v1/metrics"
	logsPath    = "v1/logs"
)

// otlpEnv reads the OTEL_EXPORTER_OTLP_* keys of the envFrom ConfigMap and Secret for one signal.
// Values are never put in messages: a Secret may hold them.
type otlpEnv struct {
	configMap  map[string]string
	secret     map[string]string
	secretName string
	prefix     string // the signal's keys, such as OTEL_EXPORTER_OTLP_METRICS_
	path       string // appended to a base URL over http/protobuf
}

// forLogs returns the reader of the events exporter's keys.
func (o otlpEnv) forLogs() otlpEnv {
	o.prefix, o.path = envLogsPrefix, logsPath
	return o
}

// complete sets on x what spec and then the signal's envFrom keys give, completes the endpoint and
// defaults the timeout to the lower of 10s and half of x.Interval.
func (o otlpEnv) complete(x *settings.Exporter, spec v1alpha1.OTLPExporter) (warnings []string, errs []error) {
	applyExporter(x, spec)
	warnings, errs = o.apply(x, spec)
	errs = append(errs, o.unsupported()...)
	warnings = append(warnings, o.ignored()...)
	if spec.Headers == nil {
		x.HeadersFile = o.headersFile()
	}
	if x.Protocol == settings.ProtocolHTTP && spec.Endpoint != "" {
		x.Endpoint = signalURL(spec.Endpoint, o.path)
	}
	if x.Timeout == 0 {
		x.Timeout = settings.DefaultExporterTimeout(x.Interval)
	}
	return warnings, errs
}

type envValue struct {
	value string
	key   string
}

// get returns the value of one key: the Secret over the ConfigMap, an empty value being unset.
func (o otlpEnv) get(key string) (envValue, bool) {
	if v := strings.TrimSpace(o.secret[key]); v != "" {
		return envValue{value: v, key: key}, true
	}
	if v := strings.TrimSpace(o.configMap[key]); v != "" {
		return envValue{value: v, key: key}, true
	}
	return envValue{}, false
}

// signal returns the value of the signal's key <name>, else OTEL_EXPORTER_OTLP_<name>.
func (o otlpEnv) signal(name string) (envValue, bool) {
	if v, ok := o.get(o.prefix + name); ok {
		return v, true
	}
	return o.get(envPrefix + name)
}

// unsupported returns an error for each key the sidecar cannot honour, naming the key.
func (o otlpEnv) unsupported() []error {
	var errs []error
	for _, name := range []string{"CERTIFICATE", "CLIENT_KEY", "CLIENT_CERTIFICATE"} {
		for _, key := range []string{envPrefix + name, o.prefix + name} {
			if _, ok := o.get(key); ok {
				errs = append(errs, fmt.Errorf("%s: not supported, set spec.exporter.tls instead", key))
			}
		}
	}
	for _, key := range []string{envPrefix + "HEADERS", o.prefix + "HEADERS"} {
		if v := strings.TrimSpace(o.configMap[key]); v != "" {
			errs = append(errs, fmt.Errorf("%s: headers are credentials and must be in the Secret, not the ConfigMap", key))
		}
	}
	if v, ok := o.get(envMetricsPrefix + "TEMPORALITY_PREFERENCE"); ok && !strings.EqualFold(v.value, "cumulative") {
		errs = append(errs, fmt.Errorf("%s: only cumulative is supported", v.key))
	}
	if v, ok := o.get(envMetricsPrefix + "DEFAULT_HISTOGRAM_AGGREGATION"); ok && !strings.EqualFold(v.value, "explicit_bucket_histogram") {
		errs = append(errs, fmt.Errorf("%s: only explicit_bucket_histogram is supported", v.key))
	}
	return errs
}

// ignored returns a warning for each key that is read but has no effect.
func (o otlpEnv) ignored() []string {
	var out []string
	for _, key := range []string{envPrefix + "INSECURE", o.prefix + "INSECURE"} {
		if _, ok := o.get(key); ok {
			out = append(out, key+": ignored, the endpoint scheme selects TLS")
		}
	}
	if _, ok := o.get(envServiceName); ok {
		out = append(out, envServiceName+": ignored, service.name is the Cluster name")
	}
	return out
}

// apply sets the protocol, compression, timeout and endpoint that spec leaves unset, from the OTEL_* keys.
func (o otlpEnv) apply(e *settings.Exporter, spec v1alpha1.OTLPExporter) (warnings []string, errs []error) {
	if spec.Protocol == "" {
		if v, ok := o.signal("PROTOCOL"); ok {
			switch p := strings.ToLower(v.value); p {
			case settings.ProtocolHTTP, settings.ProtocolGRPC:
				e.Protocol = p
			case "http/json":
				errs = append(errs, fmt.Errorf("%s: this protocol is not supported", v.key))
			default:
				warnings = append(warnings, v.key+": unknown protocol, ignored")
			}
		}
	}

	if spec.Compression == "" {
		if v, ok := o.signal("COMPRESSION"); ok {
			switch c := strings.ToLower(v.value); c {
			case "gzip", "none":
				e.Compression = c
			default:
				warnings = append(warnings, v.key+": unknown compression, ignored")
			}
		}
	}

	if spec.Timeout == nil {
		if v, ok := o.signal("TIMEOUT"); ok {
			ms, err := strconv.ParseInt(v.value, 10, 64)
			switch {
			case err != nil || ms <= 0 || ms > math.MaxInt64/int64(time.Millisecond):
				warnings = append(warnings, v.key+": not a positive number of milliseconds, ignored")
			default:
				timeout := time.Duration(ms) * time.Millisecond
				if err := settings.CheckExporterTimeout(timeout, e.Interval); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", v.key, err))
				} else {
					e.Timeout = timeout
				}
			}
		}
	}

	if spec.Endpoint == "" {
		endpoint, err := o.endpoint(e.Protocol)
		if err != nil {
			errs = append(errs, err)
		} else if endpoint != "" {
			e.Endpoint = endpoint
		}
	}

	return warnings, errs
}

// endpoint resolves the signal's ENDPOINT key, used as is, else OTEL_EXPORTER_OTLP_ENDPOINT, which gets
// the signal path for http/protobuf (OpenTelemetry specification v1.62.0, protocol/exporter.md).
func (o otlpEnv) endpoint(protocol string) (string, error) {
	if v, ok := o.get(o.prefix + "ENDPOINT"); ok {
		if err := settings.CheckEndpoint(v.value); err != nil {
			return "", fmt.Errorf("%s: %w", v.key, err)
		}
		return v.value, nil
	}
	if v, ok := o.get(envPrefix + "ENDPOINT"); ok {
		if err := settings.CheckEndpoint(v.value); err != nil {
			return "", fmt.Errorf("%s: %w", v.key, err)
		}
		if protocol == settings.ProtocolHTTP {
			return signalURL(v.value, o.path), nil
		}
		return v.value, nil
	}
	return "", nil
}

// headersFile names the Secret key holding the headers: the signal's HEADERS key over the generic one.
func (o otlpEnv) headersFile() string {
	for _, key := range []string{o.prefix + "HEADERS", envPrefix + "HEADERS"} {
		if strings.TrimSpace(o.secret[key]) != "" {
			return SecretFile(o.secretName, key)
		}
	}
	return ""
}

// SignalURL appends the metrics path to a base URL, ensuring a trailing slash first.
func SignalURL(base string) string { return signalURL(base, metricsPath) }

func signalURL(base, path string) string {
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + path
}
