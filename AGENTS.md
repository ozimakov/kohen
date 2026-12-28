# Notes for coding agents

[`CONTRIBUTING.md`](./CONTRIBUTING.md) applies to you too. This file adds what is easy
to get wrong. [`SPEC.md`](./SPEC.md) defines behavior; change it in the same pull request
as the code.

## Where things are

| Path | What |
| --- | --- |
| `api/v1alpha1/` | The `ConfigSync` type and its validation. `hack/crd-versions` serves it as `v1beta1` too |
| `internal/controller/` | The reconcile loop |
| `internal/git/` | Fetching, credentials, URL guards |
| `internal/render/`, `internal/apply/`, `internal/wire/`, `internal/rollout/` | Files → `ConfigMap` → mount → rolling update |
| `internal/receiver/` | Push webhooks |
| `internal/secret/`, `internal/manifest/` | Secret backends, manifests read from git |
| `deploy/helm/kohen/` | The chart |
| `test/e2e/` | Tests on kind; see [`test/README.md`](./test/README.md) |
| `site/` | kohen.zimakov.net, published from `main` |

## Rules that hold everywhere

- Write objects with Server-Side Apply as field manager `kohen`, and only fields that
  Kohen owns. Do not take fields from another manager.
- If fetching or resolving fails, keep what is running. Never prune after a failed fetch.
- An unchanged config means no write to the workload.
- No secret value in logs, events, status, metrics or error text.
- No references across namespaces.
- New network access goes through the URL guards in `internal/git`.

## Working

1. Write the failing test first.
2. After a change to API types or RBAC markers: `make generate manifests`, and commit
   the result.
3. Update `docs/reference.md` and `CHANGELOG.md` for anything a user can see.
4. Run `make verify`, and `make test-integration` for controller changes. End-to-end
   tests need Docker and also run in CI.

## Releasing

Merging a new `version` and `appVersion` in `deploy/helm/kohen/Chart.yaml` to `main`
builds, signs and publishes the release, then creates the tag. In the same pull request,
add the changelog section and update the version in `docs/install.md`, `docs/webhooks.md` and
`docs/upgrade-uninstall.md`.
