# Metrics engine

## Field semantics

| Field | Behaviour |
|---|---|
| `query` | Runs in its own read-only transaction |
| `predicate_query` | Runs first in the same transaction and must return one boolean. No row, NULL or false skips the query: the run counts as `ok`, and the query exports no series until a run collects again (`internal/executor/executor.go:202-210`) |
| `primary`, `master` | Run only when `pg_is_in_recovery()` is false |
| `runonserver` | Masterminds semver constraint checked against the server version |
| `target_databases` | Defaults to the application database, else `postgres`. Entries containing `[`, `]`, `*` or `?` are globs (`path.Match`) over databases that allow connections, are not templates, and grant CONNECT to the role. Other entries are database names used as given, also when the server has no such database: they count against `maxDatabases`, and their runs fail until it exists (`internal/planner/plan.go:191-216`) |
| `name`, on the query | Replaces the query key in metric names |
| `usage` | `LABEL`, `COUNTER`, `GAUGE`, `HISTOGRAM`, `MAPPEDMETRIC`, `DURATION`, `DISCARD` |
| `name`, on a column | Replaces the column name in metric names |
| `metric_mapping` | Text-to-number table for `MAPPEDMETRIC`. Unmapped text drops the sample. `metrics_mapping`, the spelling CNPG's documentation uses, is ignored, because CNPG's code never reads it |
| `description` | The metric description |
| `cache_seconds` | Minimum collection interval for the query, a departure listed below |
| `pg_version` | Parsed and ignored, as in CNPG, whose parser reads it and whose collector never uses it |

Naming and values, copied from CNPG:

- Metric names are `cnpg_<query key or name>_<column or name>`, with `_milliseconds` appended for `DURATION`.
- Conversions:
  - NULL becomes NaN for `COUNTER` and `GAUGE`;
  - `DURATION` parses Go duration strings and drops NULL and `-1`;
  - booleans become 0 or 1;
  - timestamps become Unix seconds.

  pgx's native types (`int2`, `int4`, `int8`, `float4`, `float8`, `numeric`, `text`, `bool`, `timestamp`, `timestamptz`) are converted explicitly.
- A label that can't be turned into text drops its row.
- `HISTOGRAM` column `x` reads `x` (upper bounds), `x_bucket` (cumulative counts), `x_sum` and `x_count`, pairing bounds and counts as CNPG does.
- A `HISTOGRAM` row whose bounds or counts array is empty exports its count and sum with no buckets, and one with a NULL array drops the sample, both as CNPG does.

Golden files of CNPG's default queries at v1.30.2 and `main` pin the metric names, kinds and labels (`internal/queries/testdata/defaults-*.golden.json`). Table tests ported from CNPG's conversion functions pin the values (`internal/queries/convert_test.go`, `internal/queries/sample_test.go`).

Where the engine departs from CNPG (every other behaviour copies it):

