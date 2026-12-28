# Kohen

A Kubernetes operator for config that lives in its own git repository. Name a path and a
workload, and Kohen turns the files into a `ConfigMap`, mounts it, wires the secrets it
needs and does one rolling update per change.

```bash
helm install kohen oci://ghcr.io/ozimakov/kohen/charts/kohen \
  --namespace kohen-system --create-namespace --wait
```

```yaml
apiVersion: kohen.dev/v1beta1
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

- [Quickstart](https://github.com/ozimakov/kohen/blob/main/docs/quickstart.md): see it
  work with only a cluster
- [Chart values and all fields](https://github.com/ozimakov/kohen/blob/main/docs/reference.md)
- [Upgrading](https://github.com/ozimakov/kohen/blob/main/docs/upgrade-uninstall.md):
  Helm does not update CRDs, so apply the new one first

Requires Kubernetes 1.28 or later. Images and charts are signed with cosign.
