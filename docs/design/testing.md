# Testing and CI

Tests come first for every behaviour. The tests use Ginkgo and Gomega, except those of `test/fixture`, which drive a `testing.TB` stub directly, and the fuzz test of the YAML parser. A Makefile drives them.

## Unit tests

- parser and validation, with golden files from CNPG's default queries at v1.30.2 and `main`, plus CNPG's own parser test cases;
- conversions and histograms;
- the scheduler, with a fake clock;
- snapshot and start-time logic;
- Pod patch golden files;
- Role generation;
- reload;
- a description on every CRD property. The test reads the generated CRD YAML, so it also covers schema-only properties that no Go comment produces. It checks named properties only: an array item or a map value is described by the field that holds it, and `crd-ref-docs` renders no per-element text anyway;
- the CRDs, loaded the way the API server builds its validators (structural schema, CEL compilation and cost limits): every fixture in `api/v1alpha1/testdata` is accepted, or rejected with its `# want:` messages as its only errors. As in the API server, the CEL rules run unless OpenAPI validation returned an error of a type that makes the server skip them (NotSupported, Required, TooLong, TooMany, TypeInvalid; apiextensions-apiserver v0.37.2 `pkg/registry/customresource/strategy.go:404-412`), so a value that fails a pattern still gets its CEL errors too. CNPG's default queries at v1.30.2 and `main` are accepted as a `MetricQuerySet` and parse to the same definitions after a round trip through the Go types (`api/v1alpha1/crd_test.go`);
- `test/policy`: the manifests, the ClusterRole, the admission policies' match conditions and messages, the certificate chain and the CI workflows, read as files;
- the parity comparison of `collector-metrics`, on a recorded CNPG scrape and recorded sidecar exports (`test/e2e/parity/testdata`). The recording pins the comparison logic; its values predate per-run connections.

The YAML parser is also fuzzed.

## Integration tests

testcontainers-go with `ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie`, or `19.0-system-trixie` with `PG_MAJOR=19`, each pinned by digest (`Makefile:35-39`), in a generic container, since the image has no entrypoint; build tag `integration`, run by `make test-integration` and the CI `test` job, which uses 18.7. The specs that check the server version read it from the server. The tests cover:

