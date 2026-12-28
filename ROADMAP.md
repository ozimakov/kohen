# Roadmap

What is planned, in order, and why. Behavior is specified in
[`SPEC.md`](./SPEC.md); shipped changes are in [`CHANGELOG.md`](./CHANGELOG.md).

## 1.1 — everyday operation

| # | Goal | Why |
| --- | --- | --- |
| 7 | `spec.suspend` | Pause syncing during an incident without deleting the `ConfigSync` |
| 8 | Private CA for git (`ca.crt` in the credential Secret) | Self-hosted git without turning TLS verification off |
| 9 | Chart: values schema, PodDisruptionBudget, ServiceMonitor, NetworkPolicy | Expected of a production chart |

## Later

Not scheduled; see SPEC §19 for the full backlog: `DaemonSet` targets, Sealed
Secrets, git webhooks, live Argo CD / Flux e2e, overlays, multi-tenant policy.
