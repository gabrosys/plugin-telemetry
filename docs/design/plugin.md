# Plugin Deployment (operator role)

## gRPC server and certificates

- A gRPC server from cnpg-i-machinery, with mTLS from cert-manager: TLS 1.3, client certificate required. The Service carries the `cnpg.io/pluginName` label and the `cnpg.io/pluginClientSecret`, `cnpg.io/pluginServerSecret` and `cnpg.io/pluginPort` annotations (`config/service.yaml`).
  - A self-signed Issuer issues a CA Certificate (ten years, `isCA`), and an Issuer on that CA Secret issues the server and client Certificates (`config/certificates.yaml`). `cnpg.io/pluginServerSecret` names the CA Secret, which CNPG trusts, and CNPG presents the client Secret's certificate. The plugin trusts the `ca.crt` of the client Secret and mounts no client key. The CA and both leaves have `privateKey.rotationPolicy: Never`, so a renewal keeps the key. The server leaf is limited to server auth, for `plugin-telemetry` and `plugin-telemetry.cnpg-system.svc`, and the client leaf to client auth, with no DNS name.
  - The flags `--server-address`, `--server-cert`, `--server-key`, `--client-cert` and `--sidecar-image-configmap` are required, and `--namespace` (default `$POD_NAMESPACE`) must not be empty, so a start without one fails (`internal/cli/operator.go:20,47-52,123-127`). An empty value isn't checked: with all three TLS paths empty, machinery serves plaintext gRPC with no client authentication (cnpg-i-machinery v0.4.2 `pkg/pluginhelper/http/server.go:228-230`). Only an administrator who edits the Deployment can do that.
  - Renewal. When a TLS Secret changes, CNPG registers the plugin again at once, drops its pooled connections (CNPG v1.30.1 `internal/cnpi/plugin/repository/setup.go:177-191`), and builds its trust pool from the new server Secret (CNPG v1.30.1 `internal/controller/plugin_controller.go:233-236`). kubelet updates the plugin's mounted copies only on its sync, about a minute later as measured on kind. With self-signed leaves the plugin would keep serving its old leaf, which a pool built from the new one rejects: the renewal spec of the `resilience` suite counted 18 failed hook calls in 30 s that way, also with `rotationPolicy: Never`. With the CA chain, the old and the new leaf both verify against the same CA, and a renewal of the CA and both leaves together causes no failed hook call (`test/e2e/resilience/renewal_test.go`). Cost: the plugin accepts any certificate that its CA signs as a client certificate, so the right to create CertificateRequests in `cnpg-system` equals the right to call the plugin, which gets read-only answers ([security.md](security.md#residual-risks), [docs/security.md](../security.md)).
- The plugin serves gRPC only once it holds a valid sidecar image digest and its caches have synced. The ConfigMap key is `image`, and its value must be `<repository>@sha256:<hex>` with no tag, by the distribution reference grammar; any other value is logged and ignored. An EVALUATE answered without the digest would drop the sidecar and roll every opted-in instance. A running replica keeps its last valid image when the ConfigMap turns invalid or is deleted, and a restarted one waits (`internal/operator/sidecarimage.go:80-127`). The image ConfigMap goes through the manager's cache, limited to that ConfigMap by name in the plugin's namespace, so the cache sync covers it before the plugin serves, and every replica agrees on the image (`internal/operator/manager.go:75-78`). The caches are checked by registering an informer for every cached kind and waiting for all of them, because controller-runtime's sync wait covers only the informers already started (`internal/operator/manager.go:94-103`, `internal/operator/run.go:60-71`).
- The gRPC server registers Identity, OperatorLifecycle and the Operator service. Identity declares `TYPE_LIFECYCLE_SERVICE` and `TYPE_OPERATOR_SERVICE`, and the Operator service declares only `RPC_TYPE_SET_STATUS_IN_CLUSTER`. A lifecycle hook that can't decode its request fails with InvalidArgument; any other internal error is logged and answered with an empty patch. `SetStatusInCluster` never fails: an undecodable request or an internal error is logged and answered with a NoOp (`internal/operator/status.go:71-125`).
- Graceful stop. The plugin keeps machinery's gRPC server and captures it through machinery's `ServerEnricher` callback. On SIGTERM it drains the server with `GracefulStop` for up to 10 s, then stops it hard, before machinery stops it (`internal/operator/run.go:75-148`). The Deployment sleeps 5 s in a `preStop` hook, so the endpoint removal reaches CNPG while the replica still serves, and sets `terminationGracePeriodSeconds` to 20 s (`config/deployment.yaml:25-26,64-68`). Three rolling restarts under traffic cause no failed hook call (`test/e2e/resilience/restart_test.go`). Cost: machinery logs a shutdown error line on a clean stop, and that line stays.
- The plugin logs each lifecycle hook call, with the operation, Cluster, Pod and outcome, at debug level (`internal/operator/lifecycle.go:112-115`). Errors are logged at error level.

