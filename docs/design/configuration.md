# Configuration loading and hot reload

## Sources

Sources load in the order CNPG core uses, with later duplicate keys overwriting earlier ones:

1. The built-in query `collector`, which produces `cnpg_collector_lo_pages` (`internal/builtin/queries.go:74-84`). It reaches the engine as `Options.Queries`, the source `builtin` ([Sources](https://github.com/gabrosys/pgotlp/blob/main/docs/design/configuration.md#sources)). CNPG loads it as a query too, so a source that defines `collector` replaces it, as in CNPG.
2. ConfigMaps in `spec.monitoring.customQueriesConfigMap` order. CNPG's default set is already first in that list.
3. Secrets in `spec.monitoring.customQueriesSecret` order.
4. `MetricQuerySet` objects, in `metrics.querySets` order.

Rules:

- `metrics.useClusterMonitoring: false` skips sources 2 and 3.
- `EventQuerySet` objects are a separate list with their own keys, loaded in `spec.events.querySets` order ([events.md](events.md#configuration)). No CNPG source produces an event query.
- A missing object or key logs a warning and is skipped, as in core.
- A duplicate key logs a warning and increments a self-metric.
- The other five built-in queries, behind the WAL and synchronous replica built-ins ([engine.md](engine.md#built-in-cnpg_collector_-metrics)), are keyed `builtin/collector_pg_wal`, `builtin/collector_pg_wal_archive_status`, `builtin/collector_pg_stat_wal`, `builtin/collector_pg_stat_wal_17` and `builtin/collector_sync_replicas` (`internal/builtin/queries.go:5-15`). CNPG computes those metrics in Go code that no ConfigMap key can override, so a user query keyed `collector_pg_wal`, say, runs beside the built-in and both export, as in CNPG. A source that uses a `builtin/` key on purpose replaces that built-in, with the warning and the count of any other duplicate key.

## Virtual sources

The engine reads through `engine.Config`: a settings file given with `--config`, or, in the Pod, the in-memory Kubernetes source. In the Pod the sidecar runs without `--config` and reads every source through its own watches (`internal/kubesource`), as a virtual file:

- `configmap/<name>/<key>` and `secret/<name>/<key>`: one key of a ConfigMap or Secret;
- `metricqueryset/<name>`: the object's `spec.queries`, re-encoded as JSON, so both kinds of source go through one parser;
- `eventqueryset/<name>`: an `EventQuerySet`'s `spec.queries`, re-encoded as JSON;
- `builtin`: the built-in queries;
- the settings themselves are named `kubernetes`.

These names appear in logs, `print-config` and the `source` self-metric attribute. Cost: a rename breaks anything keyed on them. With `--config`, sources are file paths.

With `--config`, the settings file is pgotlp's ([The settings file](https://github.com/gabrosys/pgotlp/blob/main/docs/design/configuration.md#the-settings-file)): strict YAML, one document, unknown keys rejected, relative paths resolved against the file's directory. Its `exporter.endpoint` is the full signal URL, as in the OTel declarative configuration; only the `TelemetryExporter`'s base URL gets `/v1/metrics`. The engine watches the directories of the settings, query, headers and TLS files, so a rename or a Kubernetes `..data` swap counts as a change. It re-reads the list every 5 s, retries a failed watch at that pace, and logs each failure once when it starts and once when it recovers (pgotlp `sources/watch.go:17-35`). The file sets `metricPrefix: cnpg_`, `postgres.host` and `postgres.user` itself; nothing defaults them. The resource takes `service.name` and `service.namespace` from `CLUSTER_NAME` and `NAMESPACE` and has no other attributes. An unset or empty `CLUSTER_NAME` stops `instance --config` at startup with `environment variable CLUSTER_NAME: must not be empty` (`internal/cli/instance.go:102-110`).

Outcomes of one source:

| Outcome | When | Effect |
|---|---|---|
| `ok` | It parses | Becomes its last good version |
| `missing` | The object or the key doesn't exist | Warning, skipped |
| `invalid` | It doesn't parse, or its watch hasn't synced yet | Keeps its last good version, also one from before it went missing; a source that never loaded is skipped |
| `denied` | The watch got a 403, because the Role doesn't grant the object yet | Keeps its last good version, like `invalid` |

`pgotlp_config_loads_total` counts `ok`, `denied`, and `error` for the other outcomes. The Kubernetes source marks Secret-backed sources sensitive (`internal/kubesource/source.go:549`). A parse error of a Secret-backed source gives the line numbers and quotes none of its content, in every output. When a query from a Secret fails with a PostgreSQL error, its `query failed` log line gives the error as `PostgreSQL error, SQLSTATE <code>`, next to the query, the database and the outcome, and never PostgreSQL's message, because the message can quote parts of the SQL. Other queries keep the message. Cost: less detail when debugging a broken Secret.

## Parsing and validation

- Parsing follows CNPG's semantics ([engine.md](engine.md#field-semantics)) with a non-strict YAML decoder, so unknown keys are ignored as core ignores them.
- `metric_mapping` is the mapping, the key CNPG's code reads. CNPG's code never reads `metrics_mapping`, the spelling its documentation uses, so the sidecar ignores it too.
- Query validation has two tiers:
  - Hard errors are definitions core itself cannot run, such as YAML that doesn't parse. They reject that source, which keeps its last good version; the other sources' changes still apply.
  - Warnings are what core tolerates, such as an unknown usage, which leaves that column unmapped. A column-count mismatch is a run error with outcome `error`, logged at error level ([engine.md](engine.md#field-semantics)). A source that loads in core must load here.
- A query that reads a cluster-wide view, such as a shared catalog, and targets several databases gets a load-time warning, because every database returns the same rows (pgotlp `queries/clusterwide.go`). The list includes `pg_stat_lock` and `pg_stat_recovery`, which PostgreSQL 19 adds.
- The CRDs reject what one object shows; `clusterconfig.Build` validates again across objects, and the CRDs set no defaults. Cost: a rule the CRD misses shows only as `invalid` in the status.
- A duration field must be written in Go's duration syntax, which a CEL pattern checks, and its bounds are checked with CEL's `duration()`. A value in that syntax that overflows Go's `time.Duration`, such as `999999999999h`, passes the pattern, which can't detect an overflow, and fails the conversion. The API server still rejects it, with `type conversion error from 'string' to 'google.protobuf.Duration'` in place of the field's own message.
- The settings validation requires every interval to be 1 s or more, the query timeout to be between 100 ms and 1073741823 ms, the lock timeout to be above 0 and at most 2147483647 ms, and every limit to be 1 or more. The query timeout bound keeps the idle-in-transaction timeout, twice the query timeout, within PostgreSQL's integer milliseconds. The exporter endpoint must be an http or https URL with a host and no user info, query or fragment, and messages redact it. TLS options with an `http://` endpoint are rejected. All violations are reported together ([Settings](https://github.com/gabrosys/pgotlp/blob/main/docs/design/configuration.md#settings)).
- Status messages and sidecar logs name the `TelemetryExporter` fields (`spec.metrics.limits.maxConnections`), not the settings file's paths; with `--config` the messages keep the file's paths.

## `OTEL_*` keys from `envFrom`

The `TelemetryExporter`'s `envFrom` ConfigMap and Secret may hold the standard `OTEL_EXPORTER_OTLP_*` and `OTEL_RESOURCE_ATTRIBUTES` keys, read through the API (`internal/clusterconfig/otlpenv.go`).

- Explicit `TelemetryExporter` fields win. Otherwise an `OTEL_EXPORTER_OTLP_METRICS_*` key wins over its generic `OTEL_EXPORTER_OTLP_*` form wherever each is set, and for the same key the Secret wins over the ConfigMap. An empty value counts as unset (`internal/clusterconfig/otlpenv.go:65-82`).
- Rejected, with the key named: the file-path keys (`CERTIFICATE`, `CLIENT_KEY`, `CLIENT_CERTIFICATE`; TLS goes in `spec.exporter.tls`), the `http/json` protocol, a temporality other than cumulative, a default histogram aggregation other than explicit buckets, and headers in the ConfigMap, since headers are credentials.
- Also rejected: a `_TIMEOUT` above half the export interval.
- Ignored with a warning: `_INSECURE`, because the endpoint scheme selects TLS, `OTEL_SERVICE_NAME`, because `service.name` is the Cluster name, an unknown `_PROTOCOL` or `_COMPRESSION` value, and a `_TIMEOUT` that isn't a positive number of milliseconds. Other keys are ignored silently.
- `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` is used as is. `OTEL_EXPORTER_OTLP_ENDPOINT`, like `exporter.endpoint`, gets `/v1/metrics` over http/protobuf (`internal/clusterconfig/otlpenv.go:123-196`).
- A missing `envFrom` ConfigMap or Secret logs a warning, like a missing query source, and counts as empty.
- The events exporter reads the same keys with `OTEL_EXPORTER_OTLP_LOGS_*` in place of `OTEL_EXPORTER_OTLP_METRICS_*`, and its generic endpoint gets `/v1/logs` ([events.md](events.md#configuration)).
- Values are never put in messages, since a Secret may hold them.

Cost: an env file the Go SDK accepts may be rejected here.

## Hot reload

- The sidecar watches its Cluster, its `TelemetryExporter` and every object `clusterconfig.References` lists, each with its own informer and a `metadata.name` field selector. It recomputes that set after every Cluster or exporter event, starts the new watches and stops the others. Two exceptions: the objects of the last settings that built stay watched until settings naming others build or there is no configuration, and every watch stays while the Cluster or the exporter is denied or doesn't decode (`internal/kubesource/source.go:303-321,584-587`).
- The settings come from the Cluster, its plugin parameters, the exporter, the `envFrom` data and the password Secret's username. The engine digests the JSON of the settings the source built, so only the fields the settings hold count, and Cluster status updates and unrelated annotations never reach it (`internal/kubesource/source.go:551-591`). The reload digest also covers the content of every source and of the exporter's files, headers and TLS ([Hot reload](https://github.com/gabrosys/pgotlp/blob/main/docs/design/configuration.md#hot-reload)). Cost: an event that changes nothing still costs one digest.
- A configuration that isn't ready, because a watch hasn't synced or was denied, is logged once per reason at info level, and each Build warning once at warning level. Neither is an error (`internal/kubesource/source.go:579-584`).
- While the Cluster isn't known yet, the plugin isn't enabled for it, its `auth` is invalid or the exporter is missing, there is nothing to run: the engine stops its export loop, its queries and its pool, logs each new reason once, and keeps watching.
- It rebuilds the plan, with a new configuration generation, when the settings or the content of a query source change, and when the facts of [pgotlp's planning](https://github.com/gabrosys/pgotlp/blob/main/docs/design/engine.md#planning) change. Cluster status updates, which can arrive every second, change neither, so they trigger no rebuild. A change to the exporter's files alone rebuilds only the exporter and keeps the generation. A rebuild keeps the next due time of every job whose interval and definition are unchanged, and the snapshot entry of every job whose definition is unchanged ([Hot reload](https://github.com/gabrosys/pgotlp/blob/main/docs/design/configuration.md#hot-reload)).
- Change events coalesce. The reload runs 1 s after the first event of a burst, so a steady stream of events can't postpone it. A rebuild validates and swaps the plan atomically. Snapshot entries of queries whose definition didn't change are kept across the swap, so their series never vanish. CNPG's own instance manager rebuilds its query collector on every Cluster change (CNPG v1.30.3 `internal/management/controller/instance_controller.go:1075-1155`), and scrapes in between have no query metrics. On kind, during bursts of Cluster changes, CNPG's endpoint has also served a short body without its query families while `cnpg_collector_up` stays 1 and `cnpg_collector_last_collection_error` stays 0.
- A change to the exporter settings, or to the content of its TLS or headers files, builds a new exporter and a new export loop, and the old loop shuts its exporter down. A change to the connection settings, the limits or the planning cycle swaps the connection pool. A change to the resource attributes ends the engine's run and starts a new one with the new resource ([engine.md](engine.md#resource)).
- When a new ConfigMap name appears in the Cluster, the sidecar's watch may get a 403 until the plugin has updated the Role, which the identity controller does on the change itself. The source is `denied` meanwhile, and the informer retries with backoff. A query set added to the exporter is granted by the identity controller without a Cluster reconcile.

## Inspection commands

The `instance` command has four subcommands for checking a configuration by hand (`internal/cli/instance.go:161-166`):

- `validate` checks the settings and the query sources without connecting, and reports a missing source as a warning;
- `test` runs every planned query once and prints the series. It runs each job through pgotlp's executor, the one the engine uses, in a read-only transaction under the guard and the caps of the settings;
- `print-config` prints the effective settings, the sources and the plan, with the skip reason per query and database. It shows no header value, password or key material, only their virtual file names, but the settings it prints can hold values read from the `envFrom` Secret and the password Secret's username ([docs/security.md](../security.md#values-that-other-outputs-show));
- `preflight` checks access by hand and prints a JSON report: the process UID, whether the Pod's default token is visible, the sidecar token's user name and whether it can read its Cluster, and a PostgreSQL login that runs `pg_ls_waldir()` and `pg_ls_archive_statusdir()` in the engine's read-only transaction at the default limits and refuses a superuser role. The connection comes from its flags, not from the Cluster or the exporter. They default to peer mode (`/controller/run`, `cnpg_metrics_exporter`, database `postgres`). In password mode the password comes from `--password-secret` (key `password`, read with the sidecar token) or `$PGPASSWORD` (`internal/cli/instance.go:229-275`, `internal/preflight`).

Without `--config`, `validate`, `test` and `print-config` read a snapshot of the Kubernetes source through the sidecar token. Cost: they wait for the token and the watched objects, up to 15 s (`internal/cli/instance.go:40-41`).
