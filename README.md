# Kohen

[![CI](https://github.com/ozimakov/kohen/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/ozimakov/kohen/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ozimakov/kohen)](https://github.com/ozimakov/kohen/releases/latest)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](./LICENSE)

**Push a config change to git. Only the app that uses it rolls.**

Kohen is a Kubernetes operator for teams that keep application config in its own git
repository. Name a path and a workload, and Kohen turns the files into a `ConfigMap`,
mounts it, wires the secrets it needs and does one rolling update per change.

```yaml
apiVersion: kohen.dev/v1alpha1
kind: ConfigSync
metadata:
  name: checkout
  namespace: checkout
spec:
  source:
    url: https://github.com/acme/platform-config.git
  path: services/checkout/prod
  workloadRef:
    kind: Deployment
    name: checkout
```

```mermaid
flowchart LR
  repo[("Config repo")] -- "services/checkout/prod" --> kohen{{Kohen}}
  gitops["Argo CD, Flux, Helm, kubectl"] -- deploys --> app["checkout Deployment"]
  kohen -- "ConfigMap, mount, one rollout" --> app
```

- **No chart or image change.** Kohen adds the volume and mount to a workload that is
  already running, and removes them when you delete the `ConfigSync`.
- **One repository for everything.** A commit restarts only the workloads whose own
  path changed.
- **Every pod says which config it runs**, in an annotation. Roll back with
  `git revert`, or by pinning a tag or commit.
- **Safe when things break.** If git or a secret store is down, apps keep the last good
  config. A new secret has to resolve before anything rolls.
- **Works next to Argo CD and Flux.** CI runs it against both, with no ignore rules.
- **Secrets stay secret.** External Secrets Operator, Sealed Secrets and plain Secrets
  are wired by reference. Kohen does not read their values.

## Try it

You need a cluster you can experiment on, and nothing else: the demo config is in this
repository.

```bash
helm install kohen oci://ghcr.io/ozimakov/kohen/charts/kohen \
  --namespace kohen-system --create-namespace --wait

BASE=https://raw.githubusercontent.com/ozimakov/kohen/main/examples/quickstart
kubectl apply -f $BASE/app.yaml          # a plain nginx Deployment
kubectl apply -f $BASE/configsync.yaml   # its web page, from git
kubectl -n kohen-demo get configsync web --watch
```

The [quickstart](./docs/quickstart.md) continues from here: change the config, watch it
roll, and undo it all. For your own app, go to
[Getting started](./docs/getting-started-and-gitops.md).

Kohen supports Kubernetes 1.28 and later, on amd64 and arm64. Release images and charts
are signed ([how to verify](./docs/install.md#verify-a-release)).

## When to use Kohen — and when not

| Scenario | Use Kohen? | Notes |
| --- | --- | --- |
| Dedicated config repo drives a workload's `ConfigMap` + secret wiring + rollouts | **Yes** | Core use case |
| GitOps deploys the app; config lives in a **separate** config repo | **Yes** | Your GitOps tool must use [Server-Side Apply](./docs/reference.md#gitops-coexistence) |
| GitOps already renders the app **and** its `ConfigMap` from the same repo | No | A second reconciler adds no value |
| Config exceeds `ConfigMap` size (~1 MiB) or is a large file tree | No | Prefer a `git-sync`-to-volume pattern |
| You only need secrets from an external store | No | Use External Secrets Operator directly |
| You hand-author a `ConfigMap` and only want restart-on-change | No | Reloader (or similar) is enough |
| You want product feature toggles / experiments in code | No | Use a feature-flag platform |

Kohen next to Argo CD, Flux, Reloader and git-sync: [comparison](./docs/comparison.md).

## Documentation

- [Quickstart](./docs/quickstart.md) · [Install](./docs/install.md) ·
  [Getting started & GitOps](./docs/getting-started-and-gitops.md)
- [Configuration reference](./docs/reference.md) · [Concepts](./docs/concepts.md) ·
  [Secrets](./docs/secrets.md)
- [Operations](./docs/operations.md) · [Sync on push](./docs/webhooks.md) · [Troubleshooting](./docs/troubleshooting.md) ·
  [Security](./docs/security.md) · [Upgrade & uninstall](./docs/upgrade-uninstall.md)
- [Specification](./SPEC.md) · [Roadmap](./ROADMAP.md) · [Changelog](./CHANGELOG.md) ·
  [Project site](https://kohen.zimakov.net/)

## Contributing

Questions, bugs and ideas are welcome as
[issues](https://github.com/ozimakov/kohen/issues). To change code, start with
[CONTRIBUTING.md](./CONTRIBUTING.md). Report vulnerabilities as described in
[SECURITY.md](./SECURITY.md). Licensed under [Apache 2.0](./LICENSE).
