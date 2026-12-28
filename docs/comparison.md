# Comparison

Kohen covers one case: config lives in its own git repository, and it has to reach a
workload that something else deploys. Here is what other tools do in that case, and when
they are the better choice.

| | Reads config from git | Delivers it as | Rolls the workload when config changes | Needs a change to the app's manifests |
| --- | --- | --- | --- | --- |
| **Kohen** | Yes | `ConfigMap`, mounted for you | Yes, once per change to the app's path | No |
| **Argo CD or Flux alone** | Yes | Whatever your manifests define | With a content hash in the name or a checksum annotation | Yes, the volume and the hash |
| **Reloader** | No | — | Yes, for any `ConfigMap` or `Secret` | Usually an annotation |
| **git-sync** | Yes | Files in a shared volume | No, the app rereads files or handles a hook | Yes, a sidecar and a volume |

## Argo CD or Flux alone

If config sits next to the app's manifests, stay with your GitOps tool. Kustomize's
[`configMapGenerator`](https://github.com/kubernetes-sigs/kustomize/blob/master/examples/configGeneration.md)
puts a content hash in the ConfigMap's name, so each change rolls the workload.

With a separate config repository, Argo CD can combine
[several sources](https://argo-cd.readthedocs.io/en/stable/user-guide/multiple_sources/)
in one `Application`. That works well when the config is Helm values or Kubernetes
manifests. For plain files (`application.yaml`, feature lists, routing rules), you still
have to generate the ConfigMap, mount it and hash it for every app.

Kohen does that part, and leaves the deployment to Argo CD or Flux.

## Reloader

[Reloader](https://github.com/stakater/Reloader) restarts workloads when a `ConfigMap` or
`Secret` they use changes, whoever changed it. Choose it if something already writes your
ConfigMaps. It does not read git, and supports more workload kinds than Kohen does.

Do not point both at the same ConfigMap: each would roll the workload.

## git-sync

[git-sync](https://github.com/kubernetes/git-sync) runs as a sidecar and pulls a
repository into a shared volume. Choose it for content larger than a ConfigMap (about
1 MiB), or for apps that must pick up files without a restart from a whole repository
tree. Each pod pulls from git by itself, so each needs access to it.

## External Secrets Operator, Sealed Secrets

These create `Secret`s. Kohen does not replace them: it
[wires the Secrets they create](./secrets.md) into the workload, next to the config that
refers to them.

## When Kohen is the wrong tool

- Config and manifests share a repository and a release cycle.
- One app has more than about 1 MiB of config.
- You need templating or per-user feature flags.
- The workload is not a `Deployment`, `StatefulSet` or `DaemonSet`.
