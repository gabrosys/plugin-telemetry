# Testing and CI

Tests come first for every behaviour. The tests use Ginkgo and Gomega, and a Makefile drives them.

## Unit tests

- parser and validation, with golden files from CNPG's default queries at v1.30.1 and `main`, plus CNPG's own parser test cases;
- conversions and histograms;
- the scheduler, with a fake clock;
- snapshot and start-time logic;
- Pod patch golden files;
- Role generation;
- reload;
- a description on every CRD property. The test reads the generated CRD YAML, so it also covers schema-only properties that no Go comment produces. It checks named properties only: an array item or a map value is described by the field that holds it, and `crd-ref-docs` renders no per-element text anyway.

The YAML parser is also fuzzed.

## Integration tests

testcontainers-go with `ghcr.io/cloudnative-pg/postgresql:18.7` in a generic container, since the image has no entrypoint; build tag `integration`, run by `make test-integration` and the CI `test` job:

- the default queries under a `pg_monitor`-only role;
- statement and lock timeouts, the row and series caps, and read-only sessions;
- type conversions;
- the `pg_ls_*` permissions and the built-in queries against PostgreSQL 18;
- the connection pool: a release closes the connection and returns once its backend has exited; a connection released mid-statement is closed and frees its slot; and the pool stays within a role connection limit equal to `maxConnections` (`internal/pg/pool_integration_test.go:185-256`).

The `internal/cli` integration specs use `NodeTimeout`, not `SpecTimeout`, because a spec timeout also covers the Ordered `BeforeAll`'s image pull and PostgreSQL start.

## E2E suites

Five suites (`Makefile:36`):

- `engine`: PostgreSQL 18.7, an OpenTelemetry Collector with a file exporter, and the engine binary, in Docker, with no kind. It checks the cadence, a query file edit and the recovery of `up`.
- `admission`: every rule of the three policies, both outcomes, as the plugin's account, plus the tripwire on `spec.serviceAccountName`.
- `plugin`: every valid CRD fixture accepted and every invalid one rejected with its message (`test/e2e/plugin/crd_test.go`), the identity objects created with the Cluster and deleted with it, a missing or invalid exporter that leaves the sidecar idle or on its last configuration with no rollout, injection with no rollout on repeated reconciles, both connection modes, the sidecar's access (it can't log in as `postgres` in either mode, its token can't read the Cluster's Secrets, and the dedicated role is refused from another Pod), a ConfigMap edit exported within 60 s with no Pod restart and no rollout, the Role that follows a list change, the Cluster status, and resource attributes. The status-churn spec (status updates keep every series) takes its reconcile baseline after two equal readings at least two export intervals apart, and on any failure reports the per-Pod counters, the Cluster-owned objects that changed and the Clusters in every namespace. Cost: up to two minutes more, and a reconcile between the baseline's newest point and the first edit still shows as a difference.
- `collector-metrics`: the built-ins against CNPG's endpoint under the bracket rule of [engine.md](engine.md#built-in-cnpg_collector_-metrics), in each state listed there.
- `resilience`:
  - the primary's sidecar killed under pgbench: at most 5 s out of `-rw`, measured on the `-rw` EndpointSlice. Cost: the endpoint's propagation to clients isn't measured;
  - a failover with one plugin replica deleted and with one hard-killed: at most 30 s over a baseline failover;
  - the collector down for 10 minutes: each sidecar's median working set stays within 10% of its steady median, and exports come back within 20 s. The median is used because a sample every 15 s misses the peak of a collection; cost: a short spike goes unseen. The steady baseline is 10 minutes, as long as the outage window, with no wait for a plateau: with the collector up, the working set is a sawtooth of 10 to 15% over a few minutes, so a short baseline lands on whatever phase it catches, and a plateau wait never settles. Cost: 10 minutes of baseline per run;
  - the switchover bound of [engine.md](engine.md#snapshot);
  - three plugin rolling restarts and one certificate renewal with no failed hook call. A failed hook call is an error that CNPG returns to its reconcile; a stale connection that CNPG retries and wins within the same reconcile doesn't count. Cost: a rarer fault might pass;
  - a Pod delete that finishes within 60 s ([engine.md](engine.md#execution)).

The four suites that need Kubernetes run against CNPG v1.30.1 and `main`, on one kind cluster per version, the two clusters in parallel (`make e2e-matrix`, lanes in `bin/lanes/<version>`). The `plugin` suite runs its `peer` and `password` modes one after the other: each mode is an `Ordered, Serial` container (`test/e2e/plugin/plugin_test.go:277-278`), and the Makefile starts no parallel Ginkgo processes. The Kubernetes 1.34 lane of [plugin.md](plugin.md#kubernetes-versions) is a third cluster.

`make measure` runs the specs of `test/measure`, which write the numbers of [resources.md](../resources.md). No change has to pass it.

The `collector-metrics` suite must pass for the built-ins. The parity report of the `plugin` suite, which compares custom queries with CNPG's endpoint, stays informational and uses the same rule (`test/e2e/plugin/parity_e2e_test.go`).

## CI

GitHub Actions, with every action pinned by SHA:

- build: binary and multi-arch image;
- test: unit and integration;
- lint: golangci-lint v2 and `govulncheck`;
- the generate check: `make generate` leaves no diff.

Every workflow starts from `permissions: {}` and grants each job only what it needs, and none reads a repository secret.

Images are built locally and loaded into kind with `kind load`; CI and e2e build them without pushing. A manually triggered e2e workflow builds the image, loads it into kind and runs one suite of the five on CNPG v1.30.1 and `main` (`engine` without kind). It pushes nothing (`.github/workflows/e2e.yml`).

## Releases

A release workflow runs on pushes to `main`. release-please keeps a release PR with the next semantic version, derived from Conventional Commits, and the changelog. Merging it tags `vX.Y.Z`, creates the GitHub Release, and pushes the multi-arch image to the private package `ghcr.io/gabrosys/plugin-telemetry` as `X.Y.Z` and `X.Y`, with SBOM and provenance. It is the only workflow allowed to push or hold write permissions.
