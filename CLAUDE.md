# plugin-telemetry

CNPG-I plugin and sidecar that push a Cluster's PostgreSQL metrics to an OpenTelemetry Collector over OTLP. Go. Spec: `docs/design/` (start at its README); read only the sections a task needs. If code must differ from it, stop and ask.

## Hard rules (failures even if everything else works)
- A sidecar fault, or the loss of one plugin replica, never blocks failover, switchover, WAL archiving or Pod readiness: the sidecar recovers panics and keeps memory bounded.
- The sidecar logs in only as the read-only monitoring role and never reads the cluster's Secrets or the Pod's ServiceAccount token.
- A ConfigMap CNPG loads also loads here, with the same meaning.
- Editing queries never restarts PostgreSQL Pods. The Pod patch is deterministic; any change to it rolls every opted-in instance.
- Memory and series counts are bounded: every cap, timeout, bounded retry and panic recovery stays. No Secret value in logs.

## Code and tests
- The least code that meets the criteria. Reuse a dependency's hooks before writing machinery; delete what a fix makes dead.
- Before a security fix, name the attacker, the rights they need and what they gain beyond them. An attacker who already holds admin rights gets documentation, not code.
- One test per criterion or fixed bug, written first. `make build test test-integration lint`, `make generate && git diff --exit-code`, and `git status --porcelain` empty.
- Targets: CNPG v1.30.x and `main`, the latest Kubernetes release, PostgreSQL 18 and 19.
- Comments: one short line on what the code does or a non-obvious constraint.

## Process: design, spike, plan, build, done
- Spike: answer every unknown before the plan.
- Plan: tasks with acceptance criteria that pass or fail, with exact expected results. Frozen once approved.
- Build: for each task, implement, run the tests of its criteria, commit.
- Done: static gate, e2e matrix and CI, one review, then fix rounds until no bug is open and every criterion passes.
