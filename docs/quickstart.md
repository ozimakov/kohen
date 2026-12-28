# Quickstart

See Kohen deliver config from git to a running app, in about five minutes. You need
`kubectl`, `helm` and a cluster you can experiment on, for example
[kind](https://kind.sigs.k8s.io/): `kind create cluster`. You do not need a config
repository: the demo reads
[`examples/quickstart/config`](../examples/quickstart/config) from this one.

CI runs these steps on every change
([`scripts/quickstart-test.sh`](../scripts/quickstart-test.sh)).

## 1. Install Kohen

```bash
helm install kohen oci://ghcr.io/ozimakov/kohen/charts/kohen \
  --namespace kohen-system --create-namespace --wait
```

## 2. Deploy an app

A plain nginx [`Deployment`](../examples/quickstart/app.yaml). It serves the nginx
welcome page and knows nothing about Kohen.

```bash
kubectl apply -f https://raw.githubusercontent.com/ozimakov/kohen/main/examples/quickstart/app.yaml
```

## 3. Point it at git

```bash
kubectl apply -f https://raw.githubusercontent.com/ozimakov/kohen/main/examples/quickstart/configsync.yaml
kubectl -n kohen-demo wait configsync/web --for=condition=Ready --timeout=3m
kubectl -n kohen-demo exec deploy/web -- wget -qO- http://127.0.0.1
```

```text
Hello from git, version 1
```

The [`ConfigSync`](../examples/quickstart/configsync.yaml) names a repository, a path
and a workload. Kohen turned the files under the path into a ConfigMap, mounted it
and rolled the Deployment.

## 4. Change the config

Normally you would push a commit. This is not your repository, so point the sync at
the next version instead:

```bash
kubectl -n kohen-demo patch configsync web --type=merge \
  -p '{"spec":{"path":"examples/quickstart/config/v2"}}'
kubectl -n kohen-demo get configsync web --watch
```

Once it is ready again, press Ctrl+C and look at the app:

```bash
kubectl -n kohen-demo exec deploy/web -- wget -qO- http://127.0.0.1
```

```text
Hello from git, version 2
```

Every pod was replaced once, and each carries the version it runs in the
`kohen.dev/config-sha` annotation.

To try it with real commits, fork the repository, set `spec.source.url` to your fork
and edit `index.html`. Kohen polls every 30 seconds, or
syncs at once with [webhooks](./webhooks.md).

## 5. Clean up

Deleting the `ConfigSync` gives the Deployment back as it was. nginx serves its
welcome page again.

```bash
kubectl -n kohen-demo delete configsync web
kubectl delete namespace kohen-demo
helm uninstall kohen -n kohen-system
```

## Next

- Use your own app and repository: [Getting started](./getting-started-and-gitops.md)
- Private repositories, secrets: [Getting started](./getting-started-and-gitops.md),
  [Secrets](./secrets.md)
- Is it the right tool? [Comparison](./comparison.md)
