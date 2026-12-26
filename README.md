<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/lockup-dark.svg">
    <img src="docs/images/lockup.svg" alt="plugin-telemetry" width="600">
  </picture>
</p>

<p align="center"><sub>An independent project, not sponsored or endorsed by CloudNativePG, the CNCF or the Linux Foundation. Built with AI assistance and still under review for production use.</sub></p>

---

A plugin for CloudNativePG (CNPG) that pushes a Cluster's PostgreSQL metrics to an OpenTelemetry Collector over OTLP. CNPG exposes the same metrics on a Prometheus endpoint in each instance pod. This plugin delivers them by push, so a cluster can move to an OpenTelemetry pipeline. It reads the custom-query configuration you already keep for CNPG's exporter, so your metric definitions keep working. It also reproduces CNPG's built-in `cnpg_collector_*` metrics, which dashboards depend on.

## How it works

```
CNPG operator --> plugin --> sidecar in each instance pod --> OTLP --> your collector
```

- Queries use CNPG's custom-query format, from the Cluster's monitoring ConfigMaps and Secrets or from a `MetricQuerySet`.
- The `cnpg_collector_*` built-in metrics are reproduced.
- Event queries from an `EventQuerySet` send each row that appeared in a time window as an OTLP event ([runbook](docs/runbook.md#7-send-query-events)).
- Each query or group of queries has its own collection interval, and exports run on a separate cadence.
- Configuration reloads while the pod runs, without a PostgreSQL restart.
- The sidecar connects to PostgreSQL with a read-only role and reads the Kubernetes API with its own narrow token.

## Compatibility

- CNPG v1.30.3 and `main`.
- Kubernetes 1.34 to 1.37.
- PostgreSQL 18 and 19. PostgreSQL 19 needs CNPG `main`: CNPG 1.30 supports PostgreSQL 15 to 18.
- Connection modes `peer` and `password`.
- OpenShift through `password` mode, untested.

## Opt in

A `TelemetryExporter` in the Cluster's namespace holds the collector's address. The Cluster names the plugin and maps the sidecar's OS user to the monitoring role in `pg_ident`. This example uses `peer` mode, the default. `password` mode needs different Cluster lines; see section 4 of the [runbook](docs/runbook.md#4-send-a-clusters-metrics).

```yaml
apiVersion: telemetry.gabrosys.github.io/v1alpha1
kind: TelemetryExporter
metadata:
  name: default
  namespace: app
spec:
  exporter:
    endpoint: http://collector.otel.svc:4318
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: pg
  namespace: app
spec:
  instances: 1
  storage:
    size: 1Gi
  postgresql:
    pg_ident:
      - cnpg_metrics_exporter nobody cnpg_metrics_exporter
  plugins:
    - name: telemetry.gabrosys.github.io
```

Peer mode needs the user `nobody` (UID 65534) in the operand image's `/etc/passwd`. The runbook lists the images checked for it.

## Documents

- [Runbook](docs/runbook.md): install, opt in, check, monitor, send query events, restrict the network, upgrade, remove.
- [CRD reference](docs/crd-reference.md)
- [Self-metrics](docs/self-metrics.md)
- [Security](docs/security.md)
- [Resources](docs/resources.md)

## Development

Run `make help` to list the targets.

- `build`: build `bin/plugin-telemetry` and compile every package.
- `test`: run unit tests with the race detector.
- `test-integration`: run unit and integration tests with the race detector (needs Docker).
- `PG_MAJOR=18|19`: the PostgreSQL image of `test-integration`, `e2e-engine` and the kind targets, 18 by default. With 19 the kind targets need `CNPG_VERSION=main`.
- `lint`: run linters and the vulnerability scan.
- `generate`: regenerate `docs/self-metrics.md`, `docs/crd-reference.md`, the deepcopy code and the CRDs.
- `dev-up`: create the kind environment (`CNPG_VERSION=v1.30.3|main`).
- `e2e-<suite>`: run an e2e suite on the kind environment (`admission`, `plugin`, `collector-metrics`, `resilience`). `E2E_FOCUS=<regex>` runs matching specs only.
- `e2e-engine`: run the engine e2e suite with Docker, without kind.
- `e2e-matrix`: run the kind suites on one kind cluster per CNPG version (`v1.30.3`, `main`).

The kind targets deploy the plugin with `hack/deploy.sh`, which needs `perl`.

## Releases

release-please opens a release PR with the next semantic version, derived from Conventional Commits. The release workflow merges it by itself, tags the release and pushes the image to a private ghcr.io package.

## Trademarks

CloudNativePG, OpenTelemetry, PostgreSQL and Kubernetes are trademarks of their respective owners. The names appear here only to identify the software this plugin works with. The logo is original artwork and uses none of their logos.

## License

Apache 2.0. See [LICENSE](LICENSE).
