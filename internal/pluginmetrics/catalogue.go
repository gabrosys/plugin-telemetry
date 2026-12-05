// Package pluginmetrics defines the plugin's own self-metrics and the CloudNativePG collection metrics the
// sidecar computes, and renders them with the engine's catalogue.
package pluginmetrics

import (
	_ "embed"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/gabrosys/pgotlp/selfmetrics"
	"go.yaml.in/yaml/v4"
)

// ComponentPlugin is the plugin process; the sidecar's entries use selfmetrics.ComponentEngine.
const ComponentPlugin selfmetrics.Component = "plugin"

// Names of the plugin's instruments and of the collection metrics.
const (
	HookCalls          = "cnpg_otel_plugin_hook_calls_total"
	HookDuration       = "cnpg_otel_plugin_hook_duration_seconds"
	IdentityReconciles = "cnpg_otel_plugin_identity_reconciles_total"

	Collections        = "cnpg_collector_collections_total"
	CollectionErrors   = "cnpg_collector_collection_errors_total"
	LastCollectionErr  = "cnpg_collector_last_collection_error"
	CollectionDuration = "cnpg_collector_collection_duration_seconds"
)

//go:embed catalogue.yaml
var catalogueYAML []byte

var catalogue = sync.OnceValues(func() ([]selfmetrics.Metric, error) {
	var ms []selfmetrics.Metric
	if err := yaml.Unmarshal(catalogueYAML, &ms); err != nil {
		return nil, fmt.Errorf("parse catalogue.yaml: %w", err)
	}
	return ms, nil
})

// Catalogue returns the metrics of the embedded catalogue.yaml; the package tests validate it, so a parse
// failure is a programming error.
func Catalogue() []selfmetrics.Metric {
	ms, err := catalogue()
	if err != nil {
		panic(err)
	}
	return slices.Clone(ms)
}

// Lookup returns the catalogue entry called name.
func Lookup(name string) (selfmetrics.Metric, bool) {
	for _, m := range Catalogue() {
		if m.Name == name {
			return m, true
		}
	}
	return selfmetrics.Metric{}, false
}

type section struct {
	component selfmetrics.Component
	heading   string
	intro     string
}

var sections = []section{
	{selfmetrics.ComponentEngine, "Engine", "Metrics the sidecar in each instance Pod reports about itself. The sidecar also exports the Go runtime metrics of `go.opentelemetry.io/contrib/instrumentation/runtime` (`go.memory.*`, `go.goroutine.count`, `go.processor.limit`, `go.config.gogc`), which this table does not list.\n\nNot produced: CNPG's `cnpg_last_error`, `cnpg_errors_total`, `cnpg_last_update_timestamp` and its cache metrics `cnpg_cache_hits` and `cnpg_cache_miss`, which describe its 30 s query cache; `pgotlp_query_runs_total` and `pgotlp_query_last_success_timestamp_seconds` cover the same ground per query. CNPG's `process_*` metrics have no counterpart. In place of its `go_*` metrics, the sidecar exports its own Go runtime metrics under their OpenTelemetry names (`go.*`). The sidecar's sessions show in `pg_stat_activity` with `application_name` `pgotlp`."},
	{ComponentPlugin, "Plugin", "Metrics the plugin process reports about itself. They are exported only when `operator` gets `--metrics-endpoint`."},
	{selfmetrics.ComponentExport, "Export", "Metrics the sidecar and the plugin each report about their own OTLP exports, under the resource of the process that exports."},
}

// All returns the engine's catalogue followed by this one.
func All() []selfmetrics.Metric {
	return append(selfmetrics.Catalogue(), Catalogue()...)
}

// Render writes ms as Markdown, one section with a table per component.
func Render(w io.Writer, ms []selfmetrics.Metric) error {
	for _, m := range ms {
		if !slices.ContainsFunc(sections, func(sec section) bool { return sec.component == m.Component }) {
			return fmt.Errorf("render catalogue: metric %q has component %q, which has no section", m.Name, m.Component)
		}
	}

	var b strings.Builder
	b.WriteString("# Self-metrics\n")
	for _, sec := range sections {
		var rows []selfmetrics.Metric
		for _, m := range ms {
			if m.Component == sec.component {
				rows = append(rows, m)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n## %s\n\n%s\n\n", sec.heading, sec.intro)
		b.WriteString("| Name | Instrument | Unit | Attributes | Description |\n|---|---|---|---|---|\n")
		for _, m := range rows {
			unit, attrs := "", ""
			if m.Unit != "" {
				unit = "`" + m.Unit + "`"
			}
			if len(m.Attributes) > 0 {
				attrs = "`" + strings.Join(m.Attributes, "`, `") + "`"
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n", m.Name, m.Instrument, unit, attrs, m.Description)
		}
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write catalogue: %w", err)
	}
	return nil
}
