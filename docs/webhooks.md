# Sync on push

By default Kohen looks for new commits every `spec.sync.interval` (30 seconds). With the
receiver on, your git host tells it about a push and the affected syncs start at once.
Polling continues, so a lost webhook only means waiting for the next poll. Many teams do
not need this.

## 1. Turn it on

Create a Secret with a random token, and point the chart at it. Set `--version` to the
release you run; to upgrade as well, follow the
[upgrade guide](./upgrade-uninstall.md#helm-upgrade) first.

```bash
kubectl -n kohen-system create secret generic kohen-receiver \
  --from-literal=token="$(openssl rand -hex 32)"

helm upgrade kohen oci://ghcr.io/ozimakov/kohen/charts/kohen \
  --version 1.2.0 --namespace kohen-system --reset-then-reuse-values \
  --set receiver.enabled=true --set receiver.existingSecret=kohen-receiver
```

Kohen reads the token at start. After changing it, restart the operator:
`kubectl -n kohen-system rollout restart deploy/kohen`.

## 2. Make it reachable

The chart creates a Service, `kohen-receiver`. Route only the path `/hook` to it, over
HTTPS, with what you already use for ingress. For example:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: kohen-receiver
  namespace: kohen-system
spec:
  tls:
    - hosts: [kohen-hooks.example.com]
      secretName: kohen-hooks-tls
  rules:
    - host: kohen-hooks.example.com
      http:
        paths:
          - path: /hook
            pathType: Exact
            backend:
              service:
                name: kohen-receiver
                port: { name: http }
```

## 3. Add the webhook

On the config repository, add a webhook for push events with the URL
`https://kohen-hooks.example.com/hook` and the token, which this prints:

```bash
kubectl -n kohen-system get secret kohen-receiver -o jsonpath='{.data.token}' | base64 -d
```

| Git host | Setting |
| --- | --- |
| GitHub, Gitea, Forgejo | **Secret**, with content type `application/json` |
| GitLab | **Secret token** |
| Bitbucket Cloud | **Secret** |

For anything else, such as a CI job, send the same request yourself, with the
token in `TOKEN`:

```bash
body='{"ref":"refs/heads/main","repository":{"clone_url":"https://git.example.com/acme/platform-config.git"}}'
signature="$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$TOKEN" | sed 's/.* //')"
curl -fsS https://kohen-hooks.example.com/hook \
  -H "X-Hub-Signature-256: sha256=$signature" -d "$body"
```

## What it does

Kohen answers `202`, finds the `ConfigSync`s whose `source.url` is this repository and
whose `ref` was pushed, and sets the [`kohen.dev/sync-now`](./operations.md#force-sync)
annotation on them. HTTPS and SSH URLs of a repository count as the same. A `ConfigSync`
pinned to a commit is not affected.

A webhook cannot change what is synced or from where. Someone who has the token can only
make Kohen check your repositories earlier.

## If nothing happens

Look at the delivery log of your git host first.

| Answer | Meaning |
| --- | --- |
| `202` | Accepted. If no sync starts, compare `source.url` and `ref` with what was pushed |
| `400` | Not JSON (check the content type), or no repository in it |
| `401` | The token differs, or the request has no signature |
| `413` | The payload is larger than 2 MiB. The next poll picks up the push |
| `503` | Too many webhooks at once. The next poll picks up the push |

The metric `kohen_webhooks_total` counts requests by result.
