# Events

An event query reads the rows that appeared in a time window since its previous run and sends each row as an OpenTelemetry event: an OTLP log record with an event name. It runs in the same sidecar, through the same connection pool and the same collector connection settings as the metric queries.

Events are a feature of this plugin only. CNPG's monitoring ConfigMaps have no event format, so event queries live in their own custom resource, `EventQuerySet`, and a CNPG query source never produces an event.

## Defining event queries

A `TelemetryExporter` lists the `EventQuerySet` objects it uses in `spec.events.querySets`, at most 16, in its own namespace. Each set maps a query key to a definition, at most 128 per set. Keys follow the `MetricQuerySet` rule (`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`). When a key appears in two sets, the later set wins, with the warning and the duplicate-key count of [configuration.md](configuration.md#sources). Event keys and metric keys are separate namespaces.

| Field | Required | Behaviour |
|---|---|---|
| `query` | yes | SQL that must use `$1` as the window's lower bound and `$2` as its upper bound, both `timestamptz`. It runs in the engine's read-only transaction, with the sidecar's limits ([architecture.md](architecture.md#postgresql)) |
| `timestampColumn` | yes | The result column that holds each row's event time. It must be `timestamptz` |
| `interval` | yes | How often the query runs. At least 1 s |
| `tolerance` | yes | How far back each run re-reads before the previous run's upper bound. At least 0 and at most 1 h |
| `instances` | no | `primary` (the default) or `all` |
| `predicate_query`, `runonserver`, `target_databases` | no | As for a metric query ([engine.md](engine.md#field-semantics)) |
| `name` | no | Replaces the query key as the event name |

`instances` defaults to `primary` because a query on a replicated table returns the same rows on every instance, and every instance would send each event. `all` suits per-instance views such as `pg_stat_activity`. This departs from the metric queries, where CNPG's `primary` field defaults to false.

The CRD rejects a missing required field, an empty `query` or `timestampColumn`, and an out-of-range duration. The CRD can't check that the SQL uses both parameters. A query that doesn't fails each run, because the sidecar always binds two arguments.

## Runs, windows and records

The engine runs event queries ([pgotlp events.md](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md)): the half-open window `[lower, upper)` of each run, the `tolerance` overlap and its duplicate check by row hash ([The window](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#the-window), [Duplicates](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#duplicates)), the record a row becomes, with the body types ([The record](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#the-record)), and the queue and its export loop ([Export](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#export)). The window state lives in the sidecar's memory only, because the sidecar writes neither PGDATA nor Kubernetes. A first run follows a sidecar start, a change of the definition, or a plan that drops and adds the query again, for example when a switchover moves a primary-only query to the promoted instance.

Records carry the resource and the scope of the metrics ([engine.md](engine.md#resource)), and the attribute `db.namespace` with the database the run read. The events exporter uses the `TelemetryExporter`'s protocol, TLS, headers and compression, and its endpoint is the base URL with `/v1/logs` over `http/protobuf`. pgotlp's LoggerProvider also merges the keys of `OTEL_RESOURCE_ATTRIBUTES` that the resource lacks; the sidecar clears every `OTEL_*` variable before the engine starts, so none is left to merge.

## Bounds

| Limit | Default | Range | Effect |
|---|---|---|---|
| `maxRowsPerRun` | 10000 | 1 to 100000 | A run that reads more rows cancels its statement, sends the rows read so far, and counts the run as `capped` |
| `maxBytesPerRun` | 1 MiB | 64 KiB to 16 MiB | The same, on the sum of the record sizes |
| `maxRecordBytes` | 64 KiB | 1 KiB to `maxBytesPerRun` | A record with a larger body size, or a record larger than `maxBytesPerRun`, is dropped and counted as `too_large` |
| `maxQueuedBytes` | 4 MiB | 64 KiB to 64 MiB | A run whose records don't fit in the queue is dropped whole and counted as `queue_full` |
| `maxOverlapHashes` | 50000 | 0 to 1000000 | The hashes all overlap sets hold together ([Duplicates](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#duplicates)) |

Record sizes, the queue and the drop reasons are pgotlp's ([Bounds](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#bounds)).

## Configuration

| Source | Key |
|---|---|
| `TelemetryExporter` | `spec.events.querySets`, `spec.events.exportInterval`, `spec.events.maxRecordsPerRequest`, `spec.events.limits` |
| `envFrom` | `OTEL_EXPORTER_OTLP_LOGS_*` wins over the generic `OTEL_EXPORTER_OTLP_*` key for the events exporter, under the rules of [configuration.md](configuration.md#otel_-keys-from-envfrom). `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` is used as is. `OTEL_EXPORTER_OTLP_METRICS_*` keys don't apply to events |
| Settings file (`--config`) | An `events` block: `sources`, files that each hold an `EventQuerySet`'s `spec.queries`; `endpoint`, the full logs URL; `exportInterval`, `maxRecordsPerRequest` and `limits` |

Event query sets load, reload and report their outcomes like `MetricQuerySet` objects: a virtual source named `eventqueryset/<name>`, the outcomes `ok`, `missing`, `invalid` and `denied`, and the last good version kept ([configuration.md](configuration.md#sources)). The identity controller grants the sidecar get, list and watch on each listed set by name, as it does for query sets. The Pod patch doesn't change, so adding, editing or removing event queries rolls no instance. The `validate`, `print-config` and `test` commands ([configuration.md](configuration.md#inspection-commands)) cover event queries; `test` runs each one once, as a first run, and prints its records.

## Self-metrics

The engine counts event runs, records, drops, queued bytes and exports under `pgotlp_event_*`, `pgotlp_last_event_export_success_timestamp_seconds` and `otel.sdk.exporter.log.exported` ([Self-metrics](https://github.com/gabrosys/pgotlp/blob/main/docs/design/events.md#self-metrics), [self-metrics.md](../self-metrics.md)).
