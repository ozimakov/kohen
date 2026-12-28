# Concepts

Kohen is a **Kubernetes-native** operator: a CRD + controller that keeps a
workload's **configuration** and **secret wiring** in sync with a path in a
dedicated git repository — then rolls the workload when the version changes.
Delivery uses native cluster objects (`ConfigMap`, `Secret`, volume mounts,
Server-Side Apply) rather than sidecars or a private volume protocol. For when
(not) to use it, see the
[README](../README.md#when-to-use-kohen--and-when-not).

## Core objects

| Concept | Description |
| --- | --- |
| **Config repo** | A git repository holding environment-specific config files |
| **ConfigSync** | The CRD that binds `repo@ref:path` → workload |
| **Source commit** | The commit the ref currently resolves to (`status.sourceCommit`) |
| **Config version** | Rollout identity stamped as `kohen.dev/config-sha` |
| **Secret reference** | A pointer in `spec.secretRefs` — never a value |

## Reconcile flow

1. **Fetch** git at `spec.source.ref` + `spec.path`, with
   [shared files](./reference.md#shared-config) from `spec.basePaths`
2. **Render** files → `ConfigMap` (manifests and `kohen.*` excluded)
3. **Resolve** `spec.secretRefs` (ESO, or a native `Secret`, also one from a
   `SealedSecret`)
4. **Apply** owned objects via Server-Side Apply (field manager `kohen`)
5. **Wire** volumes/mounts/env into the target workload (`Deployment`, `StatefulSet` or
   `DaemonSet`)
6. **Stamp** config version; trigger rollout only on change
7. **Report** status conditions

## Consistency model

- One resolved commit per reconcile cycle
- Config version = `git:<commit>-cfg:<content-hash>`, plus `-sec:<hash>` when
  env-surfaced secrets exist. `git` is the commit that introduced the running
  config
- A commit that does not change the files under `spec.path` moves
  `status.sourceCommit` but not the version, so it restarts nothing. One config
  repo can hold every service and environment
- File-surfaced secret rotation updates in place (no rollout); env rotation rolls once

## Namespace locality

`workloadRef`, `configMap`, credential Secrets, and resolved Secrets must all
live in the **same namespace** as the `ConfigSync`. There is no cross-namespace
mode in v1.

## GitOps coexistence

Kohen merges only its owned fields. Argo CD / Flux must use **Server-Side
Apply**; no ignore rules are needed — see
[Getting Started & GitOps](./getting-started-and-gitops.md#gitops-coexistence).