- the default queries under a `pg_monitor`-only role;
- statement and lock timeouts, the row and series caps, and read-only sessions;
- type conversions;
- the `pg_ls_*` permissions and the built-in queries against PostgreSQL 18;
- event queries: the window bounds on a first and a later run, a failed run that keeps `lower`, the overlap set that skips a re-read row, each row and byte cap, each drop reason and the type of every body value of [events.md](events.md#the-record);
- the connection pool: a release closes the connection and returns once its backend has exited; a connection released mid-statement is closed and frees its slot; and the pool stays within a role connection limit equal to `maxConnections` (`internal/pg/pool_integration_test.go:185-255`).

The `internal/cli` integration specs use `NodeTimeout`, not `SpecTimeout`, because a spec timeout also covers the Ordered `BeforeAll`'s image pull and PostgreSQL start.

## E2E suites

Five suites (`Makefile:44`):

- `engine`: PostgreSQL 18.7, or 19.0 with `PG_MAJOR=19`, and an OpenTelemetry Collector with a file exporter in Docker through testcontainers, and the engine binary as a host process with `--config`, with no kind. The engine starts with a junk `PGPASSWORD` and `OTEL_EXPORTER_OTLP_ENDPOINT`, which must change nothing. The suite checks the names, kinds and attribute keys of CNPG's default metrics and of the self-metrics against a golden file (`test/e2e/engine/testdata/metrics.golden.json`), the exact resource attributes and the scope version, the export cadence and the group intervals, a query file edit and then a file that stops parsing (its last good version and the config generation stay), the recovery of `up`, the self-metrics that need no failure and the Go runtime metrics, an event query on a table the test writes to (each row reaches the collector once, with its event name, timestamp and body, and rows written during an engine restart shorter than `interval` + `tolerance` arrive after it), and a clean exit on SIGTERM.
- `admission`: every rule of the three policies, both outcomes, as the plugin's account, plus the tripwire on `spec.serviceAccountName`. It also checks the server-side apply pins the plugin relies on (a uid mismatch is Invalid, a stale resourceVersion or a gone object a Conflict), the match on `*.telemetry` accounts and not on a dashed name, denial messages that don't repeat the policy name, and that other users are left alone.
- `plugin`: every valid CRD fixture accepted and every invalid one rejected with its message (`test/e2e/plugin/crd_test.go`), the identity objects created with the Cluster and deleted with it, a missing or invalid exporter that leaves the sidecar idle or on its last configuration with no rollout, injection with no rollout on repeated reconciles, both connection modes, the sidecar's access (it can't log in as `postgres` in either mode, its token can't read the Cluster's Secrets, and the dedicated role is refused from another Pod), a ConfigMap edit exported within 60 s with no Pod restart and no rollout, the Role that follows a list change, the Cluster status, and resource attributes. It also checks the CNPG version under test, that CNPG records `SetStatusInCluster` and no reconciler hooks, that the plugin's self-metrics reach the collector, and that reconciles and a plugin rolling restart roll no instance (`test/e2e/plugin/environment_test.go`); the sidecar container (image from the image ConfigMap, `restartPolicy: Always`, security context and mounts per mode, no `kube-api-access` mount, no Pod token); a primary-only query exported by the primary alone; a deleted RoleBinding recreated with no Cluster edit and no rollout; a removed ConfigMap or query set revoked, its metrics stopped and its later edits ignored; a deleted `TelemetryExporter` that stops exports with no rollout and reads `missing` after the next reconcile; no seeded Secret value in `print-config`, the sidecar logs or the parity report; a rejected endpoint reported without its value; an empty `metric_mapping` kept on a `MetricQuerySet`, and an `EventQuerySet` added, edited and removed with no rollout, its events sent by the primary alone by default. The status-churn spec (status updates keep every series) takes its reconcile baseline after two equal readings at least two export intervals apart, and reports on every run, pass or fail, the per-Pod counters, the Cluster-owned objects that changed and the Clusters in every namespace. Cost: up to two minutes more, and a reconcile between the baseline's newest point and the first edit still shows as a difference.
- `collector-metrics`: the built-ins against CNPG's endpoint under the bracket rule of [engine.md](engine.md#built-in-cnpg_collector_-metrics), in each state listed there.
- `resilience`:
  - the primary's sidecar killed under pgbench: at most 5 s out of `-rw`, measured on the `-rw` EndpointSlice. Cost: the endpoint's propagation to clients isn't measured;
  - a failover with one plugin replica deleted and with one hard-killed: at most 30 s over a baseline failover. The hard-kill variant kills the plugin container twice, so the second kill leaves it in kubelet's crash back-off, deletes the primary while the container is down, and asserts that it was not ready at that moment;
  - the collector down for 10 minutes: each sidecar's median working set stays within 10% of its steady median, and exports come back within 20 s. The median is used because a sample every 15 s misses the peak of a collection; cost: a short spike goes unseen. The steady baseline is 10 minutes, as long as the outage window, with no wait for a plateau: with the collector up, the working set is a sawtooth of 10 to 15% over a few minutes, so a short baseline lands on whatever phase it catches, and a plateau wait never settles. The baseline starts after a 3-minute warm-up. Cost: 13 minutes before the outage per run. The spec also requires no sidecar restart;
  - the switchover bound of [engine.md](engine.md#snapshot);
  - three plugin rolling restarts and one certificate renewal with no failed hook call. A failed hook call is an error that CNPG returns to its reconcile; a stale connection that CNPG retries and wins within the same reconcile doesn't count. Cost: a rarer fault might pass;
  - a Pod delete whose `postgres` container stops within 60 s ([engine.md](engine.md#execution));
  - connection slots, in `password` and in `peer` mode: a Cluster with `max_connections` 25 and `reserved_connections` 8, and the sidecar's role with the privileges of `pg_use_reserved_connections` (through `inRoles` in `password` mode, a `GRANT` to `cnpg_metrics_exporter` in `peer` mode). A filler Pod takes every slot left to ordinary sessions. While PostgreSQL refuses the filler, at least four exports arrive, and each has `cnpg_collector_up` 1 and the primary-only metric (`test/e2e/resilience/connections_test.go`).

The four suites that need Kubernetes run against CNPG v1.30.2 and `main`, on one kind cluster per version, the two clusters in parallel (`make e2e-matrix`, lanes in `bin/lanes/<version>`). The `plugin` suite runs its `peer` and `password` modes one after the other: each mode is an `Ordered, Serial` container (`test/e2e/plugin/plugin_test.go:278-279`), and the Makefile starts no parallel Ginkgo processes. The Kubernetes 1.34 lane of [plugin.md](plugin.md#kubernetes-versions) is a third cluster. The `main` lane installs the operator manifest at the head of `cloudnative-pg/artifacts` `main` (`hack/dev-env.sh:20-26`), so it follows CNPG `main` as it moves; the source references of this design stay at `bc0889a`. `make e2e-matrix` runs PostgreSQL 18.7 on both lanes. PostgreSQL 19 runs on the `main` lane only, because CNPG 1.30.x supports PostgreSQL 15 to 18 (CNPG v1.30.2 `docs/src/supported_releases.md:92`): `make e2e-lane CNPG_VERSION=main PG_MAJOR=19`, or `make e2e-matrix E2E_MATRIX_CNPG=main PG_MAJOR=19`. A `PG_MAJOR=19` on the default matrix would reach the v1.30.2 lane too. The kind suites deploy the plugin with `hack/deploy.sh`, which needs `perl` on the host to compute a relative path, because macOS has no `realpath --relative-to`.

`make measure` runs the specs of `test/measure`, which write the resource numbers of [resources.md](../resources.md). Its per-row figures come from a benchmark, and its shutdown time from the `resilience` suite. No change has to pass them.

The `collector-metrics` suite must pass for the built-ins. The parity report of the `plugin` suite, which compares custom queries with CNPG's endpoint, stays informational and uses the same rule (`test/e2e/plugin/parity_e2e_test.go`).

## CI

GitHub Actions, with every action pinned by SHA and a `# vX.Y.Z` comment naming its release:

- build: binary and multi-arch image;
- test: unit and integration;
- lint: `go mod tidy -diff`, `golangci-lint config verify` and golangci-lint v2, actionlint, shellcheck on `hack/*.sh` and `test/pgtest/server.sh`, and `govulncheck` with the `e2e` and `integration` tags;
- the generate check: `make generate` leaves no diff.

Every workflow starts from `permissions: {}` and grants each job only what it needs, and none reads a repository secret. Every job has a timeout. No workflow uses `pull_request_target` or `workflow_run`, checkout never persists credentials, `run` scripts hold no `${{ }}` expression, and every `uses:` pinned by SHA ends with a `# vX.Y.Z` comment. Only `release.yml` pushes, and only from jobs that run after release-please has created a release; release-please bumps the minor version for an incompatible change while the version is 0.x. `e2e.yml` offers the Makefile's suites and CNPG versions. `test/policy` checks all of these rules (`test/policy/workflows_test.go`).

Images are built locally and loaded into kind with `kind load`; CI and e2e build them without pushing. A manually triggered e2e workflow builds the image, loads it into kind and runs one suite of the five, or `measure`, on CNPG v1.30.2 and `main` (`engine` without kind). It pushes nothing (`.github/workflows/e2e.yml`).

## Releases

A release workflow runs on pushes to `main`. release-please keeps a release PR with the next semantic version, derived from Conventional Commits, and the changelog. Merging it tags `vX.Y.Z`, creates the GitHub Release, and pushes the multi-arch image to the private package `ghcr.io/gabrosys/plugin-telemetry` as `X.Y.Z` and `X.Y`, with SBOM and provenance. The same job then sets up QEMU for arm64, runs the published arm64 image by digest with `version`, and fails unless the output is `plugin-telemetry <tag> go… linux/arm64`. It is the only workflow allowed to push or hold write permissions.
