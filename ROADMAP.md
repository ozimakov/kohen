# Roadmap

What is planned, in order, and why. Behavior is specified in
[`SPEC.md`](./SPEC.md); shipped changes are in [`CHANGELOG.md`](./CHANGELOG.md).

## 1.0.0 — correct and safe to run

Only `1.0.0-rc.1` has shipped. A review of that build found defects that must
not reach a stable release.

| # | Goal | Why |
| --- | --- | --- |
| 1 | Current dependencies, vulnerability scanning, fast tests | Git, SSH and Kubernetes libraries were two years old |
| 2 | Roll a workload only when **its** config changes | Any commit in a shared config repo restarted every workload using that repo; changing `spec.path` at the same commit restarted none |
| 3 | Converge wiring on every spec change | Edits to `mountPath`, `container`, `configMap.name`, `secretRefs` or `workloadRef` were ignored until the next commit, and could leave pods pointing at a deleted `ConfigMap` |
| 4 | Wire the Secret an `ExternalSecret` actually creates | `spec.target.name` was checked but not wired |
| 5 | Close source allow-list and SSRF gaps | A prefix entry without a trailing slash also matched look-alike hosts; DNS answers could change between check and use; a misspelled operator setting was silently ignored |
| 6 | One slow repository must not stall the others | Reconciles ran one at a time with no fetch deadline |

## 1.1 — everyday operation

| # | Goal | Why |
| --- | --- | --- |
| 7 | `spec.suspend` | Pause syncing during an incident without deleting the `ConfigSync` |
| 8 | Private CA for git (`ca.crt` in the credential Secret) | Self-hosted git without turning TLS verification off |
| 9 | Chart: values schema, PodDisruptionBudget, ServiceMonitor, NetworkPolicy | Expected of a production chart |

## Later

Not scheduled; see SPEC §19 for the full backlog: `DaemonSet` targets, Sealed
Secrets, git webhooks, live Argo CD / Flux e2e, overlays, multi-tenant policy.
