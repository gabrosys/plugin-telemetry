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

## The window

Each run of a query on a database reads the half-open window `[lower, upper)`:

| Bound | Value |
|---|---|
| `upper` | The server's `now()` in the run's transaction |
| `lower`, after a successful run | That run's `upper` minus `tolerance` |
| `lower`, on the first run | `upper` minus `interval` minus `tolerance` |

A first run is the first run of the query on that database after the sidecar starts, after its definition changes, or after the plan drops and adds it again, for example when a switchover moves a primary-only query to the promoted instance. The window state lives in the sidecar's memory only, because the sidecar writes neither PGDATA nor Kubernetes. Cost: rows written while no sidecar runs the query are lost when the gap is longer than `interval` + `tolerance`. A restart of the sidecar container, a Pod restart and a switchover each open such a gap.

A failed, timed-out, skipped or refused run leaves `lower` where it was, so the next run covers the missed window as well. A plan rebuild that keeps the query's definition keeps its window state, as it keeps the snapshot entry of an unchanged metric query ([configuration.md](configuration.md#hot-reload)).

The tolerance exists because a row can become visible after a run has read its window. A row stamped with its transaction's start time and committed later, clock skew between the host that wrote the row and this instance, and replication lag on a replica all have that effect. The right value is the longest of those delays for the table, so the field has no default.

## Duplicates

Consecutive windows overlap by `tolerance`, so a row in the overlap is read twice. For each query and database the sidecar keeps the hashes of the rows it read whose event time falls in `[upper − tolerance, upper)` of the last successful run, and skips a row whose hash it holds. A row's hash covers every column name and value. Two rows with the same values in every column therefore count as one event. The set holds at most `maxRowsPerRun` hashes, because it holds only rows of one run. All sets together hold at most `maxOverlapHashes`; a run that would pass it keeps no hashes for its overlap, so those rows can be sent again by the next run, and counts them in `cnpg_otel_event_overlap_unkept_total`. A hash is 64 bits from Go's `hash/maphash`, seeded per process, so a run of `maxRowsPerRun` rows against a full set of 10000 hashes drops a distinct row as a duplicate with a chance of about 5 in 10^12 (10^8 pairs over 2^64). The sets are lost with the window state, so a first run can send again the rows that the previous process sent in its last overlap.

## Bounds