## Plugin self-metrics

`cnpg_otel_plugin_hook_calls_total{service, operation, outcome}`, the histogram `cnpg_otel_plugin_hook_duration_seconds{service, operation}` and `cnpg_otel_plugin_identity_reconciles_total{outcome, reason}`. The hook outcomes are `patched`, `unchanged`, `skipped` or `error` for the lifecycle service, and `noop`, `status` or `error` for the operator service. `error` counts a failed call, and also a call answered with an empty patch or a NoOp after an internal error: no image, an invalid `auth`, no `scratch-data` volume, or a cache read that failed. The duration histogram has one bucket. An identity reconcile is `ok` or `error`, and `error` carries the `reason`: the API status reason, Timeout for a deadline, or Unknown. An object in the way counts as `error` too, with reason AlreadyExists or Conflict, or Unknown for a cached object the plugin won't write (`internal/operator/metrics.go:121-178`).

They're exported over OTLP/HTTP only when the operator gets `--metrics-endpoint`, a base URL with the same rule as `exporter.endpoint`, every `--metrics-interval` (default 30s) (`internal/cli/operator.go:116-120`, `internal/operator/metrics.go:229-247`). Cost: a deployment without that flag has no plugin metrics. The base manifests leave it unset, and `hack/deploy.sh` points it at the e2e collector. The resource is `service.name` `plugin-telemetry`, `service.namespace` and `k8s.namespace.name` from `POD_NAMESPACE`, `k8s.pod.name` from `POD_NAME`, and `service.instance.id` `<namespace>.<pod>.plugin-telemetry` (`internal/operator/metrics.go:210-227`). The Deployment sets both variables from the downward API. The plugin also exports the export self-metrics of its own exports, as the sidecar does (`internal/operator/metrics.go:74,197`).

## Pod patch

