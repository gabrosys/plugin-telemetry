# Security

The operator-facing guide is [docs/security.md](../security.md). This file holds the design behind it.

## Assets

| Asset | Protection |
|---|---|
| PostgreSQL data and superuser | Peer mode: the sidecar's OS user maps only to `cnpg_metrics_exporter` (`pg_monitor`). Password mode: a dedicated `pg_monitor` role that `pg_hba` limits to localhost. In both, sessions are read-only and there is no PGDATA mount. The reserved-connection setup adds `pg_use_reserved_connections`, which grants slots and no data: whoever can already log in as the role can also fill the reserve, which costs the sidecar its slots and leaves `superuser_reserved_connections` to superusers |
| Cluster Secrets (passwords, certificates, backup credentials) | The sidecar has its own token, limited to the named query ConfigMaps and Secrets, the exporter Secrets, its Cluster and the plugin's CRs. It never gets the Pod token |
| Kubernetes control plane | The sidecar can't write anything. The plugin's broad RBAC sits in one hardened Deployment with no tenant ingress |
| Data in transit | TLS to the collector, optional mTLS; headers come from a Secret, never from the Cluster spec |
| Availability of the database | No sockets on CNPG's critical paths, no health probes on the sidecar, hooks never block, HA plugin |
| Supply chain | Pinned dependencies, SHA-pinned Actions, `govulncheck`, SBOM generated at build, image by digest. Only the release workflow pushes: release-please cuts versions from Conventional Commits, and each release goes to a private ghcr.io package with SBOM and provenance. Images are not signed. Since the package is private, an install builds the image and puts it where its nodes can pull it, by digest; on kind, `make kind-load` does both and writes the digest reference to `bin/image-ref` |
| Data that event queries send | The role reads only what `pg_monitor` allows, in read-only sessions. Whoever can write an `EventQuerySet` that a `TelemetryExporter` lists chooses which rows and columns reach the collector, `pg_stat_activity.query` text included. That person already holds write rights in the namespace and could do the same with a metric label, so the docs say it and no code filters it |
| Parser input | Fuzz tests on the YAML loader; limits on rows and series. The CRD can't check a `path.Match` glob, so the settings validation rejects a malformed glob in `groups` or `exclude`, and the status shows the exporter as `invalid` with the field named (`internal/settings/settings.go:172,210-216,326-334`, `internal/clusterconfig/check.go:25-44`) |

In password mode the plugin can't add the `pg_hba` lines itself, so it hints at what is missing. The status gives a problem when no line lets the role in from `127.0.0.1` and from `::1`, or no line rejects it from anywhere else. The hint is advisory and says no only when it is sure. A user field in a form other than the plain role name (`all`, `+group`, `/regex`, `@file`, a quoted name) and an address that isn't a CIDR (`all`, `samehost`, `samenet`, a host name, an IP with a mask) count as possible matches, and neither the line order nor the database field is judged (`internal/clusterconfig/check.go:74-150`).

## Token minting

