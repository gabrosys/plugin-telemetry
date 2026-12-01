# Configuration loading and hot reload

## Sources

Sources load in the order CNPG core uses, with later duplicate keys overwriting earlier ones:

1. The built-in queries (`internal/queries/builtin.go:66-130`): `collector`, which produces `cnpg_collector_lo_pages`, and the five `collector_*` queries behind the WAL and synchronous replica built-ins ([engine.md](engine.md#built-in-cnpg_collector_-metrics)).
2. ConfigMaps in `spec.monitoring.customQueriesConfigMap` order. CNPG's default set is already first in that list.
3. Secrets in `spec.monitoring.customQueriesSecret` order.
4. `MetricQuerySet` objects, in `metrics.querySets` order.

Rules:

- `metrics.useClusterMonitoring: false` skips sources 2 and 3.
- A missing object or key logs a warning and is skipped, as in core.
- A duplicate key logs a warning and increments a self-metric.

## Virtual sources

The engine reads through `engine.Config`: a settings file given with `--config`, or, in the Pod, the in-memory Kubernetes source. In the Pod the sidecar runs without `--config` and reads every source through its own watches (`internal/kubesource`), as a virtual file:

- `configmap/<name>/<key>` and `secret/<name>/<key>`: one key of a ConfigMap or Secret;
- `metricqueryset/<name>`: the object's `spec.queries`, re-encoded as JSON, so both kinds of source go through one parser;
- the settings themselves are named `kubernetes`.

These names appear in logs, `print-config` and the `source` self-metric attribute. Cost: a rename breaks anything keyed on them. With `--config`, sources are file paths.

Outcomes of one source:

| Outcome | When | Effect |
|---|---|---|
| `ok` | It parses | Becomes its last good version |
| `missing` | The object or the key doesn't exist | Warning, skipped |
| `invalid` | It doesn't parse, or its watch hasn't synced yet | Keeps its last good version, also one from before it went missing; a source that never loaded is skipped |
| `denied` | The watch got a 403, because the Role doesn't grant the object yet | Keeps its last good version, like `invalid` |

`cnpg_otel_config_loads_total` counts `ok`, `denied`, and `error` for the other outcomes. A parse error of a Secret-backed source gives the line numbers and quotes none of its content, in every output. Cost: less detail when debugging a broken Secret.

## Parsing and validation

- Parsing follows CNPG's semantics ([engine.md](engine.md#field-semantics)) with a non-strict YAML decoder, so unknown keys are ignored as core ignores them.
- Both `metric_mapping` (what the code reads) and `metrics_mapping` (what the docs say) are accepted.
- Query validation has two tiers:
  - Hard errors are definitions core itself cannot run, such as YAML that doesn't parse. They reject the source, and the previous configuration stays in force.
  - Warnings are what core tolerates, such as an unknown usage or a column-count mismatch at run time. They skip the affected query. A source that loads in core must load here.
- A query that reads a cluster-wide view, such as a shared catalog, and targets several databases gets a load-time warning, because every database returns the same rows (`internal/queries/define.go:168-169`, `internal/queries/clusterwide.go`).
- The CRDs reject what one object shows; `clusterconfig.Build` validates again across objects, and the CRDs set no defaults. Cost: a rule the CRD misses shows only as `invalid` in the status.
- Status messages and sidecar logs name the `TelemetryExporter` fields (`spec.metrics.limits.maxConnections`), not the settings file's paths; with `--config` the messages keep the file's paths.

## `OTEL_*` keys from `envFrom`

The `TelemetryExporter`'s `envFrom` ConfigMap and Secret may hold the standard `OTEL_EXPORTER_OTLP_*` and `OTEL_RESOURCE_ATTRIBUTES` keys, read through the API (`internal/clusterconfig/otlpenv.go`).

- Explicit `TelemetryExporter` fields win, then the Secret, then the ConfigMap. An `OTEL_EXPORTER_OTLP_METRICS_*` key wins over its generic `OTEL_EXPORTER_OTLP_*` form.
- Rejected, with the key named: the file-path keys (`CERTIFICATE`, `CLIENT_KEY`, `CLIENT_CERTIFICATE`; TLS goes in `spec.exporter.tls`), the `http/json` protocol, a temporality other than cumulative, a default histogram aggregation other than explicit buckets, and headers in the ConfigMap, since headers are credentials.
- Ignored with a warning: `_INSECURE`, because the endpoint scheme selects TLS, and `OTEL_SERVICE_NAME`, because `service.name` is the Cluster name.
- Values are never put in messages, since a Secret may hold them.

Cost: an env file the Go SDK accepts may be rejected here.

## Hot reload

- The sidecar watches its Cluster, its `TelemetryExporter` and every object `clusterconfig.References` lists, each with its own informer and a `metadata.name` field selector. It recomputes that set after every Cluster or exporter event, starts the new watches and stops the others.
- The settings come from the Cluster, its plugin parameters, the exporter, the `envFrom` data and the password Secret's username. The engine digests the JSON of the settings the source built, so only the fields the settings hold count, and Cluster status updates and unrelated annotations never reach it (`internal/kubesource/source.go:539-577`). The reload digest also covers the content of every source and of the exporter's files, headers and TLS (`internal/engine/reload.go:56-106`). Cost: an event that changes nothing still costs one digest.
- A configuration that isn't ready, because a watch hasn't synced or was denied, is logged once per reason at info level, and each Build warning once at warning level. Neither is an error (`internal/engine/engine.go:347-373`, `internal/kubesource/source.go:565-570`).
- While the Cluster isn't known yet, the plugin isn't enabled for it, its `auth` is invalid or the exporter is missing, there is nothing to run: the engine stops its export loop, its queries and its pool, logs each new reason once, and keeps watching.
- It rebuilds the plan only when an input that affects queries changes: query sources, the `spec.monitoring` lists, the exporter's query settings, or the facts of [engine.md](engine.md#planning). Cluster status updates, which can arrive every second, do not trigger a rebuild.
- Change events coalesce. The reload runs 1 s after the first event of a burst, so a steady stream of events can't postpone it (`internal/engine/engine.go:42-43,248-261,826-832`). A rebuild validates and swaps the plan atomically. Snapshot entries of queries whose definition didn't change are kept across the swap, so their series never vanish. CNPG's own instance manager rebuilds its query collector on every Cluster change, and scrapes in between have no query metrics. During bursts of Cluster changes CNPG's endpoint has also served a short body without its query families while `cnpg_collector_up` stays 1 and `cnpg_collector_last_collection_error` stays 0.
- A change to the exporter settings, to the content of its TLS or headers files, or to the resource attributes builds a new exporter and a new export loop, and the old loop shuts its exporter down. A change to the connection settings, the limits or the planning cycle swaps the connection pool (`internal/engine/engine.go:375-424,486-499`, `internal/engine/reload.go:98-145`).
- When a new ConfigMap name appears in the Cluster, the sidecar's watch may get a 403 until the plugin has updated the Role, which the identity controller does on the change itself. The source is `denied` meanwhile, and the informer retries with backoff. A query set added to the exporter is granted by the identity controller without a Cluster reconcile.

## Inspection commands

The `instance` command has four subcommands for checking a configuration by hand (`internal/cli/instance.go:135-140,205-206`):

- `validate` checks the settings and the query sources without connecting, and reports a missing source as a warning;
- `test` runs every planned query once and prints the series;
- `print-config` prints the effective settings, the sources and the plan, with the skip reason per query and database, and no Secret value;
- `preflight` checks PostgreSQL and Kubernetes access with the engine's connection settings and prints a JSON report.

Without `--config`, `validate`, `test` and `print-config` read a snapshot of the Kubernetes source through the sidecar token. Cost: they wait for the token and the watched objects, up to 15 s (`internal/cli/instance.go:35-36`).
