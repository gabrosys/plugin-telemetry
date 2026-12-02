# Runbook

Run every command from the repository root, and run all blocks in one shell, because later blocks use variables that earlier ones set. Set these two variables. Set `CLUSTER` again for each Cluster you opt in.

```bash
NS=app        # namespace of the Cluster and its TelemetryExporter
CLUSTER=pg    # the Cluster you opt in
```

The commands use your current kubectl context and never pass `--context`. Check it before you start.

```bash
kubectl config current-context
```

The plugin runs in `cnpg-system`, and the example collector in `otel`. Those two names are fixed by `config/` and `docs/examples/collector.yaml`.

## 1. What you need

- Kubernetes 1.34 to 1.37.
- CloudNativePG v1.30.2 and `main`.
- PostgreSQL 18 or 19. PostgreSQL 19 needs CloudNativePG `main`: CloudNativePG 1.30 supports PostgreSQL 15 to 18.
- cert-manager. It is tested with v1.21.3. The plugin's gRPC server uses mutual TLS with certificates from it.
- Docker, to build the plugin image, and `make`.
- `kubectl`. `make dev-up` also downloads one to `bin/kubectl-v1.37.2`.
- An OTLP collector that the instance Pods can reach, over HTTP (4318) or gRPC (4317). HTTP is the default. With gRPC, each sidecar stays on one collector Pod, so set `max_connection_age` on the collector gateway to spread them: in the `otlp` receiver, under `protocols.grpc`, set `keepalive.server_parameters.max_connection_age`.

For a local try, `make dev-up` creates a kind cluster with cert-manager and CloudNativePG. Set `CNPG_VERSION` (`v1.30.2` or `main`) and `KIND_CLUSTER` to any name; the Makefile's default is `plugin-telemetry-v1-30-2` for v1.30.2 and `plugin-telemetry-main` for `main`. The kind commands below pass both. Point kubectl at the cluster afterwards.

```bash
KIND_CLUSTER=plugin-telemetry-v1-30-2
CNPG_VERSION=v1.30.2
make dev-up KIND_CLUSTER=${KIND_CLUSTER:?set KIND_CLUSTER, see section 1} CNPG_VERSION=${CNPG_VERSION:?set CNPG_VERSION, see section 1}
kubectl config use-context kind-${KIND_CLUSTER:?set KIND_CLUSTER, see section 1}
```

If you have no collector, apply the example one. It receives OTLP and logs every metric and event it gets.

```bash
kubectl apply -f docs/examples/collector.yaml
kubectl rollout status deployment/collector -n otel --timeout=180s
```

Its endpoints are `http://collector.otel.svc:4318` and `http://collector.otel.svc:4317`.

## 2. Build the image

The image package on ghcr is private, so you build the image and put it where your nodes can pull it. The plugin and the sidecar are one image. The plugin pins it by digest, and a tag is refused. Both steps below end with the digest reference in `bin/image-ref`. The next section reads it from there.

On kind, `make kind-load` builds the image, loads it into the cluster and writes the reference. It also runs `make dev-up`, which re-applies cert-manager and CloudNativePG onto that cluster at the versions the Makefile pins (cert-manager v1.21.3, CloudNativePG v1.30.2 unless `CNPG_VERSION` says otherwise), and it pre-pulls the collector image on the nodes. Pass the same `KIND_CLUSTER` and `CNPG_VERSION` as for `make dev-up`. kind may print `not yet present on node ... loading` even for an unchanged image, which is harmless.

```bash
make kind-load KIND_CLUSTER=${KIND_CLUSTER:?set KIND_CLUSTER, see section 1} CNPG_VERSION=${CNPG_VERSION:?set CNPG_VERSION, see section 1}
cat bin/image-ref
```

On any other cluster, build for your platform, push to a registry your nodes can pull from, and record the digest the registry reports.

```bash
IMG=registry.example.com/team/plugin-telemetry:v0.5.0
make image IMG=$IMG
docker push $IMG
mkdir -p bin
echo "${IMG%:*}@$(docker buildx imagetools inspect $IMG | awk '/^Digest:/ {print $2}')" > bin/image-ref
cat bin/image-ref
```

The nodes' architecture must match the platform you built for. The instance Pods pull the image too, in the Cluster's namespace. If your registry needs credentials, give them to both the plugin's Pods and your Cluster's Pods.

## 3. Install the plugin

Apply the CRDs first and wait until the API server serves them.

```bash
kubectl apply --server-side -k config/crd
kubectl wait --for=condition=Established \
  crd/metricquerysets.telemetry.gabrosys.github.io \
  crd/eventquerysets.telemetry.gabrosys.github.io \
  crd/telemetryexporters.telemetry.gabrosys.github.io --timeout=60s
```