- The patch is the JSON diff (`gomodules.xyz/jsonpatch/v2`) of the Pod before and after the sidecar is added, so a resource change inside an existing container is not missed (`internal/operator/lifecycle.go:194-222`).
- The Pod patch is a pure function ([architecture.md](architecture.md#cnpg-i-surface)), covered by golden tests. Any change to the golden files rolls every opted-in instance once on upgrade, so it needs a release note.

## Manager and cache

One controller-runtime manager per replica, with leader election off and no metrics, health or pprof listener (`internal/operator/manager.go:68-92`). Its cache holds:

- Clusters and `TelemetryExporter`s in every namespace;
- ServiceAccounts, Roles, RoleBindings and Secrets only when they carry `app.kubernetes.io/managed-by: plugin-telemetry`, so no other Secret is ever cached;
- the sidecar image ConfigMap, by name, in the plugin's namespace.

Cached objects drop their managedFields. A read of any other kind fails instead of starting a cluster-wide informer. Nothing in the plugin reads `MetricQuerySet`s, so they aren't cached. The status and the identity controller read only the cache. The one List the identity controller makes, to map an exporter to its Clusters, disables the deep copy (`internal/operator/controller.go:140-170`). Cost: every replica caches every Cluster; with 1000 Clusters in its cache a replica stays within 58.6 MiB, under the 64 MiB target ([performance.md](performance.md)).

## Identity objects

The identity controller ([architecture.md](architecture.md#cnpg-i-surface)) writes them: a plain create for an object the cache lacks, and a server-side apply with field manager `plugin-telemetry` and ForceOwnership for an object that differs, pinned to its cached uid and resourceVersion, in the order ServiceAccount, Role, RoleBinding, token Secret. Each object carries the labels `app.kubernetes.io/managed-by: plugin-telemetry` and `telemetry.gabrosys.github.io/cluster: <cluster>`; only the first selects the cache. The owner reference uses the Cluster's live UID with `controller: true` and `blockOwnerDeletion: false`, so no `clusters/finalizers` right is needed, and garbage collection deletes the objects with the Cluster. The token Secret is applied without `data`. Removal deletes only the cached objects the plugin manages, with UID and resourceVersion preconditions, and never a token Secret that is in the way (`internal/identity/ensure.go:45-136`, `internal/identity/identity.go:40-76`). Cost: a stale cache gives a Conflict on removal, which the workqueue retries.

## Sidecar image and upgrades

The sidecar image (by digest) comes from one ConfigMap that all plugin replicas read, not from each replica's own build. During a plugin rolling update, every replica therefore returns the same patch, and EVALUATE can't flip between versions.

Upgrade procedure ([runbook.md](../runbook.md)):

1. Roll the plugin Deployment. No Pod rolls, and no hook call fails, because a stopping replica drains its calls and keeps serving while the endpoint removal propagates.
2. Once the Deployment has rolled out, change the plugin Service's annotation `telemetry.gabrosys.github.io/image`; `hack/deploy.sh` sets it to the image reference after `rollout status` (`hack/deploy.sh:71-73`). CNPG v1.30.1 reads a plugin's capabilities only when it builds a pooled connection, and rebuilds the pool only on an event of the plugin Service or of one of its TLS Secrets, at the 10 h informer resync, or when the operator restarts (CNPG v1.30.1 `internal/cnpi/plugin/connection/connection.go:442-518`, `internal/cnpi/plugin/repository/setup.go:177-191`, `internal/controller/plugin_controller.go:363-376`). Without the annotation change, CNPG can keep calling with the old capability set for up to about 10 h.
3. Check that the new digest is pullable on every node, then change the sidecar image in the ConfigMap; every opted-in Cluster rolls once. A well-formed but wrong digest would roll every opted-in instance into ImagePullBackOff. Each opted-in Cluster rolls at its next CNPG reconcile; nothing triggers one on the ConfigMap change, so the runbook touches each Cluster. In a live run no instance rolled for 6 minutes, then each rolled once after a touch.

Register before declare. A pooled connection built against a new replica can later reach an old one, which answers `Unimplemented` for an RPC it doesn't serve; CNPG treats that as a plugin error: `PhaseFailurePlugin`, Ready=False and a 15 s requeue, before the failover logic (CNPG v1.30.1 `internal/controller/cluster_controller.go:276-286`). So a new service or RPC is registered in one release and declared in the next. Removing one is the reverse: it stops being declared in one release and stops being registered in the next.

Version skew rule: a sidecar must work with the plugin version before and after its own. The only contract between them is the CRDs and the Role, both versioned.

## RBAC

The ClusterRole `plugin-telemetry` (`config/rbac.yaml`):

| API group | Resources | Verbs | Why |
|---|---|---|---|
| `postgresql.cnpg.io` | `clusters` | get, list, watch | the cache; granted to each sidecar |
| `telemetry.gabrosys.github.io` | `telemetryexporters`, `metricquerysets` | get, list, watch | the exporter cache; granted to each sidecar |
| `""` | `configmaps` | get, list, watch | the sidecar image ConfigMap; granted to each sidecar |
| `""` | `secrets` | get, list, watch, create, patch, delete | granted to each sidecar; the token Secrets, limited by the first admission policy |
| `""` | `serviceaccounts` | get, list, watch, create, patch, delete | the identity, limited by the first admission policy to `*.telemetry` accounts |
| `rbac.authorization.k8s.io` | `roles`, `rolebindings` | get, list, watch, create, patch, delete | the identity, limited by the second admission policy to named, read-only `*.telemetry` Roles and same-named bindings |

- Kubernetes only lets the plugin grant read access it holds itself, so it can read every ConfigMap, Secret and `MetricQuerySet`, although it caches none of them apart from its own token Secrets and the image ConfigMap.
- Server-side apply needs `create` and `patch`; the plugin has no `update`.
- It never holds `serviceaccounts/token`, `escalate` or `bind`. A `test/policy` spec pins the table and these three exclusions (`test/policy/clusterrole_test.go`).
- There is no Role or RoleBinding in `cnpg-system`. The ClusterRole's `configmaps` rule covers the image ConfigMap.
- The base manifests put every namespaced object in `cnpg-system`, and the server certificate's DNS name names it; the kustomization sets no namespace. Installing in another namespace means editing them. The admission policies need no edit (`test/policy/manifests_test.go`).

## Kubernetes versions

Kubernetes 1.34 is the floor: CNPG 1.30.x supports 1.34, 1.35 and 1.36, and tests 1.37 without supporting it (CNPG v1.30.1 `docs/src/supported_releases.md:92`). The plugin uses no API that is beta or off by default in any Kubernetes version from 1.34 on, which rules out ClusterTrustBundle projection. The kind environment and the e2e matrix run Kubernetes 1.37.0 (`Makefile:24`). A lane on a `kindest/node:v1.34.11` node is started by overriding `KIND_NODE_IMAGE`; it runs the `admission` suite and the `peer` container of the `plugin` suite, so the floor is tested and not only read from source.

## Availability

- 2 replicas with `maxUnavailable: 0`, a PDB with `minAvailable: 1`, topology spread on hostname (`ScheduleAnyway`).
- A PriorityClass `plugin-telemetry`, value 1000000, preemption allowed, not the global default. The value is a cluster-wide choice, and the manifest says so (`config/priorityclass.yaml`). Cost: on a cluster with higher classes the plugin may be preempted.
- A TCP readiness probe on the gRPC port (a gRPC probe can't present a client certificate).
- No leader election.
- A NetworkPolicy example: ingress only from the CNPG operator on port 9090, egress only to DNS, the API server and, when `--metrics-endpoint` is set, that collector (`docs/examples/networkpolicy.yaml`). It covers the plugin Deployment only. A policy on the instance Pods would also govern PostgreSQL's own traffic, so the runbook only lists what the sidecar needs: the API server and the collector. Cost: nothing shipped restricts the sidecar's egress.