The plugin creates each sidecar's identity, including a token Secret. RBAC can't limit `secrets create` by name or by Secret type (Kubernetes RBAC docs: top-level create can't use `resourceNames`), and its escalation check covers only Roles and RoleBindings. So with that permission alone the plugin could create a token Secret for any ServiceAccount, for example a `kube-system` controller bound to cluster-admin, and act as it. TokenRequest has the same gap. plugin-barman-cloud, Klio, the CNPG operator and cert-manager all hold `secrets create` cluster-wide without such a guard.

## Admission policies

The plugin's manifests ship three ValidatingAdmissionPolicies (stable since Kubernetes 1.30), each with a `Deny` binding and `failurePolicy: Fail` (`config/admission-policy.yaml`). The API server enforces them, and the plugin has no permission on admission policies. The first two match a request only when its user is a ServiceAccount named `plugin-telemetry` or ending in `.telemetry`, in any namespace (`system:serviceaccount:*:plugin-telemetry` and `system:serviceaccount:*:*.telemetry`, condition `plugin-or-identity-account`). So every `*.telemetry` account inherits the plugin's limits whatever Role it is bound to, and the policies follow the plugin when CNPG runs outside `cnpg-system`. Each rule is a validation with reason `Forbidden` and a message naming it. The Role and RoleBinding rules live in a second policy beside the first, instead of more branches in it. Cost: two policies to keep in step, both pinned by `test/policy`.

`plugin-telemetry-identities`, on Secret and ServiceAccount create, update and delete, and on `serviceaccounts/token` create (`config/admission-policy.yaml:1-54`):

- a ServiceAccount has a name ending in `.telemetry`, on delete too;
- a Secret has type `kubernetes.io/service-account-token`, a `kubernetes.io/service-account.name` annotation ending in `.telemetry`, and the name `<that account>-token`; on update the annotation must stay equal to the stored one;
- every TokenRequest is denied, so the rule holds even if a later ClusterRole edit grants `serviceaccounts/token`. It costs nothing, because the plugin makes no TokenRequest.

`plugin-telemetry-roles`, on Role and RoleBinding create, update and delete (`config/admission-policy.yaml:56-127`):

- the name ends in `.telemetry`, on delete too;
- a Role grants only get, list and watch, every rule names its objects with `resourceNames`, and no rule names a subresource or `*` as a resource. A Role without rules passes; it grants nothing;
- a RoleBinding refers to the Role of its own name and has one subject, the ServiceAccount of its own name in its own namespace. The subject must name that namespace explicitly, although RBAC would default an empty one; that is stricter than RBAC needs, and the plugin's own bindings always meet it. The subject's `apiGroup` isn't checked, because RBAC matches a ServiceAccount subject by namespace and name, and the API server itself rejects a ServiceAccount subject with a non-empty `apiGroup` (Kubernetes v1.37.0 `pkg/apis/rbac/validation/validation.go:226-228`, v1.34.0 `pkg/apis/rbac/validation/validation.go:231-233`).

`plugin-telemetry-reserved-names`, on Pooler create by any user (`config/admission-policy.yaml:129-152`):

- a Pooler name ending in `.telemetry` is denied with reason `Invalid`, because a Pooler can hold a dot and CNPG would give it a ServiceAccount and Role of that name ([architecture.md](architecture.md#kubernetes)). The rule costs users nothing: CNPG can't create the Service of such a Pooler.

The `admission` suite checks every rule, both outcomes, as the plugin's account on kind, on CNPG v1.30.2 and `main` and on a Kubernetes 1.34 node. `test/policy` pins the two match conditions and the nine validation messages. The reasons and the `Deny` bindings are checked by the `admission` suite.

With the policies, the plugin's own requests can mint tokens only for `*.telemetry` accounts, and it can bind a `*.telemetry` account only to the Role of that name, which for a Role the plugin writes can hold only named, read-only rules. What remains open:

- A compromised plugin can still read every ConfigMap and Secret, because its ClusterRole has no name limit on reads, and it can grant reads of named objects.
- A binding to a foreign `*.telemetry` Role. If a third party has written a Role named `<x>.telemetry` whose write rules the plugin also holds, the plugin can bind `<x>.telemetry` to it, because a policy on the binding can't read the Role's rules. RBAC refuses CNPG's own instance Roles here, since they hold rules the plugin lacks (`clusters/status` update, `events` create).
- Deletes. The plugin may delete any `*.telemetry` ServiceAccount, Role or RoleBinding. That is a denial of service that grants no right. No CNPG object has such a name, and the plugin's own `plugin-telemetry` objects don't end in `.telemetry`.
- A `*.telemetry` account that someone else created and bound to broader rights, which the plugin can write a token Secret for. Anyone who may create ServiceAccounts can create one, and such an account inherits every right bound to the groups `system:serviceaccounts` and `system:serviceaccounts:<namespace>` ([docs/security.md](../security.md)).

Alternatives not built:

- A config service: the plugin serves each sidecar's configuration over TLS, authenticated by a projected token with the plugin as audience, so it writes nothing and the sidecar has no API rights. It puts the plugin in the data path and needs ClusterTrustBundle projection, GA and on by default only from Kubernetes 1.37, while CNPG 1.30 supports 1.34 to 1.36 ([plugin.md](plugin.md#kubernetes-versions)). Cost of not building it: the plugin keeps write rights on Secrets, ServiceAccounts, Roles and RoleBindings, which the admission policies bound.
- An administrator applies each Cluster's identity: no plugin rights, but a manual update whenever a Cluster's query lists change.
- Reading only the plugin's own CRs: an incompatible change that doesn't remove the token creation.

## Residual risks

Risks that the plugin can't close on its own:

| Risk | Detail |
|---|---|
| The instance manager's local API | The instance manager serves an unauthenticated HTTP API on `localhost:8010` (CNPG v1.30.2 `pkg/management/postgres/webserver/local.go:62-67`). It returns the Cluster object and, when the in-tree `barmanObjectStore` is configured, the backup credentials (CNPG v1.30.2 `internal/management/controller/cache.go:95-111`). It also accepts backup requests and writes a WAL-archive condition into the Cluster status. Every container in the Pod shares its network namespace, so a compromised sidecar could read those credentials and write that condition with no RBAC at all. This weakens goal 7 ([README.md](README.md#goals)) and the "can't write anything" row above for any CNPG-I sidecar, plugin-barman-cloud's included. Only processes inside the Pod can reach it, and the credentials are there only with the native `barmanObjectStore`, deprecated since CNPG 1.26. So it matters once a container in the Pod is compromised. Closing it needs a change in CNPG |
| Write access to `TelemetryExporter`s | The plugin grants the sidecar read access to every Secret key a `TelemetryExporter` names: headers, TLS, client certificate and `envFrom`. The headers are sent to the endpoint the same object chooses. So writing a `TelemetryExporter` is equivalent to reading the Secrets it names, and that right should go only to those who may read them |
| Plugin trust boundary | The plugin accepts every client certificate that its own CA signs, because machinery's TLS configuration checks only the client CA pool (cnpg-i-machinery v0.4.2 `pkg/pluginhelper/http/server.go:251-300`). cert-manager signs requests to its built-in issuers automatically, so whoever can create CertificateRequests or Certificates in `cnpg-system` can get such a certificate and call the plugin. The caller gets read-only answers about the objects it sends, because the plugin makes no API write on a call and its answers hold no secret values. `plugin-telemetry-ca-tls` must stay unreadable to anyone who may not call the plugin ([docs/security.md](../security.md)) |
