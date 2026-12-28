# Operations (kubectl-first)

Kohen v1 ships without a dedicated CLI (SPEC §15, N7). Use `kubectl` for day-2
operations.

## Status

Printer columns:

```bash
kubectl get configsync -A
# READY  SOURCE-COMMIT  CONFIG-VERSION  WORKLOAD-VERSION  AGE
```

Detailed conditions:

```bash
kubectl describe configsync <name> -n <namespace>
```

Key status fields:

| Field | Meaning |
| --- | --- |
| `status.observedGeneration` | Last reconciled `.metadata.generation` |
| `status.sourceCommit` | Commit the ref currently resolves to |
| `status.configVersion` | Desired rollout identity: `git:<commit>-cfg:<content-hash>[-sec:<hash>]`, where `git` is the commit that last changed this config |
| `status.workloadVersion` | Stamped version on the workload |
| `status.wiredWorkloads` | Workloads that use this sync's config: the target and, after a `workloadRef` change, the previous one until its pods are replaced |
| `status.rolloutInProgress` | Rolling update in flight |
| `status.secretRefs[].established` | Sticky: reference was resolved as part of a wired version (fail-safe eligibility) |

Correlate with the workload annotation:

```bash
kubectl get deploy <workload> -n <ns> \
  -o jsonpath='{.spec.template.metadata.annotations.kohen\.dev/config-sha}'
```

## Force sync

Trigger an immediate reconcile (Kohen clears the annotation):

```bash
kubectl annotate configsync/<name> -n <ns> \
  kohen.dev/sync-now="$(date +%s)" --overwrite
```

To do this on every push, turn on the [webhook receiver](./webhooks.md).

## Pause a sync

Freeze a workload's config during an incident or a migration:

```bash
kubectl patch configsync/<name> -n <ns> --type=merge -p '{"spec":{"suspend":true}}'
```

Kohen then fetches and changes nothing, and `Ready` is `Unknown/Suspended`. Set
`suspend` to `false` to resume. To stop rollouts but keep the `ConfigMap` up to
date, use `rollout: none` instead.

## Pin / rollback

Point `spec.source.ref` at a tag or commit SHA:

```bash
kubectl patch configsync/<name> -n <ns> --type=merge \
  -p '{"spec":{"source":{"ref":"<tag-or-sha>"}}}'
```

Or revert the branch in git and wait for the next poll / force-sync.

## Verify from git

The config repository is the source of truth. Diff locally:

```bash
git diff <old-sha> <new-sha> -- path/to/config
```

## Multi-workload pattern (R-SINGLETON)

**One `ConfigSync` per workload.** Multiple workloads sharing the same git path
each get their own `ConfigSync` (and their own `ConfigMap` name). Kohen dedupes
git fetches by repo+commit, but each sync owns its objects independently.

A second `ConfigSync` targeting the same `workloadRef` degrades with
`SingletonViolation`.

## Metrics & health

The operator exposes Prometheus metrics on port 8080 and health endpoints on
8081 (`/healthz`, `/readyz`). With the Prometheus Operator, set
`metrics.serviceMonitor.enabled=true` (and `metrics.serviceMonitor.labels` if your
Prometheus selects by label). Two alerts cover most needs:

```yaml
- alert: KohenSyncDegraded
  expr: kohen_configsync_degraded == 1
  for: 15m
- alert: KohenOperatorDown
  expr: absent(up{job=~".*kohen.*"} == 1)
  for: 5m
```

## Operator footprint (T6 / NFR3)

Default chart requests/limits (single replica):

| Resource | Request | Limit |
| --- | --- | --- |
| CPU | `50m` | `500m` |
| Memory | `64Mi` | `256Mi` |

Scale envelope (NFR3): **hundreds** of `ConfigSync`es per operator instance is
the design target. Memory stays bounded because ConfigMaps and workloads are
watched as metadata only, and Secret informers are restricted to labeled git
credentials; secret rotation for referenced Secrets is poll-bounded
(≤ `sync.interval`). Size the operator up if you run many syncs with large
rendered ConfigMaps or frequent git fetches.

| `operatorConfig` | Default | Raise it when |
| --- | --- | --- |
| `maxConcurrentReconciles` | `10` | Syncs lag although the operator is idle (`workqueue_depth{name="configsync"}` stays above 0) |
| `gitTimeout` | `2m` | `Fetched=False` reports that git did not finish in time on a large repository |

One git host can occupy half of `maxConcurrentReconciles`, and one namespace all
but one, so an unresponsive server does not hold up syncs from other hosts.

A failing sync is retried after 1s, then with doubling delays up to 5 minutes.
Set `kohen.dev/sync-now` to retry at once.

## Troubleshooting

See the [troubleshooting guide](./troubleshooting.md) for the full symptom →
condition → action matrix.
