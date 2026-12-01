# Performance and resources

Targets are judged on the kubelet's working set, because the kernel's OOM kill and the kubelet's evictions use it. [resources.md](../resources.md) holds the method and every number. The measurements ran on kind with Kubernetes 1.37, PostgreSQL 18.7 and CNPG v1.30.1.

| Quantity | Target | Measured |
|---|---|---|
| Sidecar with CNPG's default queries on one database every 30s: working set | at most 40 MiB | at most 18.3 MiB |
| The same: CPU | mean at most 10m | mean 0.7m |
| Sidecar at `maxSeriesTotal` 50000 (48415 series) | below its memory limit, no OOM kill, no restart | at most 73.4 MiB under the 96Mi limit, 0 restarts |
| Plugin replica with 1000 Clusters cached | at most 64 MiB | at most 58.6 MiB; a replacement replica at most 57.5 MiB |
| API load of the sidecars' watches | measured | 6 open watches per sidecar (its 5 informers and the kubelet's watch on the token Secret volume), about 38 WATCH requests an hour per sidecar |

## Default sidecar resources

Requests equal limits: 50m CPU and 96Mi memory (`internal/podpatch/params.go:25-30`). With a 64Mi limit the kernel killed the sidecar in both runs that held 48417 series, with no reading above 61 MB before the kill. The default memory is sized so that the default `maxSeriesTotal` of 50000 fits, instead of a lower default `maxSeriesTotal`. Cost: 32Mi more requested per instance than a 64Mi default. `GOMEMLIMIT` is 80% of the limit, 80.5 MB at 96Mi.

## Bounded by design

- connections, by the global cap `maxConnections` ([engine.md](engine.md#execution));
- series, by the per-query cap;
- snapshot size, by `maxSeriesTotal`;
- export size, by the maximum batch size.

## Scale

- There is one sidecar per instance.
- Plugin work is proportional to Cluster reconciles and to changes of Clusters and exporters.
- A collector gateway stays stateless because data is cumulative.