- labels are matched to result columns by name; CNPG pairs them by position, which swaps values when the YAML order differs;
- a label value that isn't valid UTF-8 drops its row, as CNPG's exporter drops that metric, so one bad value can't fail a whole OTLP request;
- the predicate's value is converted with `database/sql`'s rules for booleans, as CNPG's `sql.NullBool` scan does;
- a `pg_version` that doesn't parse gets a load warning;
- a query with empty SQL, an invalid `runonserver`, more than `limits.maxLabelsPerSeries` label columns (default 32) or a metric name starting with `cnpg_otel_` is disabled at load, with the reason;
- a column-count mismatch fails the run with outcome `error` and an error-level log, where CNPG only logs it;
- a column listed twice takes its last declaration, and a label column listed twice counts once, where CNPG exports none of that query's metrics;
- a `HISTOGRAM` row with a NaN bound drops the sample, where CNPG exports a NaN bucket. OTLP requires explicit bounds to be strictly increasing, which no ordering with NaN can be, so the point would be invalid (`go.opentelemetry.io/proto/otlp` v1.11.1 `HistogramDataPoint.ExplicitBounds`, `internal/queries/histogram.go:51-53`);
- `cache_seconds` sets a minimum collection interval ([Scheduling](#scheduling)), where CNPG parses the field and doesn't implement it (CNPG `main` `docs/src/monitoring.md:811-814`). It changes when the SQL runs, not the series;
- a file that stops parsing keeps its last good version; a file that never parsed is skipped, as in CNPG.

## Planning

The sidecar gathers facts on a planning cycle (default 30s) and after any connection error:

- the server version;
- `pg_is_in_recovery()`;
- `wal_segment_size`, which the built-ins computed from the Cluster use;
- the live checks of [Self-metrics](#self-metrics), `superuser` among them;
- the list of databases it can connect to. A database whose name isn't valid UTF-8 is never monitored, and a warning names it once (`internal/planner/facts.go:128-212`, `internal/engine/reload.go:266-275`).

When the version, the recovery state or the database list changes, the plan is rebuilt. After a switchover, primary-only queries stop on the demoted instance and start on the promoted one within one planning cycle ([Snapshot](#snapshot)).

A failed facts round is retried after 1s, 2s, 4s and so on, up to one planning cycle. A run that loses its connection asks for an early round, at most once a second. Facts rounds bypass the connection pool's reconnect backoff, so `up` and the plan follow a recovered server within one cycle (`internal/engine/engine.go:808-832,861-914,981-1004`).

Superuser refusal. The session role must not be a superuser. Every facts round and every run reads `rolsuper` for it. While it is true, the sidecar publishes an empty plan, closes its connections and opens a new pool, runs no query, exports no database data, logs the reason once, and exports `cnpg_otel_check{check="superuser"}` = 1 with its other self-metrics and the built-ins computed from the Cluster. A refused round reports no `cnpg_collector_up` and counts as a collection error (`cnpg_collector_last_collection_error` 1). A round that fails for another reason during the refusal sets `up` to 0 and leaves the `superuser` check at 1 (`internal/engine/engine.go:883-899`). The next round comes after one planning cycle, with no backoff, and lifts the refusal once the role is no longer a superuser. A run that finds the role in its own transaction asks for a facts round (`internal/engine/engine.go:718-721,921-938`, `internal/executor/executor.go:198-200`). Cost: a misconfigured Cluster shows as an idle sidecar and a check, with no error in the Cluster status.

## Scheduling

- A query's effective interval is the larger of its group interval (or `defaultInterval`) and its `cache_seconds`.
- Group patterns are `path.Match` globs over query keys, built-ins included. `*` stops at a `/`, so `builtin/*` matches the five built-ins keyed `builtin/` ([configuration.md](configuration.md#sources)) and `*` alone does not. A query takes the first group that matches it. A load warning names a query that several groups match, and a pattern that matches no query. A group without an interval takes `defaultInterval` (`internal/settings/settings.go:418-458`).
- There is one worker per target database.
- Jitter and an initial delay keep instances from querying in step. The first run comes after `U[0, min(interval, 10s))`. Each later run is due one interval plus `U[0, min(interval/10, 1s))` after the previous due time, and never sooner than one interval after the previous run actually started. Jitter is never negative, because `cache_seconds` is a minimum.
- If a run is still going when the next one is due, the next is skipped and counted.
- A run waits for a pool slot for at most its interval (the query timeout when the job has none), and its deadline starts once it has its connection. A run that gets no slot in time is skipped and counted, and stops its series like a timeout (`internal/executor/executor.go:140-165`, `internal/engine/engine.go:714-725`). A pool swap wakes every run waiting for a slot in the earlier pool at once: the run ends as `skipped`, and the job's next run uses the new pool.
- A failed query keeps its share of `maxSeriesTotal` until its next success, or until a plan change drops its entry. The failure stops the export of its series but not the entry's size in the total that the cap counts (`internal/snapshot/snapshot.go:86-98,161-182`). The same entry keeps the counters' start times across the failure ([Export](#export)), and the next success replaces it.
- Queries run one at a time per database, without pipelined batches: the measurements show no skipped run and 0.7m of CPU ([performance.md](performance.md)).

## Execution

- The pool has at most `maxConnections` connections open at once, dials in flight included (default 4, set in the `TelemetryExporter`), with one worker per target database sharing them. It keeps no idle connection: each query run and each facts round opens its own connection and closes it when it ends, as CNPG's exporter does with `SetMaxIdleConns(0)`. At the cap a run waits for a slot (`internal/pg/pool.go:31-33,94-133`; [resources.md](../resources.md#pod-shutdown)).
  - Why: the sidecar is a native sidecar ([README.md](README.md#constraints-that-shape-the-design)). It stops only after `postgres`, and PostgreSQL's smart shutdown waits for every open session. Idle sessions held the smart shutdown for CNPG's whole 180 s timeout on every Pod delete, drain and restart (182.5 s measured, against 0.18 s without the plugin). Idle sessions also make PostgreSQL refuse `DROP DATABASE` without `FORCE` and a few other database-level commands with SQLSTATE 55006. With no idle session, a smart shutdown waits only for the runs and the facts round in flight. A run's deadline is the query timeout plus 2 s from when it has its connection, and a facts round's is the 5 s connect timeout plus two runs, 29 s with the defaults. Once the shutdown has started, PostgreSQL refuses new sessions.
  - A release sends Terminate and waits until the server closes the socket, which it does once the backend has exited, then frees the slot. On a server that doesn't answer it gives up after `closeTimeout`, 2 s, and the ping it sends first can run up to 2 s past that (`internal/pg/pool.go:22,209-249`). A connection that broke during a run, or one released mid-statement, frees its slot while its backend may still count against the role's limit. So the role's connection limit must be at least `maxConnections` + 1 ([runbook.md](../runbook.md#password-mode)).
  - Cost: one connection per query run per database, and one per facts round. A new session took about 1.7 ms on bare PostgreSQL 18.7 over a local socket. With `log_connections` and `log_disconnections` on, each connection logs up to four lines on PostgreSQL 18 ([resources.md](../resources.md#pod-shutdown)).
  - At `max_connections` a role without reserved slots can't connect, so without the setup below the sidecar's runs and facts round fail and `up` is 0 until PostgreSQL accepts a connection again (`internal/engine/engine.go:893`). CNPG's own exporter, which also keeps no idle connection, can't connect then either.
  - The remedy is PostgreSQL's reserved slots: `reserved_connections` of at least `maxConnections`, and the sidecar's role with the privileges of `pg_use_reserved_connections`. Ordinary sessions then stop `superuser_reserved_connections` + `reserved_connections` slots short of `max_connections`, the sidecar still connects and `up` stays 1 (`test/e2e/resilience/connections_test.go`). In `password` mode the role gets it through `inRoles` of the managed role, because CNPG revokes any membership `inRoles` doesn't list (CNPG v1.30.2 `internal/management/controller/roles/runnable.go:262-268,422-436`). In `peer` mode a one-time `GRANT pg_use_reserved_connections TO cnpg_metrics_exporter` does it: CNPG rejects managed roles named `cnpg_*` (v1.30.2 `pkg/postgres/roles.go:41`, `internal/webhook/v1/cluster_webhook.go:2590-2597`), and its setup of `cnpg_metrics_exporter` grants `pg_monitor` and never revokes (v1.30.2 `pkg/management/postgres/metrics_exporter_role.go:33-83`). `reserved_connections` is a restart parameter that CNPG does not lock (v1.30.2 `pkg/postgres/configuration.go:486`), so setting it rolls the instances (v1.30.2 `internal/controller/cluster_upgrade.go:343`). Superuser sessions, the instance manager's included, take free slots of the reserve too, and in `peer` mode CNPG's own exporter shares it, so the reserve needs room above `maxConnections` ([runbook.md](../runbook.md#reserved-connections)).
  - The `resilience` suite requires the `postgres` container of a deleted Pod to stop within 60 s (`test/e2e/resilience/shutdown_test.go`).
  - A failed connect backs off for 1s, 2s, 4s and so on, up to one planning cycle, per database. A run refused by that backoff keeps the outcome of the connect error behind it, so `denied` stays `denied`.
- `maxDatabases` caps how many databases one query expands to (default 50), and `exclude.databases` removes databases by name or glob.
- Groups set only an interval. They have no database list, because a query's `target_databases` already picks its databases.
- Session and transaction settings are those in [architecture.md](architecture.md#postgresql). Each run's context deadline is the query timeout plus 2s and starts when the run has its connection, so PostgreSQL's `statement_timeout` fires first and the connection survives.
- Each query has a row cap, `maxRowsPerQuery`, and a series cap, `maxSeriesPerQuery`, both 10000 by default. A run that exceeds either is discarded and counted as `capped`. `cnpg_otel_query_capped_series` records the series the run had counted when it stopped: every series at the series cap, because that run reads the result to the end, and only the series of the rows before the cap at the row cap, because that run stops reading.
- `maxSeriesTotal` caps the whole snapshot. When a run would exceed it, that run is discarded and counted the same way. The built-ins computed from the Cluster and the facts round, 14 points at most, are added at export, so they count neither in `cnpg_otel_series` nor against `maxSeriesTotal` (`internal/builtin/builtin.go:47`).
- A row with a label value longer than `maxLabelValueLength` (default 1024 bytes) is dropped and counted as `label_too_long`. A query with more than `maxLabelsPerSeries` label columns (default 32) is disabled at load.
- The limits in `spec.metrics.limits` and their defaults: `maxConnections` 4, `maxRowsPerQuery` 10000, `maxSeriesPerQuery` 10000, `maxSeriesTotal` 50000, `maxDatabases` 50 (the matched databases are taken in name order), `maxLabelValueLength` 1024 bytes, `maxLabelsPerSeries` 32, `queryTimeout` 10s (100ms to 1073741823ms, so twice it fits `idle_in_transaction_session_timeout`) and `lockTimeout` 1s (above 0, at most 2147483647ms) (`internal/settings/load.go:27-57`). The CRDs also cap sizes: 128 queries per `MetricQuerySet`, 128 columns per query, 64 `target_databases`, 256 mapping entries, 16 `querySets`, 32 groups of at most 64 patterns, 64 entries per `exclude` list, 32 `resourceLabels` and 32 `resourceAttributes` (`api/v1alpha1`).
- Shipped per-object queries keep their row count bounded in SQL with `ORDER BY … LIMIT`.
- Every goroutine that runs on outside data recovers a panic, logs it with its stack at the default level and keeps running: a query run (counted as an error), the control loop's events, the scheduler's runs and skips, the export tick, the Kubernetes source's reports and watch starts, client-go's own goroutines (the reflector and the decoding of watch events), and the functions of the `instance` command's errgroup (`internal/safe/safe.go`, `internal/executor/executor.go:118-124`, `internal/engine/engine.go:284-313`, `internal/scheduler/scheduler.go:225-233`, `internal/export/loop.go:58`, `internal/cli/instance.go:127-128,177-185`). A site that panics again with the same text logs nothing more until it returns normally once. The record keeps at most 1024 sites and starts over when full, so a repeat can log once more (`internal/safe/safe.go:13-55`). A query run that panics fails with the error `panic in query <query> on <database>`, which the failed-query log shows; the panic's value appears only in the line that carries the stack (`internal/executor/executor.go:118-124`). A reload that panics counts a `cnpg_otel_config_loads_total` error, shuts down any exporter it built and runs again 1 s later on the same input, so a deterministic panic retries every second and is logged once (`internal/engine/engine.go:284-291,446-452,459-465`).
- A panic or an error that reaches the `instance` command's errgroup stops the engine and the Kubernetes source. The process then idles until the Pod restarts, with the reason in its log, because exiting would restart the container (`internal/cli/instance.go:119-133,164-169`).
- A repeated error is logged once when a failure starts and once when it recovers: query failures by query, database and outcome, facts rounds, the configuration watch and the export loop. The export loop also logs again when the kind of failure changes: another `error.type`, a failed collection or a rejection (`internal/engine/errlog.go`, `internal/export/loop.go:122-125,160-168`).
- A run over the row cap cancels its statement on the server instead of reading the rest. A run over the series cap keeps counting without keeping samples. The duplicate check remembers at most `maxSeriesPerQuery + 1` series IDs, so the count of a capped run can overcount a series that repeats (`internal/executor/executor.go:273-359,406-411`).
- An excluded metric's column becomes a discard, so the column-count check still holds. A query whose every metric is excluded never runs.

## Snapshot

- For each query and database, the snapshot holds the last successful result as ready-to-export points, plus the time it was observed.
- A successful run replaces its entry atomically.
- A failed run stops the export of its series, which matches CNPG, where a failed query produces no series. The entry keeps its counters' start times and its share of `maxSeriesTotal` until the next success or a plan change that drops it ([Scheduling](#scheduling)). A run that gets no pool slot in time, or that finds a superuser role, fails the entry the same way. A run caught in a pool swap leaves the earlier entry as it was. A skipped run is only counted, because the run that made it late has just stored fresh data (`internal/engine/engine.go:680-789`).
- If one result holds two rows with the same label set, the first row is kept, and the rest are dropped and counted in `cnpg_otel_query_dropped_series_total{reason="duplicate"}`.
- Two entries can hold the same series, for example a query that targets several databases and returns no database label. At export the entry first by query key, then by database, keeps the series, and every other copy counts as `duplicate` on each export. `cnpg_otel_series` and the `maxSeriesTotal` cap count every copy (`internal/snapshot/snapshot.go:184-224`).
- Across queries, a metric name keeps the kind of its first series, and series of another kind are dropped and counted as `duplicate`. A built-in computed from the Cluster wins over a snapshot series of the same name and labels, and the snapshot series counts as `duplicate` (`internal/export/producer.go:75-114`).
- Tests pin these rules: `internal/executor/executor_integration_test.go:340-348,388-394`, `internal/export/producer_test.go:166-187` and `internal/snapshot/snapshot_test.go:221`.
- After a switchover, the primary-only metric comes only from the new primary at most T + 52 s after `status.currentPrimary` names it, and the `resilience` suite checks this (`test/e2e/resilience/switchover_test.go:19-29,67`). The 52 s are one planning cycle (30 s), in which the instances' facts rounds see the new roles and the plan is rebuilt, plus 10 s of first-run jitter (`scheduler.MaxInitialDelay`), one 10 s export interval and 2 s of margin. The jitter and the export interval are the lag of observing a first point and not part of the replan, so the replan itself takes one 30 s cycle.

## Export

- One OTel MeterProvider with a `ManualReader`, fed by a Producer that reads the snapshot, and the engine's own export loop at `metrics.interval`. A `PeriodicReader` can't offset its first tick, and its batching gives every batch a full timeout. The loop sets its own resource after each collection, because `WithResource` merges `OTEL_RESOURCE_ATTRIBUTES` into it.
  - Producer data bypasses the SDK's temporality and aggregation selectors.
  - The loop exports one tick at a time and counts the ticks it skips instead of piling them up. A tick is split into requests of at most `metrics.maxPointsPerRequest` points (default 2000), and one deadline of 0.9 × `metrics.interval` covers every request and retry of that tick. A request that the SDK refuses as too large is halved and sent again as two requests, under the same tick deadline (`internal/export/loop.go:99-158`, `internal/export/classify.go:21-30`).
- Every export sends the latest snapshot of every group, stamped with the export time. Query intervals only set when the SQL runs.
- Counter StartTime follows the OTel reset rule:
  - the first point of a series has StartTime equal to its time;
  - when a value drops, a new sequence starts at the previous observation time.

  The snapshot tracks this per series.
- Histograms:
  - cumulative bucket counts become per-bucket counts, and a cumulative count below the previous one gives a bucket of 0;
  - an explicit `+Inf` bound is dropped;
  - the overflow bucket is the count minus the last cumulative count, clamped at 0.
- Units stay empty, and descriptions come from the YAML.
- OTLP exporter:
  - `http/protobuf` by default, as the OTLP spec says. gRPC is supported, but each sidecar then stays on one collector Pod, so the docs explain `max_connection_age` on the gateway. Over gRPC the connection reconnects with grpc-go's backoff capped at half the export interval, so a collector that comes back is used within one interval (`internal/export/exporter.go:117-130`);
  - TLS with server name, minimum version, the system CA pool plus an optional CA, optional mTLS and optional headers. The exporter reads its TLS and headers files once when it is built. A change in the content of one of them, or in any exporter setting, builds a new exporter (`internal/export/exporter.go:189-198`, `internal/engine/engine.go:431-452`);
  - its own HTTP client and gRPC connection, so no `OTEL_EXPORTER_OTLP_*` or proxy variable changes where or how it sends. Go's system CA pool still honours `SSL_CERT_FILE` and `SSL_CERT_DIR`. The HTTP client follows no redirect, so headers never reach another host, and a redirect is an export error (`internal/export/exporter.go:107-113`);
  - gzip by default, or no compression with `exporter.compression: none`;
  - a per-attempt timeout above 0 and at most half of `metrics.interval`, by default the lower of 10 s and half the interval;
  - retries with backoff for transient errors, as the OTLP spec requires, with timeout and retries bounded to finish within `metrics.interval`;
  - partial-success responses counted as rejected points, never retried (the SDK's error type is internal, so the engine recognises its text);
  - requests capped at 16 MiB over HTTP and 4 MiB over gRPC (the collector's gRPC default), batched by data points, and halved when a request is still too large;
  - a random start offset for the export tick, so Pods don't export in step.
- Resource attributes:
  - `service.name` = Cluster name;
  - `service.namespace` = namespace;
  - `service.instance.id` = `<namespace>.<pod>.otel-metrics`;
  - `k8s.namespace.name`, `k8s.pod.name`, `k8s.pod.uid`, `k8s.node.name` and `k8s.container.name`;
  - the Cluster labels listed in `resourceLabels`, as `cnpg.cluster.label.<label key>` with the label's value. The key is the project's own: semconv v1.43.0, which the resource uses (`internal/export/resource.go:8`), has no rule for a custom resource's labels, and `k8s.cluster.*` names the Kubernetes cluster. Cost: a later semconv rule means a rename. A listed label the Cluster doesn't carry adds nothing. The instance-role label `cnpg.io/instanceRole` is never copied, because it changes at switchover: the CRD rejects it, and the sidecar ignores it with a warning. The CRD rejects only that key; `role` is a Pod label, and rejecting it would block a Cluster label of the same name;
  - the sidecar version, in the instrumentation scope;
  - the `TelemetryExporter`'s `resourceAttributes`, and `OTEL_RESOURCE_ATTRIBUTES` from `envFrom`, parsed strictly: keys and values are percent-decoded, and an entry without `=`, with an empty key, an unencoded `=` in its value, a bad escape or invalid UTF-8 drops the whole value, with a warning that gives the entry's position. One string that isn't valid UTF-8 would fail a whole OTLP request.

  The fixed attributes above win, then the `cnpg.cluster.label.*` attributes, then `resourceAttributes`, then `OTEL_RESOURCE_ATTRIBUTES`. `k8s.cluster.name` is not set by the sidecar; a `resourceAttributes` entry sets it.

A series that disappears can't be marked stale, because the Go SDK has no flags field, so backends see it age out. The runbook tells operators so ([runbook.md](../runbook.md#6-notice-a-quiet-sidecar)).

## Built-in `cnpg_collector_*` metrics

The sidecar produces every metric of CNPG's `pkg/management/postgres/webserver/metricserver/pg_collector.go` and `wal.go`, with CNPG's names, labels and meaning. The computation follows CNPG v1.30.2, which matched `main` at commit `bc0889a`, the pin of the goldens. Cost: a change on CNPG `main` after that commit goes unseen until the pin moves. Since then `main` changed three built-ins. The sidecar follows `main` at `841c7be08` for two of them. `replicas_diverged` is new in commit `f4f0f3369`. CNPG 1.30 has neither `status.divergedInstances` nor `replicas_diverged`, so on a v1.30 lane the tests name that metric as a version exception. The `sync_replicas` bounds come from commit `20eae4ea0`, which `release-1.30` also has since `56e5a687a`. With `postgresql.synchronous`, v1.30.2 reports `sync_replicas{min,max}` from the unused legacy fields, so 0; the e2e Clusters use the legacy fields. For `sync_replicas{observed}` the sidecar follows v1.30.2 and reads `synchronous_standby_names` on a primary. `main` counts the standbys attached as synchronous in `pg_stat_replication` (commit `b3f7c8c02`), drops the row on a standby and changes the metric's help text. On `main`, `observed` therefore differs when the attached synchronous standbys differ from the configured number. v1.30.0 and v1.30.1 leave the WAL file name pattern unanchored at the end, so they also count `.partial` and `.backup` files in `pg_wal`. v1.30.2 and `main` anchor it (CNPG v1.30.2 `pkg/management/postgres/webserver/metricserver/wal.go:147`), as the sidecar does (`internal/queries/builtin.go:35`).

| Metrics | Source |
|---|---|
| `up` (with `cluster` label) | 1 when the last facts round succeeded, 0 when it failed. Not reported before the first round, or after a round that found a superuser session role. No unit, as in CNPG (`internal/engine/engine.go:242-254`) |
| `postgres_version` | `server_version_num` of the newest facts round, with CNPG's `full` and `cluster` labels (`internal/builtin/builtin.go:52-57`) |
| `pg_wal` | The rows `count`, `size`, `min`, `max`, `keep` and `slots_max` from `pg_ls_waldir()` and `pg_settings` in one query (`internal/queries/builtin.go:31-38`). The rows `volume_size` and `volume_max` come from the Cluster's `walStorage` (`internal/builtin/builtin.go:105-115`) |
| `pg_wal_archive_status` | `pg_ls_archive_statusdir()`, rows `ready` and `done` (`internal/queries/builtin.go:40-42`) |
| `wal_records`, `wal_fpi`, `wal_bytes`, `wal_buffers_full`, and on PostgreSQL 14 to 17 also `wal_write`, `wal_sync`, `wal_write_time`, `wal_sync_time`, with the label `stats_reset` | `pg_stat_wal`, in two queries chosen by `runonserver` (`internal/queries/builtin.go:44-46,101-120`) |
| `sync_replicas` | The rows `min`, `max` and `expected` from the Cluster spec and status, and `observed` from `synchronous_standby_names` on a primary. With `postgresql.synchronous`, `max` is its `number`, and `min` is that `number` too, or 0 when `dataDurability` is `preferred`; otherwise they are `minSyncReplicas` and `maxSyncReplicas` (`internal/builtin/builtin.go:77-83,215-224`, `internal/queries/builtin.go:121-129`) |
| `replica_mode`, `fencing_on`, `nodes_used`, `manual_switchover_required` | The Cluster object. `manual_switchover_required` only on the current primary (`internal/builtin/builtin.go:69-88`) |
| `replicas_diverged` | The number of instances in the Cluster's `status.divergedInstances`, 0 without it. The pinned API module lacks the field, so the sidecar counts it from the watched object (`internal/kubesource/source.go:537-541`, `internal/builtin/builtin.go:74`) |
| `first_recoverability_point`, `last_available_backup_timestamp`, `last_failed_backup_timestamp` | Cluster status, on a primary only, as CNPG does (`internal/builtin/builtin.go:94-103`) |
| `collections_total`, `collection_errors_total`, `last_collection_error`, `collection_duration_seconds` | The sidecar's own facts round: one collection per round, and a failed round is an error (`internal/engine/engine.go:861-914`, [self-metrics.md](../self-metrics.md)) |
| `lo_pages` | The `collector` built-in query, in every connectable database that is not a template (`internal/queries/builtin.go:73-83`) |

Checks. `pg_ls_waldir()` and `pg_ls_archive_statusdir()` work with `pg_monitor` alone, proven by an integration test (`internal/executor/builtin_integration_test.go`). The fencing rule matches CNPG's (`internal/builtin/builtin.go:159-171`). The PostgreSQL 18 `wal_*` golden is `internal/executor/testdata/builtin-pg18.golden.json`, and the built-in definitions' golden is `internal/queries/testdata/builtin.golden.json`. Unit tests on the ported functions prove the three backup timestamps, because no CSI driver runs on kind and no e2e state takes a volume-snapshot backup (`internal/builtin/builtin.go:180-190`).

Instance states. While an instance is fenced, CNPG has stopped PostgreSQL in it, so the facts round fails, `up` is 0, `fencing_on` is 1 and the PostgreSQL-derived metrics stop, as after any failed run. While PostgreSQL is down, `up` is 0. After a demotion, the primary-only metrics stop on the old primary at its next facts round. CNPG keeps its last values of the PostgreSQL-derived metrics while an instance is fenced (CNPG v1.30.2 `pkg/management/postgres/webserver/metricserver/pg_collector.go:402-409`), so the tests name that as an exception.

Parity with CNPG's endpoint is a pass condition of the `collector-metrics` suite. One rule holds for every compared metric: the sidecar's value lies between CNPG's sample just before it and CNPG's sample just after, with a 1 s margin. NaN equals NaN, and a histogram compares its count and its sum. The sample time of a built-in is the scrape time, because CNPG recomputes built-ins on every scrape. For custom queries and for `cnpg_collector_lo_pages`, which CNPG produces from a cached query, it is `cnpg_last_update_timestamp` (`test/e2e/parity/cnpg.go:22-49`). The sidecar's sample time is the `cnpg_otel_query_last_success_timestamp_seconds` of the query behind the metric, on the database that its `database` or `datname` label names, else on the oldest of its databases. A metric with no such query takes the point time (`test/e2e/parity/ours.go:19-82`). A constant is the case where both samples are equal. Each round scrapes CNPG, waits for an export in which the `lo_pages`, `pg_wal`, archive-status and `pg_stat_wal` queries, and on a primary the observed-sync query, last succeeded at least 1 s after that scrape, and scrapes again at least 1 s after the newest of those successes (`test/e2e/parity/fresh.go`). When a gauge fails, the suite takes one more round. A gauge then counts only by its second verdict, and every other failure stands (`test/e2e/parity/bracket.go:138-157`). The four metrics that measure the collector itself are checked for presence and label keys only, and pass when only the sidecar has them. Any other bracketed series that only the sidecar has fails (`test/e2e/parity/bracket.go:214-216`). CNPG's `cnpg_cache_hits`, `cnpg_cache_miss`, `cnpg_last_error`, `cnpg_errors_total` and `cnpg_last_update_timestamp` describe CNPG's own 30 s cache. They and CNPG's `go_*` and `process_*` metrics are expected on CNPG's side only, and the sidecar's `cnpg_otel_*`, `otel.*` and `go.*` metrics on its side only (`test/e2e/parity/bracket.go:49-56,309-321`). The named exceptions are `fenced-frozen` (CNPG's frozen values on a fenced instance), `primary-only-on-standby` (what CNPG still reports on a standby for `sync_replicas{observed}`, the backup timestamps and `manual_switchover_required`) and `not-in-cnpg-1.30` (`replicas_diverged` on a v1.30 lane) (`test/e2e/parity/bracket.go:76`, `test/e2e/collector-metrics/collectormetrics_test.go:56-62,97-102,305-307,317`). The suite sets up the states that give each built-in but the three backup timestamps and `replicas_diverged` a non-zero value at least once, and its last spec checks that tally on both sides: a synchronous primary and standby, a replica cluster, fencing, a supervised update that waits for a switchover, a switchover and a failing archive.

## Self-metrics

The prefix is `cnpg_otel_`, and every label value comes from configuration, so the series count is bounded:

- query runs by query, database and outcome (`ok`, `error`, `timeout`, `skipped`, `capped`, and `denied` for SQLSTATE 42501). `skipped` counts a run the scheduler skipped because the previous one was still going, a run that got no pool slot in time, a run caught in a pool swap, and a run that found a superuser role;
- last run duration and last success time, by query and database;
- effective interval, by query;
- series dropped from a run, by query, database and reason (`conversion`, `label`, `label_too_long`, `duplicate`), and the series a capped run would have produced;
- config reloads and load errors, by source, and duplicate keys, by source. The series of a source stop when it leaves the configuration;
- exports by outcome, export duration, and the number of series in the snapshot;
- the time of the last successful export, a heartbeat that alerting can use, because a push pipeline has no scrape `up`;
- the active config generation, as an info metric;
- live checks by check (`pg_monitor`, `read_only`, `track_io_timing`, `track_wal_io_timing`, `track_functions`, `superuser`), from the last facts round that reached PostgreSQL. A failed round leaves them as they were. Cost: one series per check per Pod. The `read_only` check reads `transaction_read_only` inside the engine's read-only transaction, so it stays 1 while the runs are read-only. A check whose setting the server lacks is omitted, and no check can fail a facts round;
- rejected and dropped points by `error.type`, with names aligned to the `otel.sdk.exporter.*` conventions;
- the Go runtime metrics of `go.opentelemetry.io/contrib/instrumentation/runtime` (`go.*`).

The catalogue, with names, instruments, units and attributes, is generated into [self-metrics.md](../self-metrics.md) from `internal/selfmetrics/catalogue.yaml`. It lists every self-metric but the Go runtime ones, which its introduction names. Registration fails at startup for a counter or gauge that has no reader, so no metric callback can fail at run time and one metric can't drop the others (`internal/selfmetrics/register.go:74-94,118-138`). The exporter metrics use the semantic-convention names `otel.sdk.exporter.metric_data_point.exported` and `otel.sdk.exporter.operation.duration`. A query and database pair stops reporting when it leaves the plan. The `otel.sdk.exporter.*` series of an exporter endpoint that is no longer configured are dropped at the next export, like the series of a source that leaves the configuration (`internal/export/loop.go:49,170-199`, `internal/engine/reload.go:173-194`). The last-success time moves only on outcome `ok`, and the export heartbeat only when a request had at least one accepted point. Each instrument allows 10000 series.
