# Design

This is the design of plugin-telemetry, a CNPG-I plugin and sidecar that push a Cluster's PostgreSQL metrics, and events read by query, to an OpenTelemetry Collector over OTLP. PostgreSQL's own log is out of its scope.

Files:

- [README.md](README.md): what the project is, targets, goals, non-goals, anti-goals, the constraints that shape the design, and the names.
- [architecture.md](architecture.md): components, how a Cluster opts in, the CNPG-I surface, the sidecar's access to PostgreSQL and Kubernetes, the sidecar container.
- [configuration.md](configuration.md): query sources, the `OTEL_*` keys, validation, hot reload and the inspection commands.
- [events.md](events.md): event queries: the `EventQuerySet` format, bounds and configuration.
- [engine.md](engine.md): what the sidecar sets around pgotlp's engine: departures from CNPG, connections in a Cluster, the resource, the built-in `cnpg_collector_*` metrics and the self-metrics. The engine itself is specified in [pgotlp's design](https://github.com/gabrosys/pgotlp/blob/main/docs/design/README.md).
- [plugin.md](plugin.md): the plugin Deployment: gRPC and mTLS, hooks, cache, identity writes, upgrades, RBAC and availability.
- [security.md](security.md): what each asset is protected by, the admission policies and the residual risks.
- [performance.md](performance.md): resource targets, measurements and default resources.
- [testing.md](testing.md): unit, integration and e2e tests, CI and releases.
- [future.md](future.md): what is not built: constraints for logs and what is known about traces.

File references such as `internal/builtin/extra.go:24-69` point into this repository; references marked pgotlp point into [pgotlp](https://github.com/gabrosys/pgotlp). References into CloudNativePG (CNPG), Kubernetes or a library name the version or commit they were read at; CNPG `main` means commit `bc0889a` unless stated otherwise.

## What the project is

CNPG exposes PostgreSQL metrics through a Prometheus endpoint in each instance Pod. This plugin delivers the same metrics by OTLP push to an OpenTelemetry Collector, so clusters can move to an OpenTelemetry pipeline.

The plugin reads the custom-query configuration teams already maintain for CNPG's exporter, so their metric definitions keep working. It adds what that exporter lacks:

- a collection interval per query or per group of queries;
- a separate export cadence;
- timeouts;
- hot reload without restarting PostgreSQL Pods.

It also reproduces CNPG's built-in `cnpg_collector_*` metrics, which dashboards depend on.

It is a proof of concept held to production standards: tests first, security first, a small footprint, and scaling with the number of clusters. Its live demo is in the repository `postgres-k8s-unified-o11y`, which consumes this plugin.

## Targets

- CNPG v1.30.x and `main`. The test suites run on v1.30.3 and on `main`.
- PostgreSQL 18 and 19. `PG_MAJOR` picks the pinned 18.7 image, the default, or the 19.0 image (`Makefile:45-49`) for the integration tests, the `engine` suite and the kind suites. The e2e matrix runs 18.7 on both CNPG versions, and 19.0 runs on the CNPG `main` lane only ([testing.md](testing.md#e2e-suites)). CNPG `main`, v1.31.0-rc1 and 1.30.x from v1.30.3 support it (CNPG v1.31.0-rc1 `docs/src/supported_releases.md:92,94`, CNPG v1.30.3 `docs/src/supported_releases.md:90`).
- Kubernetes 1.37.0 in the kind environment and the e2e matrix (`Makefile:34`). Kubernetes 1.34 is the floor; a lane on a 1.34 node runs the `admission` suite and the `peer` container of the `plugin` suite on demand ([plugin.md](plugin.md#kubernetes-versions)).
- OpenShift through the `password` connection mode, untested.

## Goals

1. Accept the CNPG custom-queries format from the ConfigMaps and Secrets referenced in a Cluster's `spec.monitoring`, CNPG's default queries included, with the same meaning CNPG core gives them.
2. Accept the same format from an optional custom resource, `MetricQuerySet`.
3. Reproduce the `cnpg_collector_*` metrics ([engine.md](engine.md#built-in-cnpg_collector_-metrics)).
4. Collection intervals per query and per group; a configurable export cadence.
5. Push over OTLP, gRPC or HTTP, with TLS.
6. Hot reload of query definitions and exporter settings, with no PostgreSQL Pod restart.
7. Event queries: each run reads the rows of a time window since the previous run and sends each row as an OTLP event, with bounded memory ([events.md](events.md)).
8. The sidecar can read monitoring data and nothing else. PostgreSQL enforces a read-only monitoring role in both connection modes ([architecture.md](architecture.md#sidecar-access)), and in Kubernetes the sidecar cannot read the cluster's passwords or certificates.

## Non-goals

- PostgreSQL's own log, and traces. That log waits for CNPG 1.31.0, the first release with OTLP log export; [future.md](future.md) lists the constraints for that work and what is known about traces.
- Prometheus compatibility as a requirement. Metric names come from the query configuration, and how a Prometheus backend translates them is best effort.
- PgBouncer and Pooler metrics.
- Tracking executed queries. Metrics are per instance and per database. There is no label policy beyond the cardinality caps, so no deny-list stops query text from becoming a label, and an event query can send whatever its SQL selects.
- Replacing or disabling CNPG's own exporter. Both can run side by side.
- Testing on OpenShift. It is supported through the `password` connection mode, but CI and e2e run on kind only.
- Alert rules. The runbook explains how to spot a quiet sidecar from the export heartbeat, in words, because alerting belongs to the user's backend. Cost: a reader translates that check into a query for their own backend. For readers without a collector, the runbook ships a minimal one, `docs/examples/collector.yaml`: an OTLP receiver, `memory_limiter` and a `debug` exporter.

## Anti-goals

These count as failures even if everything else works:

- A software fault in the sidecar, or the loss of one plugin replica, blocks failover, switchover, WAL archiving or Pod readiness. Kubernetes counts every sidecar in Pod readiness, with no opt-out, so the sidecar must not crash: it recovers panics and keeps its memory bounded. If it is killed anyway (out of memory, or by hand), the Pod is not ready until it restarts. An e2e test measures that window for one kill and requires at most 5 s ([testing.md](testing.md#e2e-suites)). A total outage of the plugin Deployment does block reconciles of the Clusters that use it, failover included. CNPG treats every CNPG-I plugin that way (barman-cloud, Klio), and the design accepts it: high availability makes it unlikely, and removing the plugin from a Cluster is the emergency exit, at the cost of a rolling restart.
- The sidecar can log in as the PostgreSQL superuser, or read the cluster's Secrets.
- A ConfigMap that CNPG core loads fails to load in the plugin, or loads with a different meaning.
- Editing query definitions restarts PostgreSQL Pods.
- Memory, the number of series or the event queue grows without bound.

## Constraints that shape the design

Each was checked in CNPG source at the lines cited.

| Constraint | What it forces |
|---|---|
| Every Cluster reconcile loads the plugins in `spec.plugins` and stops early if one fails, before the failover logic (CNPG v1.30.3 `internal/controller/cluster_controller.go:228-288`) | The plugin Deployment is highly available, and its hooks never fail because of its own problems |
| Lifecycle hooks patch the Pod and run again (EVALUATE) on every reconcile. Any change in the result rolls every instance with a switchover | The Pod patch is deterministic and stable. Settings that change at runtime stay out of the Pod spec |
| CNPG never calls a plugin's validation RPCs | Validation lives in the CRD schema (OpenAPI and CEL) and in the sidecar's loader |
| Plugin sockets in `/plugins` are loaded on every instance reconcile and on every WAL archive or restore (CNPG v1.30.3 `internal/management/controller/instance_controller.go:145-161`, `pkg/management/postgres/archiver/archiver.go:285-296`) | The sidecar serves no socket, and the plugin does not declare `INSTANCE_SIDECAR_INJECTION` |
| A sidecar container counts toward Pod readiness. A crashing sidecar takes the primary out of the `-rw` Service | No probe that depends on PostgreSQL or the collector, and the process must not crash |
| The instance manager's OS user can log in as superuser over the socket (CNPG v1.30.3 `pkg/postgres/configuration.go:103,139`) | The sidecar never uses that identity. It logs in either as a separate OS user mapped only to the monitoring role, or with a password to a dedicated monitoring role ([architecture.md](architecture.md#sidecar-access)) |
| The Pod's ServiceAccount can read the superuser, application, replication and TLS Secrets and backup credentials (CNPG v1.30.3 `pkg/specs/roles.go:324-347`) | The sidecar gets its own, narrower token instead |
| Container resources count toward Pod QoS | Sidecar requests equal its limits, so a Guaranteed Pod stays Guaranteed |
| A native sidecar stops only after the `postgres` container, and PostgreSQL's smart shutdown waits for every open session. CNPG v1.30.3 asks for a smart shutdown first, with a default timeout of 180 s, and then for a fast one (CNPG v1.30.3 `api/v1/cluster_funcs.go:747-753`, `api/v1/cluster_types.go:1463`, `pkg/management/postgres/instance.go:641-692`) | The sidecar holds no session between runs. Each query run and each facts round opens its own connection and closes it when it ends, so a smart shutdown waits only for the work in flight ([engine.md](engine.md#planning-scheduling-and-execution)) |
| v1.30.3 mounts the Pod token into every container; `main` mounts it only into `postgres` and into the `bootstrap-instance` init container, which copies the `postgres` mounts (CNPG `main` `pkg/specs/pods.go:211,231,612-672`) | The sidecar never copies the `kube-api-access` mount, and masks the default token path on every version |
| CNPG builds each instance Pod with EVALUATE and stores the result in the `cnpg.io/podSpec` annotation. When the instance still needs a bootstrap, it appends the `bootstrap-instance` init container after the plugin sidecars, then calls CREATE on that Pod (CNPG `main` `pkg/specs/pods.go:493-535,612-672`, `internal/controller/cluster_create.go:1478-1482`, `internal/cnpi/plugin/operatorclient/client.go:71-82`) | The patch upserts by name, so CREATE changes nothing |

## Names

| Name | Value |
|---|---|
| Go module path | `github.com/gabrosys/plugin-telemetry` |
| Metrics engine | `github.com/gabrosys/pgotlp` |
| Image repository | `ghcr.io/gabrosys/plugin-telemetry` |
| CNPG-I plugin name | `telemetry.gabrosys.github.io` |
| API group of the CRDs | `telemetry.gabrosys.github.io` |

The domain `gabrosys.github.io` belongs to the GitHub organization, so the names claim no domain the project might not own.
