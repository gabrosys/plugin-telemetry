# Performance and resources

Targets are judged on the kubelet's working set, because the kernel's OOM kill and the kubelet's evictions use it. [resources.md](../resources.md) holds the method and every number. The measurements ran on kind with Kubernetes 1.37, PostgreSQL 18.7 and CNPG v1.30.1.

| Quantity | Target | Measured |
|---|---|---|
| Sidecar with CNPG's default queries on one database every 30s: working set | at most 40 MiB, no restart | at most 18.3 MiB |
| The same: CPU | mean at most 10m | mean 0.7m |
| Sidecar at `maxSeriesTotal` 50000 (48415 series) | below its memory limit, no OOM kill, no restart, no export error | at most 73.4 MiB under the 96Mi limit, 0 restarts |
| Sidecar at `maxSeriesTotal` 50000 with a full event queue (`maxQueuedBytes`) and `maxConnections` event runs at `maxBytesPerRun` | below its memory limit, no OOM kill, no restart | not measured yet |
| Plugin replica with 1000 Clusters cached | at most 64 MiB; a replacement replica starts with no restart or OOM kill and settles at most 64 MiB | at most 58.6 MiB; a replacement replica at most 57.5 MiB |
| API load of the sidecars' watches | measured | 6 open watches per sidecar in the measured setup: one informer per watched object (the Cluster, the exporter, `cnpg-default-monitoring`, one queries Secret, one `MetricQuerySet`) and the kubelet's watch on the token Secret volume; about 38 WATCH requests an hour per sidecar |

## Default sidecar resources

Requests equal limits: 50m CPU and 96Mi memory (`internal/podpatch/params.go:25-30`). With a 64Mi limit the kernel killed the sidecar in both runs that held 48417 series, with no reading above 61 MB before the kill. The default memory is sized so that the default `maxSeriesTotal` of 50000 fits, instead of a lower default `maxSeriesTotal`. Cost: 32Mi more requested per instance than a 64Mi default. `GOMEMLIMIT` is 80% of the limit, 80.5 MB at 96Mi.

## Plugin resources

The plugin container requests 10m CPU and 64Mi memory and is limited to 128Mi memory, with no CPU limit (`config/deployment.yaml:69-74`). The 64 MiB target sits at the request, and a replacement replica that caches 1000 Clusters has room before an OOM kill.

## Bounded by design

- connections, by the global cap `maxConnections` ([engine.md](engine.md#planning-scheduling-and-execution));
- series, by the per-query cap;
- snapshot size, by `maxSeriesTotal`;
- export size, by the maximum batch size;
- event memory, by `maxQueuedBytes`, twice `maxBytesPerRun` per run in flight and `maxOverlapHashes`, with record sizes that cover each record's memory ([events.md](events.md#bounds)).

## Scale

- There is one sidecar per instance.
- Plugin work is proportional to Cluster reconciles and to changes of Clusters and exporters.
- A collector gateway stays stateless because data is cumulative.
