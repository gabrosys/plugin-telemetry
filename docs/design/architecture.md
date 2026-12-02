# Architecture

## Components

```
cnpg-system namespace
  plugin Deployment ("operator" role, 2+ replicas)
    gRPC + mTLS from the CNPG operator
    Identity, Operator (SetStatusInCluster only), OperatorLifecycle (Pods)
    identity controller: per Cluster it writes ServiceAccount, Role, RoleBinding, token Secret

Cluster namespace
  TelemetryExporter      CR: OTLP connection and per-signal settings
  MetricQuerySet         CR, optional: metric query definitions
  ConfigMaps / Secrets   existing CNPG query definitions
  instance Pod
    postgres             CNPG instance manager, unchanged
    otel-metrics         sidecar ("instance" role)
      Kubernetes API: watches its Cluster, query ConfigMaps/Secrets, the CRs (dedicated read-only token)
      PostgreSQL: Unix socket, peer auth as cnpg_metrics_exporter (separate OS user)
      OTLP push -> collector
```

One Go binary and one image, on a distroless static base, with two subcommands, `operator` and `instance`. Both roles log JSON through cnpg-machinery's `log` package, with its standard flags, as CNPG does (`internal/cli/root.go:12-23`).

## How a Cluster opts in

The CRD reference is the Go types in `api/v1alpha1`, published as [crd-reference.md](../crd-reference.md).

```yaml
apiVersion: telemetry.gabrosys.github.io/v1alpha1
kind: TelemetryExporter
metadata:
  name: default
  namespace: app
spec:
  exporter:                           # the OTLP connection, shared by every signal
    endpoint: https://otel-collector.observability.svc:4318   # base URL; http/protobuf appends /v1/metrics
    protocol: http/protobuf           # default; grpc also supported (see engine.md, Export)
    timeout: 10s                      # per attempt
    headers: {name: otel-headers, key: headers}   # optional Secret key, OTEL_EXPORTER_OTLP_HEADERS format
    tls:
      ca: {secret: {name: otel-ca, key: ca.crt}}  # or configMap
      clientCertificate: {name: otel-client}      # optional kubernetes.io/tls Secret, for mTLS
  envFrom:                            # optional OTEL_EXPORTER_OTLP_* and OTEL_RESOURCE_ATTRIBUTES keys
    configMap: {name: otel-env}
  resourceLabels: [app.kubernetes.io/part-of]   # Cluster labels copied into resource attributes
  metrics:                            # metrics settings; another signal would get its own section
    interval: 30s                     # export interval
    defaultInterval: 30s              # else spec.monitoring.metricsQueriesTTL when at least 1s, else 30s
    useClusterMonitoring: true        # read spec.monitoring ConfigMaps/Secrets, as CNPG does
    querySets: [extra-queries]        # optional MetricQuerySet names
    groups:
    - name: fast
      interval: 10s
      queries: [pg_stat_replication, "backends*"]
    - name: slow
      interval: 5m
      queries: [pg_database]
    limits:
      queryTimeout: 10s
      maxSeriesPerQuery: 10000
      maxSeriesTotal: 50000
      maxDatabases: 50
    exclude:
      queries: [pg_settings]          # never planned, so the SQL never runs
      databases: [scratch_*]
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
spec:
  plugins:
  - name: telemetry.gabrosys.github.io
    parameters:
      exporter: default               # optional; default when omitted
      auth: peer                      # peer (default) | password, see Sidecar access
      passwordSecret: otel-monitor    # password mode only
      sidecarCPU: 50m                 # optional; requests = limits; 50m when omitted
      sidecarMemory: 96Mi             # optional; requests = limits; 96Mi when omitted
```

How the settings are split:

- The `TelemetryExporter` holds only runtime settings, which the sidecar reads and reloads live.
- One `TelemetryExporter` holds what every signal shares (the OTLP connection, `envFrom`, resource attributes) and one section per signal, `spec.metrics` today. Query definitions get a kind per signal that has them: `MetricQuerySet` for metrics. A logs or traces section, or a kind of its own, comes only with a design for that signal. The field names follow the engine's settings file, which takes `endpoint`, `compression`, `timeout`, the TLS files and `interval` from the OTLP metric exporter and periodic reader of the OTel declarative configuration (opentelemetry-configuration v1.2.0, `internal/settings/settings.go:81-85`). `exporter.endpoint` is a base URL, and there is no log level, so the sidecar logs at `info`. Cost: a wrong layout means a new API version.
- What shapes the Pod is in the Cluster's plugin parameters, so it changes only through a deliberate Cluster edit, which CNPG rolls out like any other spec change. That covers the resources, and also the connection mode and the password Secret, because the mode sets the sidecar's `runAsUser`.