| Limit | Default | Range | Effect |
|---|---|---|---|
| `maxRowsPerRun` | 10000 | 1 to 100000 | A run that reads more rows cancels its statement, sends the rows read so far, and counts the run as `capped` |
| `maxBytesPerRun` | 1 MiB | 64 KiB to 16 MiB | The same, on the sum of the record sizes |
| `maxRecordBytes` | 64 KiB | 1 KiB to `maxBytesPerRun` | A record with a larger body size, or a record larger than `maxBytesPerRun`, is dropped and counted as `too_large` |
| `maxQueuedBytes` | 4 MiB | 64 KiB to 64 MiB | A run whose records don't fit in the queue is dropped whole and counted as `queue_full` |
| `maxOverlapHashes` | 50000 | 0 to 1000000 | The hashes all overlap sets hold together ([Duplicates](#duplicates)) |

A record's body size is the length of its body's JSON encoding, and `maxRecordBytes` limits it. A record's size is its body size, plus a fixed cost per record and per value (each map entry and list element, nested included), plus the bytes Go's allocator adds when it rounds up each text and bytes value and each nested map key. The size covers the memory the record holds in the sidecar; `maxBytesPerRun`, `maxQueuedBytes` and `cnpg_otel_event_queue_bytes` count it. `maxQueuedBytes` and `cnpg_otel_event_queue_bytes` also count the queue's unused slots. A capped run still advances `lower` to its `upper`. Cost: a window over a cap, for example after a long outage, loses its rows past the cap, in the order the query returned them. A capped run that kept `lower` would read the same window, and hit the same cap, on every run.

A run buffers its records and puts them in the queue only once it has ended without error: its statement read every row and its transaction committed, or the run was capped, which cancels its statement and aborts its read-only transaction. A run that fails halfway sends nothing and leaves its window for the next run. Events hold at most `maxQueuedBytes`, plus twice `maxBytesPerRun` for each run in flight (its records and, while it queues them, their copies), plus the `maxOverlapHashes` hashes. At most `maxConnections` runs are in flight.

A row is dropped and counted when it can't become a record:

| Reason | When |
|---|---|
| `outside_window` | Its event time is NULL or outside `[lower, upper)` |
| `conversion` | A value can't be converted, or a text value isn't valid UTF-8 |
| `duplicate` | Its hash is in the overlap set |
| `too_large` | Its body size is larger than `maxRecordBytes`, or its size is larger than `maxBytesPerRun` |

A result with two columns of the same name fails the run with outcome `error`, because a body can hold each key once.

## The record

| Record field | Value |
|---|---|
| Event name | The query's `name`, else its key |
| Timestamp | The value of `timestampColumn` |
| Observed timestamp | The time the run started |
| Severity | Unset |
| Body | A map with one entry per result column, keyed by the column name, the `timestampColumn` included |
| Attributes | `db.namespace`: the database the run read |
| Resource and scope | Those of the metrics ([engine.md](engine.md#export)) |

The body keeps each value's type:

| PostgreSQL value | Body value |
|---|---|
| NULL | Empty value |
| `bool` | Boolean |
| `int2`, `int4`, `int8`, `oid` | Integer |
| `float4`, `float8` | Double |
| `numeric` | String, so no digit is lost |
| `text`, `varchar`, `name`, `char`, `uuid`, `inet`, `cidr`, `interval` and every other type | String, in PostgreSQL's text form |
| `timestamptz` | String, RFC 3339 in UTC |
| `timestamp`, `date` | String, in PostgreSQL's text form, because neither has an offset |
| `json`, `jsonb` | Map, list or scalar, as parsed. A number that is an integer and fits 64 bits is an integer, any other number a double |
| `bytea` | Bytes |
| One-dimensional arrays | List of the element values. Arrays of more dimensions are strings, in PostgreSQL's text form |

## Export

- An export loop sends the queue every `spec.events.exportInterval` (default 10 s, at least 1 s). The tick has a random start offset, as the metrics loop has.
- A request carries at most `maxRecordsPerRequest` records (default 1000, 1 to 10000) and stays under the request size caps of [engine.md](engine.md#export).
- The exporter uses the `TelemetryExporter`'s protocol, TLS, headers and compression. The endpoint is the base URL with `/v1/logs` over `http/protobuf`. The per-attempt timeout is the exporter's, and at most half of `exportInterval`. Retries follow the metrics exporter's rules within one `exportInterval`.
- Records leave the queue only once the collector has accepted them. A transient failure leaves them at the head of the queue for the next tick. A permanent error drops the request's records and counts them. Rejected records of a partial success are counted and never retried.
- At shutdown the loop makes one last export, bounded by the per-attempt timeout. Records still queued after it are lost.
- A record can reach the collector twice: when a first run re-reads the previous process's overlap, and when a retry resends a request the collector had accepted before its response was lost.

## Configuration

| Source | Key |
|---|---|
| `TelemetryExporter` | `spec.events.querySets`, `spec.events.exportInterval`, `spec.events.maxRecordsPerRequest`, `spec.events.limits` |
| `envFrom` | `OTEL_EXPORTER_OTLP_LOGS_*` wins over the generic `OTEL_EXPORTER_OTLP_*` key for the events exporter, under the rules of [configuration.md](configuration.md#otel_-keys-from-envfrom). `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` is used as is. `OTEL_EXPORTER_OTLP_METRICS_*` keys don't apply to events |
| Settings file (`--config`) | An `events` block: `sources`, files that each hold an `EventQuerySet`'s `spec.queries`; `endpoint`, the full logs URL; `exportInterval`, `maxRecordsPerRequest` and `limits` |

Event query sets load, reload and report their outcomes like `MetricQuerySet` objects: a virtual source named `eventqueryset/<name>`, the outcomes `ok`, `missing`, `invalid` and `denied`, and the last good version kept ([configuration.md](configuration.md#sources)). The identity controller grants the sidecar get, list and watch on each listed set by name, as it does for query sets. The Pod patch doesn't change, so adding, editing or removing event queries rolls no instance. The `validate`, `print-config` and `test` commands ([configuration.md](configuration.md#inspection-commands)) cover event queries; `test` runs each one once, as a first run, and prints its records.

## Self-metrics

| Metric | Attributes | Meaning |
|---|---|---|
| `cnpg_otel_event_runs_total` | query, database, outcome | Runs, with the outcomes of metric query runs |
| `cnpg_otel_event_last_success_timestamp_seconds` | query, database | Time of the last successful run |
| `cnpg_otel_event_records_total` | query, database | Records put in the queue |
| `cnpg_otel_event_records_dropped_total` | query, database, reason | Rows and records dropped: the row reasons above, `queue_full`, and `export` for records an export dropped. A capped run shows as outcome `capped` of the runs, because its statement is cancelled before the rows past the cap are counted |
| `cnpg_otel_event_queue_bytes` | | Bytes in the queue |
| `cnpg_otel_event_overlap_unkept_total` | query, database | Overlap rows whose hash wasn't kept because the sets were full |
| `otel.sdk.exporter.log.exported` | `error.type` when failed | Records the collector accepted or rejected, after the `otel.sdk.exporter.*` conventions |
| `cnpg_otel_last_event_export_success_timestamp_seconds` | | Heartbeat: the last export with at least one accepted record |

Every attribute value comes from configuration, so the series count is bounded. The series of a query stop when it leaves the plan.