Apply the admission policies next, so they are in place before the plugin starts ([security.md](security.md#the-admission-policies)).

```bash
kubectl apply --server-side -f config/admission-policy.yaml
```

Then write a kustomization that points at `config/`, pins the plugin image, and sets the image that the plugin injects as the sidecar. The `bin/` directory is not tracked by git.

```bash
mkdir -p bin/install
IMAGE_REF=$(cat bin/image-ref)
cat > bin/install/kustomization.yaml <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../config
images:
  - name: ghcr.io/gabrosys/plugin-telemetry
    newName: ${IMAGE_REF%@*}
    digest: ${IMAGE_REF#*@}
configMapGenerator:
  - name: telemetry-sidecar-image
    namespace: cnpg-system
    behavior: replace
    literals:
      - image=$IMAGE_REF
generatorOptions:
  disableNameSuffixHash: true
EOF
kubectl apply --server-side -k bin/install
```

Wait for the certificates and the rollout. The plugin serves only after it holds a valid sidecar image and its caches have synced, so a Pod that is ready can reach the API server.

```bash
kubectl wait --for=condition=Ready certificate --all -n cnpg-system --timeout=120s
kubectl rollout status deployment/plugin-telemetry -n cnpg-system --timeout=180s
```

Then annotate the plugin's Service. CloudNativePG reads a plugin's capabilities only when it builds its connection to it. An event on the Service makes it build one again. Without this, CloudNativePG can keep the old capabilities for up to about 10 hours.

```bash
IMAGE_REF=$(cat bin/image-ref)
kubectl annotate service -n cnpg-system plugin-telemetry \
  "telemetry.gabrosys.github.io/image=$IMAGE_REF" --overwrite
```

### The plugin's own metrics (optional)

The plugin exports its own metrics over OTLP/HTTP when it gets `--metrics-endpoint`, a base URL like `exporter.endpoint`, every 30 s by default (`--metrics-interval`). The base manifests leave it unset. To set it, add a patch to the kustomization and apply it again. Run the `cat >>` command once: it appends a `patches:` key, and a second run makes the key a duplicate.

```bash
cat >> bin/install/kustomization.yaml <<'EOF'
patches:
  - target:
      kind: Deployment
      name: plugin-telemetry
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: --metrics-endpoint=http://collector.otel.svc:4318
EOF
kubectl apply --server-side -k bin/install
kubectl rollout status deployment/plugin-telemetry -n cnpg-system --timeout=180s
```

Use your collector's address instead of `collector.otel.svc:4318`. The metrics are the "Plugin" table in [self-metrics.md](self-metrics.md). They are hook and identity counters that arrive after the plugin has reconciled a Cluster or served a hook call, so in a Kubernetes cluster with no CloudNativePG Cluster nothing arrives, and that is not an error.

## 4. Send a Cluster's metrics

The Cluster and the TelemetryExporter live in the same namespace. Create the namespace and the TelemetryExporter first. `default` is the name a Cluster uses when it sets no `exporter` parameter. One TelemetryExporter can serve every Cluster in the namespace.

```bash
NS=${NS:?set NS, see the top}
CLUSTER=${CLUSTER:?set CLUSTER, see the top}
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f - <<EOF
apiVersion: telemetry.gabrosys.github.io/v1alpha1
kind: TelemetryExporter
metadata:
  name: default
  namespace: $NS
spec:
  exporter:
    endpoint: http://collector.otel.svc:4318
EOF
```

`endpoint` is the collector's base URL. For `http/protobuf`, the default protocol, the sidecar appends `/v1/metrics`. An `http://` endpoint is plaintext. The sidecar doesn't set `k8s.cluster.name`; to name the Kubernetes cluster in your backend, set it in `spec.resourceAttributes`. Every other field is in [crd-reference.md](crd-reference.md). The sidecar exports every 30 s unless `spec.metrics.interval` says otherwise.

A Cluster opts in with an entry in `spec.plugins`. The sidecar logs in to PostgreSQL as a read-only monitoring role, in one of two modes that you choose per Cluster with the `auth` parameter. The plugin cannot change a Cluster's PostgreSQL settings, so you add the lines each mode needs yourself. When the Cluster lacks them, its plugin status says so ([section 5](#5-check-that-it-works)).

Adding the plugin to a Cluster that already runs rolls its instances once, because the sidecar joins the Pod. Changing `pg_ident` or `pg_hba` reloads PostgreSQL and rolls nothing. A new Cluster starts with the sidecar. The sidecar uses 50m CPU and 96Mi memory unless the `sidecarCPU` and `sidecarMemory` parameters say otherwise.

### Peer mode

Use it on vanilla Kubernetes. It needs no secret. The sidecar connects over the Unix socket as the role `cnpg_metrics_exporter`, which CloudNativePG creates with `pg_monitor` only. The one line you add, in `spec.postgresql.pg_ident`, maps the sidecar's OS user `nobody` to that role. The operand image must have `nobody` (UID 65534) in `/etc/passwd`. The `postgresql:18.7` and `postgresql:19.0` minimal, standard and system images of CloudNativePG do.

```bash
kubectl apply -f - <<EOF
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: $CLUSTER
  namespace: $NS
spec:
  instances: 1
  imageName: ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f
  storage:
    size: 1Gi
  postgresql:
    pg_ident:
      - cnpg_metrics_exporter nobody cnpg_metrics_exporter
  plugins:
    - name: telemetry.gabrosys.github.io
EOF
```

### Password mode

Use it on any platform, and on OpenShift, where Pods run with random UIDs and peer authentication fails. You declare a monitoring role with `pg_monitor`, a Secret with its password, and `pg_hba` lines that let the role in only from the loopback addresses and reject it everywhere else. The Secret must be of type `kubernetes.io/basic-auth` with the role's name as `username`, and you label it `cnpg.io/reload` so that password changes apply at once. The sidecar alone needs a role `connectionLimit` of at least `maxConnections` + 1. `maxConnections` is `spec.metrics.limits.maxConnections` of the TelemetryExporter, and its default is 4. The sidecar frees a connection's slot once its backend has exited, or after about 4 s when the server does not answer: closing the connection gives up after 2 s, and the ping it may send first can run 2 s past that. A backend whose connection broke during a run (a network error, a statement that did not stop at the run deadline, a session the server ended) can still count against the limit after its slot is free, until it exits. The extra connection covers one such backend. While more are left, PostgreSQL can refuse a new connection with SQLSTATE 53300 and that run fails. `instance test` ([section 5](#5-check-that-it-works)) opens its own pool of up to `maxConnections` beside the running sidecar, so a limit of 2 x `maxConnections` + 1 = 9 also leaves room for it. The example uses 10. If you raise `maxConnections`, raise the limit the same way.

CloudNativePG v1.31.0-rc1 and `main` revoke `CONNECT` from `PUBLIC` on the `postgres`, `template1` and application databases of a new Cluster, and grant it to `cnpg_metrics_exporter` only (v1.31.0-rc1 `docs/src/installation_upgrade.md:381-405`). Without a grant, PostgreSQL refuses the password-mode role with `permission denied for database`. The example's `postInitApplicationSQL` grants `CONNECT` on `app` and `postgres` to `pg_monitor`, which the role is in. It runs once, when the Cluster is created, after the revoke (v1.31.0-rc1 `pkg/management/postgres/initdb.go:418,427,628`). On v1.30, where `PUBLIC` keeps `CONNECT`, it changes nothing. The sidecar connects to `app`, the application database. `postgres` lets `target_databases: ['*']` match the same databases as CloudNativePG's own exporter, and it is the default database of `instance preflight`. For a Cluster that already exists, run the same `GRANT` once on the primary, as in [reserved connections](#reserved-connections). A database created from a `Database` resource gets the same revoke and needs its own grant, for example in the resource's `spec.permissions`.

```bash
ROLE=otel_monitor
SECRET=$CLUSTER-otel-monitor
kubectl create secret generic $SECRET -n $NS --type=kubernetes.io/basic-auth \
  --from-literal=username=$ROLE --from-literal=password="$(head -c 24 /dev/urandom | base64)"
kubectl label secret $SECRET -n $NS cnpg.io/reload=true
kubectl apply -f - <<EOF
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: $CLUSTER
  namespace: $NS
spec:
  instances: 1
  imageName: ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie@sha256:bd21f0fc02b23e32e05f17102d6facd6c55c5fcde38687b2c1ccbeebd306788f
  storage:
    size: 1Gi
  bootstrap:
    initdb:
      postInitApplicationSQL:
        - GRANT CONNECT ON DATABASE app, postgres TO pg_monitor
  managed:
    roles:
      - name: $ROLE
        ensure: present
        login: true
        connectionLimit: 10
        inRoles:
          - pg_monitor
        passwordSecret:
          name: $SECRET
  postgresql:
    pg_hba:
      - host all $ROLE 127.0.0.1/32 scram-sha-256
      - host all $ROLE ::1/128 scram-sha-256
      - host all $ROLE all reject
  plugins:
    - name: telemetry.gabrosys.github.io
      parameters:
        auth: password
        passwordSecret: $SECRET
EOF
```

Wait until the Cluster is ready.

```bash
kubectl wait --for=condition=Ready cluster.postgresql.cnpg.io/$CLUSTER -n $NS --timeout=600s
kubectl wait --for=condition=Ready pod -l cnpg.io/cluster=$CLUSTER,cnpg.io/podRole=instance -n $NS --timeout=600s
```

To opt in an existing Cluster, add the same `plugins` entry and the lines of its mode to the Cluster's manifest. Do not replace a `pg_hba` or `pg_ident` list that has lines of its own. After you edit an existing Cluster, `kubectl get pods -n $NS` shows the instances restart, one at a time.

### Reserved connections

When client sessions take every connection slot, PostgreSQL refuses the sidecar too. Its runs and its facts round fail, `cnpg_collector_up` is 0 and the SQL series stop until a slot frees. PostgreSQL can keep slots for a monitoring role. Ordinary roles cannot take the last `superuser_reserved_connections` + `reserved_connections` free slots. Roles with the privileges of the predefined role `pg_use_reserved_connections` can take all but the last `superuser_reserved_connections`, which stay for superusers. The defaults are 0 for `reserved_connections` and 3 for `superuser_reserved_connections`.

Set `reserved_connections` to at least `maxConnections`, which is `spec.metrics.limits.maxConnections` of the TelemetryExporter, 4 by default. Leave room above that:

- PostgreSQL counts free slots, not who holds them, so a superuser session takes a free slot of the reserve before it needs `superuser_reserved_connections`. CloudNativePG's instance manager connects as `postgres`, up to 3 connections per database.
- A backend whose connection broke during a run can hold a slot until it exits, as with the role's `connectionLimit` ([password mode](#password-mode)).
- In peer mode, CloudNativePG's own metrics exporter logs in as `cnpg_metrics_exporter` too. After the grant below it shares the reserve while Prometheus scrapes it, up to 3 connections per database it queries.

The example below uses 8 for the default `maxConnections`. `superuser_reserved_connections` + `reserved_connections` must stay below `max_connections`, or PostgreSQL does not start. `reserved_connections` can only be set at server start. CloudNativePG accepts it in `spec.postgresql.parameters` and restarts the instances to apply it: the replicas first, then the primary, which waits for your switchover when `primaryUpdateStrategy` is `supervised`.

```bash
kubectl patch cluster.postgresql.cnpg.io $CLUSTER -n $NS --type merge \
  -p '{"spec":{"postgresql":{"parameters":{"reserved_connections":"8"}}}}'
```

Then give the sidecar's role the privileges of `pg_use_reserved_connections`.

- Password mode: add `pg_use_reserved_connections` to `inRoles` of the managed role, next to `pg_monitor`. CloudNativePG applies `inRoles` with `GRANT` and `REVOKE`, so it revokes a membership you grant by hand to a managed role.
- Peer mode: CloudNativePG refuses managed roles whose names start with `cnpg_`, so grant it once by hand on the primary. CloudNativePG creates `cnpg_metrics_exporter` and keeps its attributes and its `pg_monitor` membership, but never revokes another membership. The grant is in the catalog, so it reaches the replicas and survives a failover.

```bash
PRIMARY=$(kubectl get cluster.postgresql.cnpg.io $CLUSTER -n $NS -o jsonpath='{.status.currentPrimary}')
kubectl exec $PRIMARY -n $NS -c postgres -- psql -c 'GRANT pg_use_reserved_connections TO cnpg_metrics_exporter'
```

Check both on the primary. Use your role's name in password mode. The commands print `8` and `t`.

```bash
kubectl exec $PRIMARY -n $NS -c postgres -- psql -Atc 'SHOW reserved_connections'
kubectl exec $PRIMARY -n $NS -c postgres -- psql -Atc \
  "SELECT pg_has_role('cnpg_metrics_exporter', 'pg_use_reserved_connections', 'USAGE')"
```

## 5. Check that it works

Repeat this section for each Cluster, with `CLUSTER=<name>` set first. The per-Pod commands below name `$CLUSTER-1`. Repeat them for each instance Pod (`$CLUSTER-2` and so on). The plugin reports in the Cluster's status. CloudNativePG asks for it at the end of a reconcile, so it can take a few seconds to appear.

```bash
kubectl get cluster.postgresql.cnpg.io $CLUSTER -n $NS \
  -o jsonpath='{.status.pluginStatus[?(@.name=="telemetry.gabrosys.github.io")].status}'; echo
```

A healthy Cluster shows this and nothing else:

```json
{"exporter":"default","exporterState":"ok","identity":"ready"}
```

`exporterState` is `ok`, `missing` or `invalid`. `identity` is `ready` or `pending`. `message` (the first line of the exporter's error) and `problems` (a sorted list) appear only when there is something to say. [Section 8](#8-troubleshooting) covers each one.

The plugin creates four objects for the Cluster in its namespace: a ServiceAccount, a Role and a RoleBinding named `<cluster>.telemetry`, and a token Secret named `<cluster>.telemetry-token`.

```bash
kubectl get serviceaccount,role,rolebinding,secret -n $NS -l app.kubernetes.io/managed-by=plugin-telemetry
```

The sidecar is the container `otel-metrics`, a native sidecar that runs as an init container. Until kubelet delivers the sidecar's token, the first minute can show `waiting for the sidecar token` in its log.

```bash
kubectl get pod $CLUSTER-1 -n $NS \
  -o jsonpath='{.status.initContainerStatuses[?(@.name=="otel-metrics")].started}'; echo
kubectl logs $CLUSTER-1 -n $NS -c otel-metrics | grep -E 'configuration applied|plan updated'
```

The first command prints `true`. The second prints one line each, for example `"msg":"configuration applied"` with the `generation`, `hash` and `queries` count, and `"msg":"plan updated"` with `jobs` and `skipped`.

Check the configuration without connecting, then run every planned query once. Both commands run inside the sidecar and read the same Kubernetes objects it does.

```bash
kubectl exec $CLUSTER-1 -n $NS -c otel-metrics -- /plugin-telemetry instance validate; echo "exit $?"
kubectl exec $CLUSTER-1 -n $NS -c otel-metrics -- /plugin-telemetry instance test > bin/instance-test.out
grep '^cnpg_collector_pg_wal' bin/instance-test.out
sed -n '/^# errors/,$p' bin/instance-test.out
```

`validate` prints one line per finding, `error` or `warning`, and nothing when there is none. It exits with 1 only when a line starts with `error`. `test` prints a series per line, then `# skipped` with one line per query it did not run, then `# errors`. Healthy output has `cnpg_collector_pg_wal` series and nothing after `# errors`.

Last, check what the collector received. The example collector's `debug` exporter logs every metric it gets. Wait one export interval first.

```bash
sleep 45
kubectl logs deployment/collector -n otel | grep -m1 'Name: cnpg_collector_up'
kubectl logs deployment/collector -n otel | grep -o 'service.name: Str([^)]*)' | grep -v 'Str(plugin-telemetry)' | sort -u
```

The first `grep` prints `-> Name: cnpg_collector_up`. The second lists `service.name: Str(<cluster>)` for each Cluster that exports. It leaves out `Str(plugin-telemetry)`, which marks the plugin's own metrics if you enabled them. If nothing prints, wait a minute and run it again. With a collector of your own, look for the same metric name and resource attribute in your backend.

## 6. Notice a quiet sidecar

A push pipeline has no scrape `up`: when a sidecar stops, its series stop arriving and no sample says so. Alerting belongs to your backend, so this runbook gives no rules. The signals below are metrics of the sidecar (the "Engine" table in [self-metrics.md](self-metrics.md)), not of the plugin Pod.

- The heartbeat is `cnpg_otel_last_export_success_timestamp_seconds`, the Unix time of the last successful export. It moves only when a request had at least one accepted point. Alert when the newest point of an instance is older than two export intervals, which is 60 s with the default 30 s. Alert too when an instance has no point at all. Compare the instances that report with the instances that exist (`k8s.pod.name` and `service.instance.id` are resource attributes on every point). Your backend's staleness window may be longer than two intervals, so measure the age of the newest point yourself.
- `cnpg_otel_exports_total` by `outcome` (`ok`, `error`, `skipped`). A rising `error` count means the sidecar runs but its exports fail.
- `cnpg_otel_query_runs_total` with an `outcome` other than `ok`. The outcomes are `ok`, `error`, `timeout`, `skipped`, `capped` and `denied`.
- `cnpg_otel_check` by `check`. The checks are `pg_monitor`, `read_only`, `track_io_timing`, `track_wal_io_timing`, `track_functions` and `superuser`. It is 1 when the check holds. `superuser` is the reverse: 1 means the sidecar's role is a superuser and no query runs.

The last three arrive only while exports work, so they do not replace the heartbeat. A series that disappears is not marked stale. Backends see it age out. The catalogue of every self-metric, with attributes, is in [self-metrics.md](self-metrics.md).

## 7. Send query events

An event query reads the rows that appeared in a time window since its previous run and sends each row to the collector as an OpenTelemetry event: an OTLP log record with an event name. It runs in the same sidecar as the metric queries, through the same connection pool. CloudNativePG's monitoring ConfigMaps have no event format, so event queries live in their own resource, an `EventQuerySet` in the Cluster's namespace. The design, with every rule and limit, is in [events.md](design/events.md).

### Write an event query

The SQL must use `$1` as the window's lower bound and `$2` as its upper bound. Both are `timestamptz`. `timestampColumn` names the result column that holds each row's event time, and it must be `timestamptz` too. Filter on that column with `>= $1 AND < $2`, so the query reads exactly the window `[$1, $2)`.

Event queries read what the monitoring role can read, which is what `pg_monitor` allows: the statistics views such as `pg_stat_activity`, not application tables. In peer mode that role is CloudNativePG's own `cnpg_metrics_exporter`. Granting the role more widens what both this sidecar and CloudNativePG's exporter can read, so this guide doesn't cover it.

`docs/examples/eventqueryset.yaml` sends each new session as an event. It reads `pg_stat_activity` on every instance and leaves out the statement text.

Apply the set and list it in the TelemetryExporter.

```bash
kubectl apply -n $NS -f docs/examples/eventqueryset.yaml
kubectl patch telemetryexporter default -n $NS --type merge -p '{"spec":{"events":{"querySets":["session-events"]}}}'
```

A TelemetryExporter lists at most 16 sets, each with at most 128 queries. When a key appears in two sets, the later set wins. Adding, editing or removing event queries rolls no instance. The identity controller grants the sidecar read access to each listed set, and the sidecar loads it like a `MetricQuerySet`, as the source `eventqueryset/<name>`.

The events go to the collector that `spec.exporter` names, with the same protocol, TLS, headers and compression as the metrics. Over `http/protobuf` the sidecar appends `/v1/logs` to the base URL. In the `envFrom` ConfigMap or Secret, an `OTEL_EXPORTER_OTLP_LOGS_*` key wins over its generic `OTEL_EXPORTER_OTLP_*` form for events, and `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` is used as is. `OTEL_EXPORTER_OTLP_METRICS_*` keys don't apply to events. `spec.events` also sets how often the queue is exported (`exportInterval`, 10 s by default), the records per request (`maxRecordsPerRequest`, 1000 by default) and the limits below. Every field is in [crd-reference.md](crd-reference.md).

Check the configuration, then run each event query once. `test` runs it as a first run and prints its records. A run that dropped rows also prints a line such as `new_sessions postgres dropped outside_window=3`, with the count for each reason from the table below.

```bash
kubectl exec $CLUSTER-1 -n $NS -c otel-metrics -- /plugin-telemetry instance validate; echo "exit $?"
kubectl exec $CLUSTER-1 -n $NS -c otel-metrics -- /plugin-telemetry instance test
```

Each record has the event name `postgresql.session.start` (the query's `name`, else its key), the row's `backend_start` as its timestamp, the attribute `db.namespace` with the database it read, and a body with one entry per result column. The example collector's `debug` exporter logs the records it gets.

### Choose the interval and the tolerance

`interval` is how often the query runs, at least 1 s. Each run reads from the previous run's upper bound minus `tolerance` up to the server's `now()`. A first run reads back `interval` + `tolerance`.

`tolerance` covers rows that become visible after a run has read their window. It has no default, because the right value depends on the source of the rows. Take the longest of these delays:

- The time between a row's stamp and its commit. `DEFAULT now()` stamps a row with its transaction's start time, so a transaction that commits 3 s after it starts needs at least 3 s.
- The clock skew between the host that wrote the timestamp and this instance, when the application sets it.
- The replication lag, when the query runs on replicas (`instances: all`).

The tolerance is at most 1 h. Consecutive windows overlap by `tolerance`, so the overlap's rows are read twice. The sidecar keeps a hash of each row in the overlap and skips the rows it has already sent. A row's hash covers every column, so two rows with equal values in every column count as one event. Select a key column, such as `id`, to keep them apart. All queries together keep at most `limits.maxOverlapHashes` hashes (50000 by default). A run that would pass it keeps none for its overlap, and the next run can send those rows again.

### What is lost, and what arrives twice

The sidecar keeps each query's window in memory only. After a gap longer than `interval` + `tolerance`, the rows written during the gap are lost. Each of these opens such a gap:

- a restart of the sidecar container;
- a restart of the Pod;
- a switchover, because a primary-only query moves to the promoted instance and starts there with a first run.

A failed, timed-out, skipped or refused run keeps its window, so the next run reads the missed rows as well. A run that hits `maxRowsPerRun` or `maxBytesPerRun` sends the rows read so far and moves on, so the rows past the cap are lost. At shutdown the sidecar makes one last export, and records still queued after it are lost.

A record can reach the collector twice: when a first run re-reads the overlap of the previous sidecar process, and when a retry resends a request that the collector had accepted before its response was lost.

### Primary or every instance

`instances` is `primary` by default. A query on a replicated table returns the same rows on every instance, so every instance would send each event. Use `instances: all` for views whose rows differ per instance, such as `pg_stat_activity`. Each record carries the sidecar's resource attributes, `k8s.pod.name` among them, so the instance shows. With `all`, add the replication lag to the tolerance.

### Route events apart from CloudNativePG's logs

CloudNativePG 1.31 can export its own log records over OTLP ([future.md](design/future.md)). If they reach the same collector, both arrive in its `logs` pipeline. The events carry the instrumentation scope name `github.com/gabrosys/plugin-telemetry`, the same as the metrics, and always an event name. CloudNativePG's log records carry another scope name and no event name. Route on the scope name, or on a non-empty event name.

### Watch event queries

The sidecar reports these metrics with its other self-metrics ([events.md](design/events.md#self-metrics)). The `query` and `database` attributes name the query key and the database.

- `cnpg_otel_event_runs_total` by `outcome`, with the outcomes of metric query runs. `capped` means a run hit `maxRowsPerRun` or `maxBytesPerRun` and lost the rows past it. `error` includes a result with two columns of the same name. A query that doesn't use both `$1` and `$2` fails every run.
- `cnpg_otel_event_last_success_timestamp_seconds` per query and database. A table with no new rows sends no records, so watch this metric, not the export heartbeat, to find a query that has stopped.
- `cnpg_otel_event_records_total`: records put in the queue.
- `cnpg_otel_event_records_dropped_total` by `reason` (table below).
- `cnpg_otel_event_queue_bytes`: the bytes the queue holds, at most `limits.maxQueuedBytes`. After a reload lowers that limit, the records already queued stay until an export sends or drops them.
- `cnpg_otel_event_overlap_unkept_total`: overlap rows whose hash wasn't kept because `maxOverlapHashes` was reached. Those rows can arrive twice.
- `otel.sdk.exporter.log.exported`: records the collector accepted, or rejected with `error.type`.
- `cnpg_otel_last_event_export_success_timestamp_seconds`: the time of the last export with at least one accepted record.

| Reason | When | What to do |
|---|---|---|
| `outside_window` | The row's event time is NULL or outside `[$1, $2)` | Filter on `timestampColumn` with `>= $1 AND < $2` |
| `conversion` | A value can't be converted, or a text value isn't valid UTF-8 | Cast the column in the SQL, or leave it out |
| `duplicate` | The row's hash is in the overlap set | Nothing. The overlap reads these rows twice |
| `too_large` | The record's body is larger than `limits.maxRecordBytes` (64 KiB of JSON by default), or the record is larger than `limits.maxBytesPerRun` | Select less, or raise the limit, up to `maxBytesPerRun` |
| `queue_full` | The run's records don't fit in the queue, so the whole run is dropped | Check that exports work, then raise `limits.maxQueuedBytes` if needed |
| `export` | An export failed with a permanent error | Read `otel.sdk.exporter.log.exported` and the sidecar's log. Records the collector rejected count only in `otel.sdk.exporter.log.exported{error.type="rejected"}` |

`maxBytesPerRun`, `maxQueuedBytes` and `cnpg_otel_event_queue_bytes` count a record's size: its JSON body plus the memory the record holds beyond it. `maxQueuedBytes` and `cnpg_otel_event_queue_bytes` also count the queue's unused slots. So the memory events hold is at most `maxQueuedBytes`, plus twice `maxBytesPerRun` for each run in flight, plus the overlap hashes. Small rows cost more than their JSON, so fewer of them fit in the queue. At most `spec.metrics.limits.maxConnections` runs are in flight. Raise `sidecarMemory` before you raise these limits.

## 8. Troubleshooting

The plugin's status is in the Cluster ([section 5](#5-check-that-it-works)). The sidecar's logs are `kubectl logs <instance Pod> -n $NS -c otel-metrics`, as JSON lines. The plugin's logs are `kubectl logs -n cnpg-system -l app.kubernetes.io/name=plugin-telemetry --tail=-1`. To make CloudNativePG reconcile a Cluster and refresh its plugin status, touch it:

```bash
kubectl annotate cluster.postgresql.cnpg.io $CLUSTER -n $NS runbook.telemetry.gabrosys.github.io/touch="$(date +%s)" --overwrite
```

| Symptom | What the plugin shows | Fix |
|---|---|---|
| The TelemetryExporter does not exist, or the `exporter` parameter names the wrong one | Status `"exporterState":"missing"`, with `exporter` set to the name it looked for. The sidecar logs `no configuration, waiting for one` with `reason` `load settings: no configuration: telemetryexporter "default" does not exist`. A first line right after the sidecar starts has `reason` `load settings: no configuration: cluster "<name>" is not known yet`, which clears at once. The sidecar exports nothing, its own metrics included. | Create the TelemetryExporter in the Cluster's namespace under that name, or correct the parameter. The sidecar starts on its own and no Pod restarts. The status stays `missing` until the Cluster is touched (next rows). |
| The TelemetryExporter is invalid | Status `"exporterState":"invalid"` and a `message` that starts with `check exporter:` and names the field. The sidecar logs `invalid configuration, waiting for a valid one`, or `invalid configuration, keeping the one in force` when an earlier configuration worked. | Fix the field the message names. The sidecar reloads at once. The plugin reads neither the referenced Secrets nor the ConfigMaps, so a bad key in the `envFrom` ConfigMap or Secret, or in the headers, CA or client-certificate object, still shows `ok`. The sidecar logs it. |
| The Cluster was opted in before its TelemetryExporter, and the status still says `missing` after you created it | Exports and the identity resume at once, but the status changes only when CloudNativePG reconciles the Cluster, and creating the exporter does not trigger that. | Touch the Cluster (above). |
| `"identity":"pending"` with a line in `problems` that names an object | `Secret/<c>.telemetry-token has type <type>, not kubernetes.io/service-account-token: delete it`, `Secret/<c>.telemetry-token names ServiceAccount "<a>", not "<c>.telemetry": delete it`, `RoleBinding/<c>.telemetry refers to <kind>/<name>, not Role/<c>.telemetry: delete it`, or `<Kind>/<name> is not in the plugin's cache: not created yet, or not the plugin's`. The plugin logs `identity controller` with `"outcome":"in the way"` once. | The plugin never adopts an object it did not create. Delete the object the line names, for example `kubectl delete secret <c>.telemetry-token -n $NS`. The plugin retries every 5 s. `has no data.token yet` clears when Kubernetes fills the token. |
| No `otel-metrics` container in the instance Pods | `problems` has `auth "<value>" is invalid: no sidecar is injected`. An invalid `auth` also removes the Cluster's identity objects until it is fixed. | Set `auth` to `peer` or `password`, or leave it out for `peer`. The instances roll once to gain the sidecar. |
| Peer mode: `peer mode needs the pg_ident line "cnpg_metrics_exporter nobody cnpg_metrics_exporter"` | The status shows the problem at once. Every run opens a new connection, so within one query interval the sidecar logs `"msg":"gather facts"` with `FATAL: Peer authentication failed for user "cnpg_metrics_exporter" (SQLSTATE 28000)` in `error`, and `cnpg_collector_up` is 0. | Add the line to `spec.postgresql.pg_ident`. PostgreSQL reloads and no Pod restarts. The sidecar retries after 1 s, 2 s, 4 s and so on, at most every plan interval (30 s by default), so it logs `gathered facts again` within one interval of PostgreSQL loading the line. In a test, the sidecar had been failing for about 2 minutes, so the wait was at the 30 s cap, and it recovered about 30 s after the patch. |
| Password mode: `password mode needs the passwordSecret parameter`, `no managed role uses passwordSecret "<name>" with login and pg_monitor`, `pg_hba has no line for role "<role>" from 127.0.0.1/32` (or `::1/128`), or `pg_hba has no reject line for role "<role>"` | The status is the only place these appear. They list what the Cluster spec lacks. | Add the parameter, the managed role (with `login: true` and `pg_monitor` in `inRoles`) or the `pg_hba` lines from [section 4](#password-mode). |
| Password mode: `cnpg_collector_up` is 0 on a Cluster created by CloudNativePG v1.31.0-rc1 or `main` | The sidecar logs `gather facts` with `FATAL: permission denied for database "app" (SQLSTATE 42501)` in `error`. | Grant `CONNECT` on the database to the role or to `pg_monitor` ([section 4](#password-mode)). The sidecar retries on its own. |
| `cnpg_collector_up` is 0 and the SQL series stop while client sessions hold every connection slot | The sidecar logs `gather facts` with `remaining connection slots are reserved` or `too many clients already` (SQLSTATE 53300) in `error`. | Reserve slots for the sidecar's role ([reserved connections](#reserved-connections)). |
| `cnpg_otel_check{check="superuser"}` is 1 | `cnpg_collector_up` is not reported, and no query runs. The sidecar logs `query failed` with `"query":"facts"`, `"outcome":"denied"` and the error `the session role is a superuser: <role>; no query runs until the role is not a superuser`. | The sidecar must log in as a role that is not a superuser. In password mode, check the `username` in the Secret that `passwordSecret` names, and the managed role ([section 4](#password-mode)). |
| `cnpg_otel_query_runs_total` has `outcome="denied"` | `cnpg_otel_check{check="pg_monitor"}` is 0 when the role is not in `pg_monitor`. The sidecar logs `query failed` with `"outcome":"denied"`. PostgreSQL reports it as SQLSTATE 42501. | Put the role in `pg_monitor`. In password mode that is `inRoles` of the managed role. If `pg_monitor` is held, the query reads something `pg_monitor` cannot, so change the query. |
| Exports fail | `cnpg_otel_exports_total{outcome="error"}` rises. The sidecar logs `export metrics` with an `error.type`: `timeout`, `_OTHER`, `request_too_large`, an HTTP status such as `401` or a gRPC code such as `Unavailable`. A partly accepted export logs `export partially rejected`. The log says `export recovered` once exports work again. | Check from the Cluster's namespace that the endpoint resolves and answers, that no NetworkPolicy blocks it, and that `exporter.endpoint`, protocol and credentials match the collector. |
| `ImagePullBackOff` after an image change | `kubectl get pods -n $NS` shows `Init:ImagePullBackOff` or `Init:ErrImagePull` on instance Pods. The sidecar is an init container, so the Pod never starts. | The sidecar digest in the `telemetry-sidecar-image` ConfigMap cannot be pulled by that node. Make it pullable, or put the previous digest back ([section 11](#11-upgrade-the-plugin)). Either change rolls the instances again, and each Cluster needs a touch ([section 11](#11-upgrade-the-plugin) step 3). |
| The plugin's Pods are not ready | The log of a replica stops at `waiting for the sidecar image`, with no `ignoring sidecar image configmap` line. The plugin serves only after it logs `sidecar image loaded, serving`. A log that stops at `waiting for the caches to sync` means the caches have not synced. | With no `ignoring` line, the ConfigMap is missing or the replica has no API server access. Check that the `telemetry-sidecar-image` ConfigMap exists in `cnpg-system`, then look for a NetworkPolicy ([section 10](#10-restrict-the-plugins-network)). `ignoring sidecar image configmap` means the `image` value is invalid: it must be `<repository>@sha256:<64 hex digits>`, and a tag is refused. Fix the ConfigMap. |
| `problems` names a plugin parameter | `unknown plugin parameter "<key>" is ignored`, or `invalid plugin parameters: sidecarCPU "<value>": <parse error>` or `invalid plugin parameters: sidecarMemory "<value>" is below 32Mi` (`10m` for CPU). The plugin logs `invalid sidecar resource, using the default`, and the sidecar gets the default. | Correct the key (`exporter`, `auth`, `passwordSecret`, `sidecarCPU`, `sidecarMemory`) or the value. A change to the resources rolls the instances. |

## 9. Known log lines

On every clean stop of a plugin Pod, cnpg-i-machinery v0.4.2 logs an error-level line with the message `While terminating server` (`pkg/pluginhelper/http/server.go:222`). It logs it whenever the gRPC server's `Serve` returns something other than a closed-listener error, and a clean stop returns nil. The line is harmless; ignore it in alerts on error-level logs from the plugin.

Every instance start can log an error-level `gather facts` line in the sidecar whose `error` contains `dial unix /controller/run/.s.PGSQL.5432: connect: no such file or directory`, followed about a second later by `gathered facts again`. PostgreSQL is not accepting connections yet, so the first facts round fails and the retry succeeds, which is harmless. A `gather facts` error that is not followed by `gathered facts again` is a real failure ([section 8](#8-troubleshooting)).

A query from a Secret (`spec.monitoring.customQueriesSecret`) that fails with a PostgreSQL error logs `query failed` with the error `PostgreSQL error, SQLSTATE <code>` and no message, because PostgreSQL's message can quote the query. Look the code up in PostgreSQL's error codes appendix, or run the query by hand.

## 10. Restrict the plugin's network

Read this section before you apply the policy. A replica that cannot sync its caches never serves CloudNativePG, and if no replica serves, every Cluster that opted in stops reconciling, failover included.

`docs/examples/networkpolicy.yaml` limits the plugin's Pods to what they need: ingress on TCP 9090 from the CloudNativePG operator, and egress to DNS, to the API server and, if you enable it, to the collector for the plugin's own metrics.

It needs a CNI that enforces NetworkPolicy. kind's default CNI, kindnet, does.

The policy matches the API server by IP address, and what a CNI matches depends on the CNI. On kindnet in kind v0.33.0 the policy matches the endpoint's IP and port after the Service address is translated: `172.18.0.3:6443` on the test cluster. A rule for the Service address and port 443 blocked the traffic there. This was measured on a single-node kind cluster. Other CNIs may match the Service IP and 443 instead, because the Kubernetes NetworkPolicy documentation leaves undefined whether `ipBlock` applies before or after the Service address is rewritten ("Behavior of ipBlock selectors"). Test on your CNI with the checks below. If the plugin cannot reach the API server, also allow the Service IP and port 443 (`kubectl get service kubernetes -n default`).

Find the API server's address and port. The `kubernetes` Service in `default` has an EndpointSlice for it.

```bash
kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes
```

Write them into a copy of the example and apply it. The example holds the placeholder `192.0.2.10/32`, which blocks the API server until you replace it. An HA or managed control plane has several addresses: copy the file and add one `ipBlock` entry for each, or use the provider's API server CIDR. Replace `/32` with `/128` for an IPv6 address.

```bash
API_IP=$(kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{.items[0].endpoints[0].addresses[0]}')
API_PORT=$(kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{.items[0].ports[0].port}')
```

Apply one of the two variants. If you set `--metrics-endpoint` in section 3, use the second one, with the collector rule. Otherwise use this one.

```bash
sed -e "s|192.0.2.10/32|$API_IP/32|" -e "s|port: 6443|port: $API_PORT|" \
  docs/examples/networkpolicy.yaml | kubectl apply -f -
```

With `--metrics-endpoint`, the plugin's metrics export also needs a rule. Without it, the export times out and the plugin logs `export metrics` with `"error.type":"timeout"`. The example has the rule commented out, for a collector in `otel` with the label `app.kubernetes.io/name: collector` on port 4318. Change those to match yours and uncomment it. For the example collector, apply the policy like this instead of the first variant:

```bash
sed -e "s|192.0.2.10/32|$API_IP/32|" -e "s|port: 6443|port: $API_PORT|" \
  -e '/^    # - to:/,$ s|^    # |    |' \
  docs/examples/networkpolicy.yaml | kubectl apply -f -
```

DNS is needed only to resolve the `--metrics-endpoint` host, because the plugin reaches the API server by IP. The example's `kube-dns` selector does not cover NodeLocal DNSCache or other DNS setups, so adjust it to yours.

The policy covers the plugin's Pods only. A policy on the instance Pods would also govern PostgreSQL's own traffic, so none is given. The sidecar's export path, from the Cluster's namespace to the collector, is not covered. If you restrict instance Pods yourself, the sidecar needs the API server and the collector.

### Confirm the plugin still works

Restart one replica and wait until the plugin is ready. The readiness probe is a TCP check on the gRPC port, and the plugin listens only after it has loaded the sidecar image and synced its caches, so a ready replica reaches the API server. A replica blocked from the API server logs `waiting for the sidecar image` and never `sidecar image loaded, serving`. Kubernetes allows node traffic to Pods, but some CNIs differ, so a replica that never becomes ready may also have its probe blocked by the policy.

```bash
POD=$(kubectl get pods -n cnpg-system -l app.kubernetes.io/name=plugin-telemetry -o jsonpath='{.items[0].metadata.name}')
kubectl delete pod $POD -n cnpg-system
kubectl wait --for=condition=Ready pod -l app.kubernetes.io/name=plugin-telemetry -n cnpg-system --timeout=180s
kubectl logs -n cnpg-system -l app.kubernetes.io/name=plugin-telemetry --since=5m --tail=-1 | grep -E 'waiting for the caches to sync|sidecar image loaded, serving'
```

Then make CloudNativePG reconcile your Cluster, give it 30 s, and read its phase and the operator's log. The log command names the CloudNativePG operator Deployment, `cnpg-controller-manager` for the manifest install. Use your own name if you installed it another way.

```bash
kubectl annotate cluster.postgresql.cnpg.io $CLUSTER -n $NS runbook.telemetry.gabrosys.github.io/touch="$(date +%s)" --overwrite
sleep 30
kubectl get cluster.postgresql.cnpg.io $CLUSTER -n $NS -o jsonpath='{.status.phase}'; echo
kubectl logs -n cnpg-system deployment/cnpg-controller-manager --since=2m | grep '"level":"error"' | wc -l
```

The phase is `Cluster in healthy state`, and the count is 0. When the plugin cannot answer, the phase is `Cluster cannot proceed to reconciliation due to an error while interacting with plugins`.

Finally, check that the policy is enforced, using a Pod that is not the operator. From `default`, the connection to the plugin times out. Run the same command after you delete the policy to see the difference.

```bash
kubectl run curl-np -n default --rm -i --restart=Never \
  --image=curlimages/curl:8.23.0@sha256:3fb7e13e5d179a845c97d78204f3f1064d1907037f26a3ebf91710571151fd93 \
  -- curl -sv -m 5 -k -o /dev/null https://plugin-telemetry.cnpg-system:9090
```

With the policy the connection times out after about 5 s with `Connection timed out`, and the exit code is 28. Without it, curl completes the TLS handshake with `SSL connection using TLSv1.3`. Its exit code after the handshake does not matter here: curl sends an HTTP request to a gRPC server.

### Back out

Delete the policy. The plugin recovers on its own once the traffic flows.

```bash
kubectl delete networkpolicy plugin-telemetry -n cnpg-system
```

## 11. Upgrade the plugin

Run the steps in this order. First keep the old reference, because you may need it.

```bash
cp bin/image-ref bin/image-ref.previous
```

Then build the new image as in [section 2](#2-build-the-image), which overwrites `bin/image-ref`. On kind:

```bash
make kind-load KIND_CLUSTER=${KIND_CLUSTER:?set KIND_CLUSTER, see section 1} CNPG_VERSION=${CNPG_VERSION:?set CNPG_VERSION, see section 1}
```

On any other cluster, use the same registry path as in section 2. Use a new tag for each release.

```bash
IMG=registry.example.com/team/plugin-telemetry:v0.6.0
make image IMG=$IMG
docker push $IMG
echo "${IMG%:*}@$(docker buildx imagetools inspect $IMG | awk '/^Digest:/ {print $2}')" > bin/image-ref
```

Then read the new reference. If it equals the old one, steps 1 to 3 change nothing: the Deployment does not roll and no Service event reaches CloudNativePG. If the command below prints `same reference: nothing to upgrade`, stop. On kind, a rebuild at the same commit with a clean tree can give the same digest, so an upgrade needs a new commit. The later blocks of this section use `NEW_REF`, so keep the same shell.

```bash
NEW_REF=$(cat bin/image-ref)
cmp -s bin/image-ref bin/image-ref.previous && echo "same reference: nothing to upgrade"
```

1. Roll the plugin Deployment. Change only the plugin image in the kustomization. The sidecar image in the ConfigMap stays as it is. No instance Pod rolls and no hook call fails, because a stopping replica keeps serving until the endpoint removal has propagated. The exception is a release that changes the Pod patch (step 4).

   ```bash
   sed -e "s|^    newName: .*|    newName: ${NEW_REF%@*}|" -e "s|^    digest: .*|    digest: ${NEW_REF#*@}|" \
     bin/install/kustomization.yaml > bin/install/kustomization.yaml.new && mv bin/install/kustomization.yaml.new bin/install/kustomization.yaml
   kubectl apply --server-side -k bin/install
   kubectl rollout status deployment/plugin-telemetry -n cnpg-system --timeout=180s
   ```

   `rollout status` can return while the old plugin Pods are still `Terminating`. They keep serving until they stop, so you can go on.

2. Once the Deployment has rolled out, change the plugin Service's annotation. `kubectl annotate --overwrite` prints `annotated` and `kubectl apply --server-side` prints `serverside-applied` even when nothing changed. Only the `resourceVersion` of the Service and the generation of the Deployment (`kubectl get deployment -n cnpg-system plugin-telemetry -o jsonpath='{.metadata.generation}'`) show a change. Annotating with a value the Service already has changes nothing, so CloudNativePG gets no event. If you are finishing an upgrade that was only partly done, check that the Service's `resourceVersion` moved (`kubectl get service -n cnpg-system plugin-telemetry -o jsonpath='{.metadata.resourceVersion}'`). [Section 3](#3-install-the-plugin) explains why CloudNativePG needs this event.

   ```bash
   kubectl annotate service -n cnpg-system plugin-telemetry "telemetry.gabrosys.github.io/image=$NEW_REF" --overwrite
   ```

3. Check that the new digest is pullable on every node, then change the sidecar image in the ConfigMap. The touch in this step rolls every opted-in Cluster, so every node must be able to pull the digest. A well-formed digest that cannot be pulled puts every opted-in instance into `Init:ImagePullBackOff`, so do not skip the check. This starts a short-lived Pod on each node in `$NS`, where the instance Pods pull the image.

   ```bash
   i=0
   for node in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}'); do
     i=$((i + 1))
     kubectl run "pull-check-$i" -n $NS --labels=app=pull-check --image="$NEW_REF" --restart=Never \
       --overrides="{\"spec\":{\"nodeName\":\"$node\",\"serviceAccountName\":\"$CLUSTER\"}}" -- version || break
   done
   kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod -l app=pull-check -n $NS --timeout=180s
   kubectl delete pod -l app=pull-check -n $NS
   ```

   The check Pods run as the ServiceAccount `$CLUSTER`, which is the one the instance Pods use unless the Cluster sets `spec.serviceAccountName`. In that case use that name. CloudNativePG adds the Cluster's `spec.imagePullSecrets` to it. With the default ServiceAccount, a registry credential that sits on the Cluster's account would make the check fail where the instances pull fine. To use a secret directly, add `\"imagePullSecrets\":[{\"name\":\"<secret>\"}]` to the `spec` in `--overrides`. When the wait times out, `kubectl get pods -l app=pull-check -n $NS -o wide` shows which node cannot pull. Delete those Pods and fix the pull before you go on. On kind the check passes without a pull, because `make kind-load` has already put the image on the node; it matters on real registries. Then change the ConfigMap. The ConfigMap comes last so that the new sidecar starts only after step 1 has applied the release's CRDs and RBAC and every plugin replica runs the new version.

   ```bash
   sed "s|^      - image=.*|      - image=$NEW_REF|" bin/install/kustomization.yaml > bin/install/kustomization.yaml.new \
     && mv bin/install/kustomization.yaml.new bin/install/kustomization.yaml
   kubectl apply --server-side -k bin/install
   ```

   The plugin logs `sidecar image updated` at once, but that does not roll a Cluster. CloudNativePG rolls a Cluster when it next reconciles it, and nothing makes a healthy Cluster reconcile on a ConfigMap change. In a test, no instance rolled for 6 minutes. Touch every opted-in Cluster, with the annotation from [section 8](#8-troubleshooting). This lists the Clusters in all namespaces whose `spec.plugins` names the plugin, then touches each one.

   ```bash
   CLUSTERS=$(kubectl get cluster.postgresql.cnpg.io -A \
     -o jsonpath='{range .items[*]}{.metadata.namespace}{" "}{.metadata.name}{" "}{.spec.plugins[*].name}{"\n"}{end}' \
     | awk '{for (i = 3; i <= NF; i++) if ($i == "telemetry.gabrosys.github.io") {print $1, $2; break}}')
   echo "$CLUSTERS"
   echo "$CLUSTERS" | while read -r ns c; do
     [ -n "$c" ] || continue
     kubectl annotate cluster.postgresql.cnpg.io "$c" -n "$ns" runbook.telemetry.gabrosys.github.io/touch="$(date +%s)" --overwrite
   done
   ```

   Each Cluster then rolls its instances one at a time. The first instance rolls within seconds of the touch. Wait until no instance Pod has another sidecar image, then until the instance Pods and every touched Cluster are Ready, and show the images after the roll. The first loop gives up after 10 minutes and says so. A Cluster with `primaryUpdateStrategy: supervised` keeps its old primary until you switch over (CloudNativePG v1.30.2, `docs/src/rolling_update.md`, "Manual updates (`supervised`)": the update is suspended after the replicas, and an image change needs a switchover), so the loop gives up for it. The first loop can also end while an instance Pod is being recreated, because a missing Pod is not listed. The Ready waits after it cover that case, so run the whole block.

   ```bash
   rolled=0
   for i in $(seq 1 60); do
     kubectl get pods -A -l cnpg.io/podRole=instance \
       -o jsonpath='{range .items[*]}{.spec.initContainers[?(@.name=="otel-metrics")].image}{"\n"}{end}' \
       | grep -v "^$" | grep -vxF "$NEW_REF" > /dev/null || { rolled=1; break; }
     sleep 10
   done
   [ "$rolled" = 1 ] || echo "instances still on another sidecar image"
   echo "$CLUSTERS" | while read -r ns c; do
     [ -n "$c" ] || continue
     kubectl wait --for=condition=Ready pod -l cnpg.io/cluster="$c",cnpg.io/podRole=instance -n "$ns" --timeout=600s
     kubectl wait --for=condition=Ready cluster.postgresql.cnpg.io/"$c" -n "$ns" --timeout=600s
   done
   kubectl get pods -A -l cnpg.io/podRole=instance \
     -o jsonpath='{range .items[*]}{.metadata.namespace}{" "}{.metadata.name}{" "}{.spec.initContainers[?(@.name=="otel-metrics")].image}{"\n"}{end}'
   ```

   To go back, set `NEW_REF` to the previous reference and repeat steps 1, 2 and 3. Step 3 then runs again in full: the pull check, the ConfigMap change, the touch and the wait. The instances roll again.

   ```bash
   NEW_REF=$(cat bin/image-ref.previous)
   ```

   When the rollback has finished, make `bin/image-ref` match what is installed again. Otherwise the next upgrade's `cp bin/image-ref bin/image-ref.previous` keeps the failed reference as the previous one.

   ```bash
   cp bin/image-ref.previous bin/image-ref
   ```

   The same-reference check from the start of this section would now print `same reference: nothing to upgrade`. That is expected: the installed reference and `bin/image-ref.previous` are the same again.

4. Step 4 needs no command: a release that changes the Pod patch rolls every opted-in instance on upgrade, so read its release notes before you start. Like the ConfigMap change, it rolls a Cluster only at its next reconcile, so touch the Clusters and wait as in step 3.

## 12. Remove the plugin

### From a Cluster

Remove the `plugins` entry from the Cluster. This is also the emergency exit when the plugin is down, since an outage stops the reconciles of every Cluster that names it. The sidecar leaves the Pod, so the Cluster has one rolling restart. If the plugin is the Cluster's only entry:

```bash
kubectl patch cluster.postgresql.cnpg.io $CLUSTER -n $NS --type=json -p '[{"op":"remove","path":"/spec/plugins"}]'
```

With other plugins, find the index of the `telemetry.gabrosys.github.io` entry and remove only that one. Counting from 0, if it is the second entry:

```bash
kubectl get cluster.postgresql.cnpg.io $CLUSTER -n $NS -o jsonpath='{.spec.plugins[*].name}'; echo
kubectl patch cluster.postgresql.cnpg.io $CLUSTER -n $NS --type=json -p '[{"op":"remove","path":"/spec/plugins/1"}]'
```

Then wait until every instance Pod is back without the sidecar, and until the Cluster is ready.

```bash
INSTANCES=$(kubectl get cluster.postgresql.cnpg.io $CLUSTER -n $NS -o jsonpath='{.spec.instances}')
until [ "$(kubectl get pods -n $NS -l cnpg.io/cluster=$CLUSTER,cnpg.io/podRole=instance -o name | wc -l)" -ge "$INSTANCES" ] &&
  [ -z "$(kubectl get pods -n $NS -l cnpg.io/cluster=$CLUSTER,cnpg.io/podRole=instance -o jsonpath='{.items[*].spec.initContainers[?(@.name=="otel-metrics")].name}')" ]; do sleep 5; done
kubectl wait --for=condition=Ready cluster.postgresql.cnpg.io/$CLUSTER -n $NS --timeout=600s
```

The identity controller deletes the four identity objects of a Cluster that no longer has the plugin, while the plugin runs. Kubernetes also deletes them with the Cluster, through their owner reference. Check that they are gone.

```bash
kubectl get serviceaccount,role,rolebinding,secret -n $NS -l app.kubernetes.io/managed-by=plugin-telemetry
```

The list holds no object named `<cluster>.telemetry` or `<cluster>.telemetry-token`. The plugin never removes a token Secret that is in the way (wrong type or another account); delete it yourself. The `pg_ident` line, the managed role, the `pg_hba` lines and the password Secret are your own Cluster settings, which the plugin never wrote, so it leaves them. Remove them if you no longer want them. The TelemetryExporter stays until you delete it.

### Uninstall

Remove the plugin from every Cluster first. The identity objects are deleted only while the plugin runs, and CloudNativePG cannot reconcile a Cluster that still names a plugin that is gone. Then delete what you applied. Deleting the CRDs deletes every TelemetryExporter, MetricQuerySet and EventQuerySet. The command removes only the objects in `config/`. It leaves the `cnpg-system` namespace, CloudNativePG, your Clusters and their namespaces in place, and a Cluster without the plugin entry no longer depends on the plugin.

```bash
kubectl delete -k config
```

cert-manager does not delete the Secrets of a deleted Certificate. Delete the three that remain.

```bash
kubectl delete secret -n cnpg-system plugin-telemetry-ca-tls plugin-telemetry-server-tls plugin-telemetry-client-tls
```

Last, delete the example collector, if you applied it, and the files you wrote.

```bash
kubectl delete -f docs/examples/collector.yaml
rm -rf bin/install
```