`MetricQuerySet.spec.queries` holds query definitions in the CNPG format: the same field names, types and meanings as the ConfigMap YAML, both mapping spellings included, as a structured schema so Kubernetes validates them when they are applied. The sidecar reads `spec.queries` from the unstructured object, so an empty `metric_mapping` keeps CNPG's meaning. Cost: the CRDs are generated with `crd:allowDangerousTypes=true` for the float mappings.

Both CRs are namespaced and live in the Cluster's namespace. One `TelemetryExporter` can serve every Cluster in that namespace.

## CNPG-I surface

- Identity declares `TYPE_LIFECYCLE_SERVICE` and `TYPE_OPERATOR_SERVICE`, the latter offering only `SetStatusInCluster` (`internal/operator/identity.go:36-51`, `internal/operator/status.go:61-69`). It declares no reconciler hooks, no `TYPE_INSTANCE_SIDECAR_INJECTION` and no `TYPE_METRICS`. CNPG calls lifecycle hooks without the injection capability (CNPG v1.30.2 `internal/cnpi/plugin/client/lifecycle.go:80-97`).
- OperatorLifecycle, for Pods, on CREATE and EVALUATE (`internal/operator/lifecycle.go:52-65`).
  - The patch adds the sidecar container and its volumes, and nothing else (`internal/podpatch/podpatch.go:18-49`). It is the JSON diff of the Pod before and after (`internal/operator/lifecycle.go:194-222`).
  - The patch depends only on the Cluster (its name and plugin parameters), the Pod, and the plugin's sidecar image setting ([plugin.md](plugin.md#sidecar-image-and-upgrades)). It never depends on the `TelemetryExporter` or the query sources, because EVALUATE rebuilds the Pod from the Cluster and compares it with the stored spec (CNPG `main` `pkg/specs/pods.go:500-523`, `internal/controller/cluster_upgrade.go:679-735`). Any dependency on a CR would turn a CR typo or deletion into a rolling restart.
  - The sidecar is injected whenever the plugin is enabled for the Cluster. Creating, editing or deleting CRs never restarts a Pod. An invalid `auth`, a missing sidecar image, or a peer-mode Pod without the `scratch-data` volume gives an empty patch and an error log, never a failed call. Only a request that doesn't decode fails, with InvalidArgument (`internal/operator/lifecycle.go:95-105,129-192`).
  - The sidecar runs `instance` with no flags, which means Kubernetes mode, and reads the connection mode from the `auth` parameter, so the container's arguments are the same in both modes. Cost: while an `auth` edit rolls the instances, each old sidecar loses metrics until CNPG replaces its Pod.
  - A missing `TelemetryExporter` stops the pipeline, the sidecar's self-metrics included, so an idle sidecar can say why only in its logs. Deleting the exporter is how a user stops exports without a rollout. An invalid one keeps the configuration in force, or leaves the sidecar idle when there is none. The sidecar starts on its own once the CR is valid.
