# Configuration reference

Every feature currently shipped.

## `ConfigSync` spec

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `source.url` | string (required) | — | Repository URL over HTTPS or SSH. |
| `source.ref` | string | `main` | Branch, tag, or commit SHA. Branch = moving; tag/commit = immutable pin (use to roll back). |
| `source.authSecretRef.name` | string | — | Name of a git-credential `Secret` in the same namespace (see [authentication](#private-repository-authentication)). |
| `path` | string (required) | — | Repository-relative path whose files are rendered. Must not start with `/` or contain `..`. |
| `basePaths` | list (max 8) | — | Paths with config that several apps or environments share. See [shared config](#shared-config). |
| `workloadRef.kind` | `Deployment` \| `StatefulSet` \| `DaemonSet` | — | Target workload kind. |
| `workloadRef.name` | string (required) | — | Target workload name (same namespace). |
| `configMap.name` | string | `<workloadRef.name>-config` | Name of the rendered `ConfigMap`. |
| `wiring.container` | string | first container | Container to wire the volume/mount into. |
| `wiring.mountPath` | string | `/etc/kohen/config` | Mount path for the config volume. Never uses `subPath` (so live updates work). |
| `rollout` | `auto` \| `none` | `auto` | See [rollout modes](#rollout-modes). |
| `sync.interval` | duration | `30s` | Polling interval between reconciles; 5s at least. [Webhooks](./webhooks.md) avoid the wait. |
| `suspend` | bool | `false` | Stop syncing and leave the `ConfigMap` and workload as they are. |
| `secretRefs[]` | list (max 32) | — | Secrets the config references, surfaced as files or env vars. See [secret references](#secret-references). |
| `secretRefs[].name` | DNS-1123 ≤50 | — | Stable reference name (status/events key). |
| `secretRefs[].surface.rolloutOnRotate` | bool | `true` | When `surface.as=env`, whether secret rotation advances the config version and rolls the workload. Ignored for `as: file` (kubelet delivers in place). |

The rendered file tree maps to `ConfigMap` keys; `/` in a nested file name maps
to `__` in the key. Rendering fails closed if the result exceeds the ~1 MiB
`ConfigMap` limit (`Rendered=False/Oversize`).

## Shared config

`basePaths` adds files from other paths of the same repository, so that common config
does not have to be copied into every environment:

```yaml
spec:
  basePaths:
    - common                     # everyone
    - services/checkout/common   # every environment of checkout
  path: services/checkout/prod
```

The workload gets the files of all three. If the same file is in several, the last one
wins, and `path` comes after all `basePaths`. Kohen replaces whole files and never merges
their contents; an app that reads several files in order can do that itself. An
`ExternalSecret` or `SealedSecret` in a base path is applied like one in `path`.

A change to a shared file rolls every workload that gets it. A file that `path` replaces
does not count.

A base path cannot contain `path` or lie within it, so keep shared files in a sibling
directory.

## Secret references

`spec.secretRefs[]` lets a workload consume secrets alongside its config. Two
backends are supported: `externalSecret` (an External Secrets Operator
`ExternalSecret`, applied from git and awaited) and `nativeSecret` (a
pre-existing `Secret`, or the one behind a `SealedSecret` in git). Each is surfaced as a `file` (mounted volume, live
in-place updates) or `env` (a `valueFrom.secretKeyRef` entry, rotation rolls the
workload unless `rolloutOnRotate: false`). Kohen never reads the secret value;
the readiness policy fails closed on first resolution and fails safe (last-good)
on a transient outage. Rotation is detected on the sync poll interval (≤
`sync.interval`). See the full [secret integration guide](./secrets.md) for
schema, rotation, guard rails, and the Vault-via-ESO decision tree.

```yaml
spec:
  secretRefs:
    - name: db                # native Secret, as an env var
      backend: nativeSecret
      nativeSecret: { name: checkout-db }
      surface:
        as: env
        envVar: DB_PASSWORD
        key: password
        rolloutOnRotate: true   # default; set false to skip rollout on env rotation
    - name: api               # ESO ExternalSecret (committed to git), as a file
      backend: externalSecret
      externalSecret: { name: checkout-api }
      surface: { as: file, mountPath: /etc/checkout/api }
```

## Rollout modes

| Mode | Behavior on a config change |
| --- | --- |
| `auto` (default) | Updates the `ConfigMap`, stamps `kohen.dev/config-sha` on the **pod template**, and triggers **exactly one** rolling update. Commits that do not change files under `spec.path` cause no rollout, so many workloads and environments can share one config repo. Requires a rolling strategy — `OnDelete` StatefulSets and DaemonSets / `Recreate` Deployments surface `UnsupportedStrategy`. |
| `none` | Updates the `ConfigMap` (mounted files update in place) and records the version on the **workload object** annotation, with **no rollout**. Use for apps that reload config without restarting. |

## Private repository authentication

Create a `Secret` in the **same namespace** as the `ConfigSync`, labeled
`kohen.dev/git-credential=true` (enforced at reconcile time), and reference it
from `spec.source.authSecretRef`. Recognized keys:

| Key | Purpose |
| --- | --- |
| `username` | HTTPS username. |
| `password` | HTTPS password. |
| `token` | HTTPS token (used as the password when `password` is unset). |
| `ssh-privatekey` | PEM-encoded SSH private key (use an `ssh://…` / `git@…` URL). |
| `ssh-passphrase` | Passphrase for the SSH key, if any. |
| `known_hosts` | SSH `known_hosts` for host-key verification. |
| `ca.crt` | PEM bundle of private CAs to trust for HTTPS, in addition to the system's. Needs no username or password if the repository is public. |
| `insecure-skip-tls-verify` | `"true"` to skip TLS verification — only honored when the operator is installed with `allowInsecureGitTLS=true`. |
| `insecure-ignore-host-key` | `"true"` to skip SSH host-key checks — same gating. |

Credentials are never written to logs, events, or status; on failure the
`ConfigSync` goes `Degraded` with a redacted `AuthFailed` event.

## Operator / Helm configuration

Install-time values (see [`deploy/helm/kohen/values.yaml`](../deploy/helm/kohen/values.yaml)):

| Value | Default | Purpose |
| --- | --- | --- |
| `scope` | `cluster` | `cluster` (watch all namespaces; installs a `ClusterRole`) or `namespaced` (watch the release namespace only; installs a `Role`). |
| `image.repository` / `image.tag` | `ghcr.io/ozimakov/kohen` / chart appVersion | Operator image. |
| `replicaCount` / `leaderElection.enabled` | `1` / `true` | HA-safe defaults. |
| `operatorConfig.sourceAllowList` | `[]` (all allowed) | Restrict git hosts / URL prefixes usable as sources (`R-AUTH.3`). Recommended in production. |
| `operatorConfig.secretStoreAllowList` | `[]` (no restriction) | Names of secret stores an applied `ExternalSecret` may reference (`R-AUTH.4`). Recommended in production. See the [secret guide](./secrets.md#7-guard-rails-operatorplatform-team). |
| `operatorConfig.maxDegradedDuration` | `15m` | How long to serve last-good before surfacing `MaxDegradedExceeded`. |
| `operatorConfig.allowInsecureGitTLS` | `false` | Permit per-source `insecure-skip-tls-verify` / `insecure-ignore-host-key`. Keep `false` in production. |
| `operatorConfig.maxConcurrentReconciles` | `10` | `ConfigSync`s processed at once. One git host can use half of them. |
| `operatorConfig.gitTimeout` | `2m` | Limit for a single git fetch. |
| `metrics.service.enabled` / `.port` | `true` / `8080` | Prometheus metrics endpoint. |
| `metrics.serviceMonitor.enabled` | `false` | Create a `ServiceMonitor` (Prometheus Operator). |
| `receiver.enabled` / `.existingSecret` / `.port` | `false` / — / `80` | Accept [push webhooks](./webhooks.md). The Secret holds the shared secret in `token`. |
| `podDisruptionBudget.enabled` | `false` | Create a `PodDisruptionBudget`; use with `replicaCount` > 1. |
| `networkPolicy.enabled` / `.egressPorts` | `false` / `[443, 6443, 22]` | Restrict the operator to DNS and these ports. `.metricsFrom` and `.receiverFrom` limit who can reach it. |
| `tmpVolume.sizeLimit` | `2Gi` | Disk limit for git checkouts. |
| `extraEnv` | `[]` | Extra environment variables, e.g. `HTTPS_PROXY`. |
| `resources`, `podSecurityContext`, `securityContext` | hardened | Non-root, read-only rootfs, dropped caps, seccomp `RuntimeDefault`. |

Regardless of the allow-list, Kohen always blocks source hosts that resolve to
loopback, link-local (incl. the `169.254.169.254` metadata endpoint),
unspecified, or multicast addresses, and re-screens every HTTP redirect hop
(see [security hardening](./security.md)).

## Annotations

| Annotation | On | Purpose |
| --- | --- | --- |
| `kohen.dev/sync-now` | `ConfigSync` | Set to any value to force an immediate reconcile; Kohen clears it. |
| `kohen.dev/config-sha` | pod template (auto) or workload object (none) | The stamped config version. |
| `kohen.dev/git-credential` | `Secret` (label) | Must be `true` for a Secret to be usable as git credentials. |

## Status & conditions

`status` exposes `observedGeneration`, `sourceCommit`, `configVersion`,
`workloadVersion`, `rolloutInProgress`, per-reference `secretRefs` (including
sticky `established`), and per-step conditions: `Fetched`, `Rendered`,
`ManifestsApplied`, `SecretsReady`, `WorkloadWired`, `RolloutComplete`, and the
overall `Ready`. Short name: `kubectl get cs`. Common failure reasons and the
first action to take:

| Reason | Condition | First action |
| --- | --- | --- |
| `FetchFailed` | `Fetched=False` | Check URL/ref/network; Kohen serves last-good and auto-recovers. |
| `AuthFailed` | `Fetched=False` | Verify the credential Secret exists, is labeled, and has the right keys. |
| `SourceNotAllowed` | `Fetched=False` | Fix `operatorConfig.sourceAllowList` or the URL (or a blocked-IP source). |
| `PathNotFound` | `Fetched=False` | Correct `spec.path` for the ref. |
| `Oversize` | `Rendered=False` | Reduce/split config (~1 MiB `ConfigMap` limit). |
| `TreeSafetyViolation` / `InvalidKey` / `KeyConflict` | `Rendered=False` | Remove unsafe files / fix file names/collisions. |
| `StoreNotAllowed` / `ManifestKindNotAllowed` / `ManifestNamespaceViolation` | `ManifestsApplied=False` | Fix the committed `ExternalSecret` or the store allow-list (see the [secret guide](./secrets.md#9-troubleshooting)). |
| `AwaitingFirstResolution` | `SecretsReady=False` | A never-wired secret isn't resolvable yet; no rollout until it resolves. Create the `Secret` / make the `ExternalSecret` Ready. |
| `DegradedServingLastGood` | `SecretsReady=False` | An established secret went transiently not-ready; workload keeps running last-good and auto-recovers. |
| `WorkloadNotFound` | `WorkloadWired=False` | Create the target workload or fix `workloadRef`. |
| `ContainerNotFound` | `WorkloadWired=False` | Fix `wiring.container`; the workload has no container with that name. |
| `UnsupportedStrategy` | `WorkloadWired=False` | Use a rolling strategy, or `rollout: none`. |
| `ApplyConflict` | `WorkloadWired=False` | Another manager declares a field Kohen owns; see [GitOps coexistence](#gitops-coexistence). |
| `SingletonViolation` | `WorkloadWired=False` | Only one `ConfigSync` may target a workload; remove the duplicate. |
| `MaxDegradedExceeded` | `SecretsReady=False` | Degraded past `maxDegradedDuration`; investigate the underlying `SecretsReady` failure. |

## GitOps coexistence

Kohen merges only its owned fields (the `kohen-config` volume/mount and the
`kohen.dev/config-sha` annotation) via Server-Side Apply. It runs next to Argo CD
with `ServerSideApply=true` and to Flux without ignore rules, which CI verifies
against both. Client-side and whole-object appliers can strip Kohen's fields and
are not supported. Snippets are in the
[runbook](./getting-started-and-gitops.md#gitops-coexistence).
