# Not built: logs and traces

The plugin exports metrics only. This file holds what is known about the other two signals, so that work on them starts from checked facts.

## Logs

- CNPG `main` gained OTLP log export with commit `e9eec0d` ("feat(logging): export the logs via OpenTelemetry"), which is in v1.31.0, the first stable release to have it; v1.30.3 does not. With it, the operator, the instance manager and PgBouncer push every record they write to stdout over OTLP. That includes the PostgreSQL log and the `wal-archive` and `wal-restore` output, which the instance manager forwards (CNPG `e9eec0d` `docs/src/logging.md:233-248`).
- CNPG configures log export only through the standard `OTEL_*` env vars, set with `spec.env` or `envFrom`. So logs work without any plugin from CNPG 1.31.0.
- A plugin that gives one place to configure metrics and logs would have to:
  - inject the signal-specific `OTEL_EXPORTER_OTLP_LOGS_*` variables, not the generic ones; over HTTP the endpoint includes `/v1/logs`;
  - patch Jobs as well, because initdb, join, pgbasebackup, restore, snapshot restore and upgrade export logs too and get their env through `CreatePodEnvConfig` (CNPG `e9eec0d` `pkg/specs/jobs.go:442`); Poolers are outside CNPG-I;
  - define its precedence over `spec.env`. The plugin's entries would come after it and win.
- A header token in the `postgres` env is visible to every PostgreSQL child process. mTLS or a file-based credential avoids that.
- Before CNPG 1.31 a sidecar cannot collect the logs. The instance manager is the only reader of the PostgreSQL log pipes, and stdout is not visible from inside the Pod.

## Traces

DataDog's pg_tracing is the only extension that produces server spans on stock PostgreSQL. Its only release is v0.1.3 (March 2025), PostgreSQL 18 needs its unreleased `main`, and PostgreSQL 19 adds an argument to the planner hook that pg_tracing does not handle (read from source, not built). Sources: pg_tracing at commit `c343277` (README, `doc/pg_tracing.md`, `pg_tracing--0.1.0.sql`), the CNPG v1.30.3 docs (`imagevolume_extensions.md`, `postgresql_conf.md`, `release_notes/old/v1.27.md:515`), the PGDG apt pool, PostgreSQL 18's logging docs, and the pgsql-hackers thread on sqlcommenter and prepared statements.

The supported path is correlation: `query_id` and `application_name` in CNPG's JSON logs, and sqlcommenter comments in logged SQL. pg_tracing would be an opt-in demo behind a span-source interface. The other options fail on CNPG today. postgres_otel_api needs a patched core at HEAD. OBI needs BPF, PERFMON and SYS_PTRACE or root, which CNPG's PostgreSQL container does not get, and propagates no PostgreSQL context. Trace context in the wire protocol cannot come before PostgreSQL 20.

What a pg_tracing reader would need:

- Grants. The sidecar's role needs `pg_read_all_stats` and `GRANT EXECUTE ON FUNCTION pg_tracing_spans(boolean)`, because the view calls a function revoked from PUBLIC. This comes from the install script and is not confirmed on a live cluster.
- Privacy. Set `pg_tracing.export_parameters=off`; it is on by default, so bind values land in spans. Revoke `pg_tracing_json_spans()` from PUBLIC; by default anyone who can connect to the extension's database can read the buffered spans.
- Reading. Read the `pg_tracing_consume_spans` view, which empties the buffer, with one consumer per instance. `pg_tracing_json_spans()` only peeks, so a reader of it sees duplicates.
- Pull over the local socket instead of hosting a receiver for the in-server background worker. That keeps libcurl and network I/O out of the postmaster's process tree, where a crash of a shared-memory worker restarts every backend, and it works on standbys.
- Columns and mapping. The columns are `trace_id`, `parent_id`, `span_id` and `query_id`; the docs' `traceid` and `queryid` are stale. pg_tracing marks every span SERVER; the sidecar should map top-level spans to SERVER and their children to INTERNAL. A `sql_error_code` other than `00000` sets error status, `dbid` maps to `db.namespace`, and timestamps have microsecond precision.
- Cost and sampling. The only figure is the author's 2023 prototype: 100% sampling cut pgbench throughput by about 20%. Nothing has been measured on PostgreSQL 18. By default only queries with a sampled `traceparent` are traced (`sample_rate=0`, `caller_sample_rate=1`).
- Buffer. With the default `buffer_mode=keep_on_full`, a full buffer drops new spans and aborts tracing. Size `max_span` against the poll interval, and watch `dropped_spans` in `pg_tracing_info`.
- Settings. `compute_query_id` must be on. `max_span`, `track` and `otel_endpoint` take effect only at server start, so each change rolls the instances. `CREATE EXTENSION pg_tracing` runs in exactly one database, one the sidecar connects to.
- Preload. Add `pg_tracing` to `shared_preload_libraries` only when the extension volume is present: a missing library stops the server from starting, and CNPG can't self-heal from that.
- Delivery on CNPG. Image-volume extensions need CNPG 1.27 or later, PostgreSQL 18 or later and Kubernetes 1.35 (1.33 and 1.34 with the `ImageVolume` gate). PGDG has no pg_tracing package, so it can't enter CNPG's extension catalogue. Whether a CNPG-I plugin can add the image volume and the preload entry itself is not verified.
- Correlation without spans. CNPG forces `csvlog`, and `log_line_prefix` doesn't apply to it, so a trace ID reaches the logs only inside logged SQL text. sqlcommenter comments don't work with named protocol-level prepared statements, because no query text is sent.