- The identity controller is the only writer of a Cluster's identity objects. CNPG offers reconciler hooks at fixed points of a Cluster reconcile, but the plugin doesn't use them: they would run only when CNPG reconciles, and CNPG watches none of the plugin's CRDs or identity objects, so the controller has to exist anyway. It runs in each plugin replica and reconciles a Cluster when:
  - its generation changes, or it is created or deleted;
  - a `TelemetryExporter` that the Cluster's `exporter` parameter names is created, deleted or changes generation;
  - one of its four objects is updated or deleted. Creates are filtered out, so the plugin's own creates don't re-trigger the Cluster before its cache holds them (`internal/operator/controller.go:30-34,122-138`).

  It skips a Cluster being deleted. It ensures the identity of a Cluster that enables the plugin, and removes it when the plugin entry is gone, disabled or has an invalid `auth` (`internal/operator/controller.go:74-119,172-198`). An invalid `auth` removes the identity because no sidecar is injected then. Cost: an `auth` typo removes the identity until it is fixed, and the `pending` identity keeps CNPG's 5 s poll. The controller works from the cache alone ([Sidecar access](#sidecar-access)). An object in the way is retried after 5 s, and any other error goes back to the workqueue, whose back-off retries it (`internal/operator/controller.go:47-72`). With no leader election, every replica runs it. When two replicas race on one object, the loser's create or apply fails, the controller treats that as in the way, and the retry 5 s later finds the winner's write in its cache.
  - Nothing makes the identity exist before CNPG creates the first Pod. The token volume is optional and the sidecar waits for its token file, polling every 5 s (`internal/podpatch/podpatch.go:32-38`, `internal/kubesource/source.go:185-203`), so the Pod starts and the sidecar idles until kubelet delivers the token, about a minute after the Secret appears (measured on kind, [Sidecar access](#sidecar-access)).
- Operator `SetStatusInCluster` runs at the end of a Cluster reconcile that completed (CNPG v1.30.2 `internal/controller/plugins.go:116-130`). It returns a deterministic JSON object, with no timestamps or version, computed from the plugin's cache alone (`internal/operator/status.go:127-174`):
  - `exporter`: the exporter in use;
  - `exporterState`: `ok`, `missing` or `invalid`;
  - `message`: the first line of the error when the exporter is invalid;
  - `identity`: `ready` once the four objects are in the plugin's cache and the token Secret has `data.token`, else `pending`;
  - `problems`, sorted: what the Cluster spec lacks for the connection mode, the parameter problems of [Sidecar container](#sidecar-container) (an invalid `auth` is one of them), and one line per identity object that isn't ready or is in the way ([Sidecar access](#sidecar-access)).

  The plugin checks the exporter without reading Secrets. So an exporter that fails only on Secret content (bad `envFrom` keys, or a missing CA, client certificate, headers or password Secret) shows `ok`, and the sidecar logs the failure. A missing `MetricQuerySet` is not reported either: like a missing ConfigMap it is a warning, in the sidecar's logs. Errors inside the sidecar (query sources that don't parse, export failures, 403s) are visible in its self-metrics and logs only, because the sidecar has no write access.
- The status polling rule. CNPG v1.30.2 requeues the Cluster every 5 s whenever `SetStatusInCluster` returns a status, changed or not, and doesn't requeue when every plugin returns an empty one (CNPG v1.30.2 `internal/controller/plugins.go:69-71,92-93`). The plugin returns NoOp for an unchanged status that is healthy (exporter `ok`, identity `ready`), and for an unchanged status whose exporter is `missing`, whatever the identity. It returns the status whenever it changed, and every time while the exporter is `invalid`, or the identity is `pending` with an exporter that isn't `missing`, so a fix shows within seconds; the `plugin` suite requires `ok` within 30 s of the exporter becoming valid (`internal/operator/status.go:71-125`).
  - Cost: a status shows a re-created exporter only at CNPG's next reconcile, which the exporter's creation doesn't trigger, and a healthy exporter broken by a CR edit shows in the status only at the next reconcile. With the exporter missing, an identity that turns `ready` shows only at CNPG's next reconcile. Exports and the identity react at once, through the sidecar's watches and the identity controller, and the sidecar logs a broken exporter at once.
  - A poll reads only the cache, so a `pending` identity costs no API request.
  - Another plugin on the same Cluster that returns a status keeps the 5 s requeue going whatever this plugin answers.

## Sidecar access

### PostgreSQL

There are two connection modes, chosen per Cluster with the `auth` plugin parameter. Both log in only to a read-only monitoring role.

| | `peer` (default) | `password` |
|---|---|---|
| Use it on | Vanilla Kubernetes | Any platform, including OpenShift, where Pods run with UIDs assigned at random |
| Database role | `cnpg_metrics_exporter`: `pg_monitor` only, no password, created by CNPG 1.29.1 and later | A dedicated role with `pg_monitor` only, which the user declares in `spec.managed.roles` with a password Secret |
| Connection | Unix socket, through a read-only subPath mount of `/controller/run`, with peer authentication | TCP to `127.0.0.1`, with a SCRAM password |
| Sidecar OS user | A fixed UID different from the `postgres` container's, which must exist in the operand image's `/etc/passwd`: 65534, `nobody` | Inherited from the Pod; the plugin doesn't set it |
| What the user adds to the Cluster | One `spec.postgresql.pg_ident` line: `cnpg_metrics_exporter nobody cnpg_metrics_exporter` | The managed role, plus `spec.postgresql.pg_hba` lines that allow the role only from `127.0.0.1` and `::1` and reject it from anywhere else. On CNPG v1.31.0-rc1 and `main`, also a grant of `CONNECT` on the databases the sidecar reads, since new databases no longer grant it to `PUBLIC` (v1.31.0-rc1 `docs/src/installation_upgrade.md:381-405`; [runbook.md](../runbook.md#password-mode)) |
| Why this mode | No secret anywhere | On OpenShift, CRI-O writes only each container's own random UID into that container's `/etc/passwd`. PostgreSQL can't resolve a different sidecar UID, so peer authentication fails |

The plugin can't add the `pg_ident` line, the `pg_hba` lines or the managed role itself, because CNPG never calls plugins to change a Cluster. The user adds them. The plugin sees the Cluster spec in every request, so its status reports when they are missing. A missing `CONNECT` grant lives in the catalog, not in the spec, so only the sidecar's `gather facts` error shows it.

Both modes were measured on kind, on CNPG v1.30.1 and `main`, and the `plugin` suite keeps checking them on the pinned system image (`Makefile:37-38`):

- `nobody:x:65534` exists in the `postgresql:18.7` and `postgresql:19.0` minimal, standard and system images. This was checked once per version; the suite runs the system image.
- The map in the `pg_ident` line has to be `cnpg_metrics_exporter`, not `local`. CNPG's first fixed `pg_hba` line, `local all cnpg_metrics_exporter peer map=cnpg_metrics_exporter`, comes before `local all all peer map=local`, and the fixed entry of the `cnpg_metrics_exporter` map covers only the instance manager's OS user (CNPG v1.30.2 `pkg/postgres/configuration.go:102-103,148`).
- The instance manager creates the socket directory `/controller/run` with mode 0700, but only when it is missing (CNPG v1.30.2 `pkg/management/postgres/instance.go:541-544`). The sidecar's read-only subPath mount makes kubelet create the directory first, with the volume's mode: `drwxrwsrwx root:26`, no sticky bit. Peer mode depends on that kubelet behaviour. The `plugin` suite on `main` would catch a CNPG change that tightens the directory.
- The sidecar is refused as `postgres` with SQLSTATE 28000 ("Peer authentication failed"); `pg_ls_waldir()` and `pg_ls_archive_statusdir()` work with `pg_monitor` alone.
- In password mode the sidecar inherits the Pod's UID 26, which `local all all peer map=local` maps to the superuser. That is safe only because password mode never mounts the socket. The same role is refused from another Pod by the `reject` line (SQLSTATE 28000, "pg_hba.conf rejects connection").

Connection and transaction settings, in both modes. The startup packet sets `search_path=pg_catalog, public, pg_temp`, `standard_conforming_strings=on` and `application_name=cnpg_otel_engine`; the connection string also sets every key pgx would otherwise take from `$HOME` (`internal/pg/config.go:106-107,186-208`). Every run and every facts round opens a read-only transaction. Its first statement sets, for that transaction only, `statement_timeout` to the query timeout, `lock_timeout` to 1s by default, `idle_in_transaction_session_timeout` to twice the query timeout, `jit=off` and `max_parallel_workers_per_gather=0`, and reads `rolsuper` of the session role (`internal/pg/config.go:115-133`). Nothing else is set on the session, so `pg_settings` shows the server's values. A query that reads `pg_settings` or `pg_show_all_settings` skips the limits, runs after a bare `rolsuper` check, and is bounded by the cancel request that the connection sends at the run deadline (`internal/executor/executor.go:146-179`, `internal/queries/define.go:93-95`). Connections never use TLS (`sslmode=disable`, `internal/pg/config.go:201`): a peer connection stays on the Unix socket and a password connection on the loopback address, so the role's `pg_hba` lines must be `host`, not `hostssl`.

pgx reads 25 `PG*` variables and files under `$HOME`, and nothing turns that off. So every `instance` command that connects clears the `PG*` variables, and every `OTEL_` variable for the exporter, before anything connects. The connection string sets every key pgx would otherwise take from `$HOME`, and connecting fails while a `PG*` variable is still set. Parse errors leave out the connection string, because pgx keeps the password in it.

### Kubernetes

- The sidecar uses its own token, mounted at `/var/run/secrets/telemetry.gabrosys.github.io/serviceaccount`. It does not get the Pod's token: it never copies the `kube-api-access` mount, and on every CNPG version it masks the default token path with an empty read-only mount. The ServiceAccount admission plugin skips any container that already mounts that path (Kubernetes v1.37.0 `plugin/pkg/admission/serviceaccount/admission.go:446-459`).
- Token delivery: a Secret `<cluster>.telemetry-token` of type `kubernetes.io/service-account-token`, which the plugin creates per Cluster and the sidecar mounts as an optional Secret volume. Measured on kind:
  - deleting the Secret revokes the token at once for a cold cache, and within about 7 s otherwise; the file leaves the sidecar within 5-6 s;
  - a recreated Secret works in the sidecar again after 58-63 s, almost all of it kubelet's volume sync;
  - while the Secret is missing the Pod keeps running, ready, with the same UID.

  The plugin does not use short-lived TokenRequest tokens: their minimum lifetime is 10 minutes, a refreshed token takes 63-69 s to reach the sidecar, and the plugin would need a refresh loop plus leader election across its replicas.
- TokenRequest is closed. The plugin never makes one, its ClusterRole doesn't grant `serviceaccounts/token`, and the first admission policy denies every `serviceaccounts/token` CREATE from the plugin's account, so it holds even if a later ClusterRole edit grants it (`config/admission-policy.yaml:13-16,41-46`; the `admission` suite sends a real TokenRequest on kind).
- A token Secret lets the plugin obtain a token for any ServiceAccount in a namespace where it can create token Secrets. The first admission policy limits the Secrets and ServiceAccounts it writes to `*.telemetry` accounts and their `-token` Secrets. A second one limits the Roles and RoleBindings it writes: `*.telemetry` names, named get, list and watch rules only, and a binding from `<x>.telemetry` to the Role and the ServiceAccount of that name. A third one reserves `*.telemetry` Pooler names ([security.md](security.md#admission-policies)).
- The Role grants get, list and watch on the objects `clusterconfig.References` lists, and nothing else. The sidecar watches the same list, so the grants and the watches can't drift; a wrong list is wrong in both alike:
  - its Cluster and its `TelemetryExporter`, by name even while the exporter doesn't exist;
  - the `spec.monitoring` ConfigMaps and Secrets, `cnpg-default-monitoring` included, unless `metrics.useClusterMonitoring` is false;
  - the `MetricQuerySet` objects in `metrics.querySets`;
  - the headers Secret, the TLS CA Secret or ConfigMap, the client certificate Secret, and the `envFrom` ConfigMap and Secret;
  - in password mode, the password Secret.

  Each list is sorted, deduplicated and stripped of empty names, and a kind with no names gets no rule, because an empty `resourceNames` or an empty name grants every name. The Role names objects that don't exist yet, so a ConfigMap applied after its Cluster loads when it appears. Because it names each object, the sidecar's list and watch requests carry a `metadata.name` field selector (Kubernetes RBAC docs).
- Identity names. The ServiceAccount, Role and RoleBinding of Cluster `<c>` are named `<c>.telemetry`, and the token Secret `<c>.telemetry-token` (`internal/metadata/metadata.go:31-42`). CNPG names a Cluster's own ServiceAccount, Role and RoleBinding after the Cluster, and a Pooler's after the Pooler. A Cluster name is a DNS-1035 label of at most 50 characters (CNPG v1.30.2 `internal/webhook/v1/cluster_webhook.go:1839-1852`), so it never holds a dot and no Cluster can take an identity name. CNPG's CRD pattern rejects a dot in `spec.serviceAccountName` on Clusters and Poolers (CNPG v1.30.2 `config/crd/bases/postgresql.cnpg.io_clusters.yaml:6061`, `config/crd/bases/postgresql.cnpg.io_poolers.yaml:482`), so no Cluster can run as an identity account either, and a tripwire spec of the `admission` suite fails if CNPG relaxes the pattern (`test/e2e/admission/admission_test.go:721`). A Pooler name may hold a dot, and CNPG creates a Pooler's ServiceAccount and Role before its Service (CNPG v1.30.2 `internal/controller/pooler_update.go:47-61`), so the third admission policy denies creating a Pooler named `*.telemetry`. With these names the plugin needs no back-off and no collision detection.
- The plugin never adopts an object it didn't create, and it works from its cache alone (`internal/identity/ensure.go:45-94`):
  - the cache holds only objects with the managed-by label, so an object without it is invisible to the plugin. An object the cache lacks is created with a plain create, and `AlreadyExists` means another owner holds the name, or another replica has just created the object and the retry finds it in the cache. An object is updated by apply only once it carries the label. Cost: a stranger's object of the same name keeps the Cluster `pending` until the user deletes it;
  - an object the cache holds and that differs from the desired one is applied with server-side apply, pinned to its cached uid and resourceVersion, so a stored copy that changed since the cache read gives a Conflict instead of an overwrite;
  - a cached token Secret of another type or for another account, and a cached RoleBinding that refers to another role, are never written, and the token Secret is never deleted either (`internal/identity/ensure.go:187-210`).

  Each of these is in the way: the controller logs it once and retries every 5 s ([CNPG-I surface](#cnpg-i-surface)). For the first and the third, the status reports `identity: pending` with one problem line per object, and the user deletes the object in the way. A Conflict leaves `identity: ready` with no line, and the retry applies over the new copy once the cache holds it (`internal/identity/ensure.go:80-85,138-163`).

### Filesystem

No PGDATA, and a read-only root filesystem. The engine reads its configuration through the Kubernetes API in memory ([configuration.md](configuration.md#virtual-sources)), so no Secret touches a disk and the Pod patch carries no configuration volume. Cost: moving to mounted files would change the Pod patch and roll every instance once.

## Sidecar container

- A native sidecar: an init container with `restartPolicy: Always`.
- No startup, readiness or liveness probe. Kubernetes counts every sidecar in Pod readiness, so a probe that depends on PostgreSQL or the collector would take the primary out of the `-rw` Service.
- A `restricted` security context:
  - `runAsNonRoot`; in peer mode `runAsUser` is set to 65534, and in password mode it is left unset;
  - no privilege escalation;
  - all capabilities dropped;
  - seccomp `RuntimeDefault`;
  - read-only root filesystem.
- Resources come from the Cluster's plugin parameters, with requests equal to limits so a Guaranteed Pod stays Guaranteed. The defaults are in [performance.md](performance.md#default-sidecar-resources), and the floors are 10m CPU and 32Mi memory.
- Invalid plugin parameters:
  - an invalid `sidecarCPU` or `sidecarMemory` (it doesn't parse, it's below its floor, or it's unitless memory such as `"64"`, which means 64 bytes) falls back to that key's default, and the plugin logs an error and lists it in the Cluster status; so a typo on a Cluster running the defaults changes nothing in the Pod;
  - an invalid `auth` means no sidecar, because any fallback would guess the mode;
  - unknown keys are ignored with a warning, so an older plugin replica tolerates a newer parameter during a rolling update.
- The process sets the Go soft memory limit to 80% of the cgroup v2 `memory.max` (`internal/memlimit/memlimit.go`). It sets none when `GOMEMLIMIT` is set, which the Go runtime then applies, or when there is no cgroup v2 limit, as on a cgroup v1 node. Go 1.25 or later is required, so that `GOMAXPROCS` follows the CPU limit.
- The image is referenced by digest, with pull policy `IfNotPresent`, so a node that already holds the digest doesn't pull it. An image loaded with `kind load` has no `<repo>@sha256:<digest>` name on the node, and kubelet would try to pull it. `hack/kind-image-ref.sh` adds that name on every node with `ctr images tag`, and `make deploy` writes the digest into the deploy overlay, so dev and e2e still push nothing.
- Env holds only values fixed for the Pod's lifetime: `POD_NAME`, `POD_UID`, `NODE_NAME` and `NAMESPACE` from the downward API, and `CLUSTER_NAME` (`internal/podpatch/podpatch.go:84-88`). The patch already carries all of them, so a new use of one of them doesn't change the patch or roll every instance.
