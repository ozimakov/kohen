# Upgrade & uninstall

## Versioning (NFR10)

Kohen follows [Semantic Versioning](https://semver.org/):

- **MAJOR** — breaking API or behavior changes (new API version with conversion)
- **MINOR** — backward-compatible features
- **PATCH** — backward-compatible fixes

The Helm chart `version` and `appVersion` equal the product version.

### Product SemVer vs API version

- **Product** releases follow SemVer (`v1.0.0`, chart `version` / `appVersion`).
- The API is **`kohen.dev/v1beta1`** since 1.2. Fields are added, but not removed or
  changed incompatibly.
- **`kohen.dev/v1alpha1`** is the same API under its earlier name and keeps working in
  every 1.x release. Change `apiVersion` in your manifests when it suits you; objects in
  the cluster need no migration.

### CRD upgrade policy

- CRD changes ship in the Helm chart `crds/` directory and the plain manifest
  bundles (`kohen.yaml` cluster-scope, `kohen-namespaced.yaml` namespaced).
- **Helm installs CRDs but never upgrades them**
  ([Helm docs](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/)).
  Apply the new CRD yourself before `helm upgrade`, as shown below. An operator
  running against an older CRD keeps working, but the API server drops fields
  the old CRD does not know.
- **Compatible changes** (new optional fields, additional validation) need no
  further steps.
- **Breaking changes** require a new API version with
  conversion, and are not expected in 1.x.
- Always review the [CHANGELOG](../CHANGELOG.md) / release notes before upgrading
  across minor versions.

## Helm upgrade

Upgrades roll the operator Deployment when the image or config changes. Running
`ConfigSync` resources continue to reconcile.

```bash
VERSION=1.2.0
CHART=oci://ghcr.io/ozimakov/kohen/charts/kohen

# 1) CRDs
helm show crds "$CHART" --version "$VERSION" | kubectl apply --server-side -f -

# 2) Operator
helm upgrade kohen "$CHART" --version "$VERSION" \
  --namespace kohen-system \
  --reset-then-reuse-values \
  --wait
```

`--reset-then-reuse-values` needs Helm 3.14+. With an older Helm, pass your values
file with `-f` instead; `--reuse-values` fails when the new chart has values the
old one lacked.

If the first step reports a field manager conflict, the CRD was installed by
Helm; add `--force-conflicts`.

### From 1.0 or 1.1

Nothing restarts. Use `spec.basePaths` and `v1beta1` only after both steps: an older
operator removes fields it does not know from the objects it updates. Before you go back
to 1.1, change manifests that use them.

### From 1.0.0-rc.1

- Workloads that use an `ExternalSecret` as an environment variable restart once:
  rc.1 missed rotations in the secret store, so they may run with an old value.
  Others do not restart, as Kohen recognizes the version stamps rc.1 wrote.
- The first commit to a config repository after the upgrade restarts each workload
  synced from it once, even if its own files did not change. From then on only
  changes under `spec.path` do.
- `sourceAllowList` prefixes must name a full host and whole path segments.
  Replace entries such as `https://git.` or `https://github.com/acme/team-`; see
  [Git source allow-list](./security.md#git-source-allow-list).
- The operator does not start if its config has unknown keys. Compare your
  `operatorConfig` with [`values.yaml`](../deploy/helm/kohen/values.yaml).

**Verified behavior (A12):** after upgrade, existing syncs converge on new git
commits without manual intervention, and upgrading from the previous release
restarts no workload other than the ones named above. See `TestU3OperatorUpgrade` and `TestU3UpgradeFromRelease` in
[`test/e2e/lifecycle_test.go`](../test/e2e/lifecycle_test.go).

## Plain manifest upgrade

Apply the bundle of the new release (CRDs included; use `kohen-namespaced.yaml`
for namespaced scope):

```bash
kubectl apply --server-side --force-conflicts \
  -f https://github.com/ozimakov/kohen/releases/download/v1.2.0/kohen.yaml
kubectl -n kohen-system rollout status deploy/kohen
```

## Uninstall

```bash
helm uninstall kohen --namespace kohen-system
```

**Verified behavior (A12):**

- The operator Deployment, RBAC, and operator ConfigMap are removed.
- **User workloads keep running** with their current wiring, `ConfigMap`s, and
  version stamps.
- `ConfigSync` CRs remain in the cluster but are no longer reconciled.
- Kohen-owned `ConfigMap`s and applied `ExternalSecret`s are **not** deleted
  automatically on operator uninstall — only deleting a `ConfigSync` triggers
  prune/unwire (R11.3).

To fully remove Kohen's effect on a workload, delete the `ConfigSync` **before**
uninstalling the operator:

```bash
kubectl delete configsync <name> -n <namespace>
```

## Releases

Releases (`v*`) are published by
[`.github/workflows/release.yml`](../.github/workflows/release.yml):

| Artifact | Location |
| --- | --- |
| Operator image (amd64/arm64) | `ghcr.io/ozimakov/kohen:<version>` (+ `:latest` for non-prereleases) |
| Image SBOM + provenance | attached by `build-push-action` |
| Cosign signature (keyless) | image **by digest** (hard-fail) + Helm chart OCI tag |
| Helm chart (OCI) | `oci://ghcr.io/ozimakov/kohen/charts/kohen` |
| GitHub Release files | chart `.tgz`, `kohen.yaml`, `kohen-namespaced.yaml` (image tag pinned), `SHA256SUMS` |

### Cut a release

Merge a pull request to `main` that sets the new version. Merging releases it, so
wait for green checks first.

1. Set `version` and `appVersion` in `deploy/helm/kohen/Chart.yaml`, the version in
   the install commands, and a `## [<version>]` section in `CHANGELOG.md`, which
   becomes the release notes. `make release-package VERSION=<version>` packages
   locally; the pull request does a dry run of the whole workflow.
2. Merge. The workflow builds, pushes and signs the image and chart, then creates
   the tag and the GitHub Release.

If a run fails, re-run it, or merge a fix to the workflow: a version whose GitHub
Release has no `SHA256SUMS` is completed by the next run, from its tag if there is
one. Publishing a GitHub Release by hand starts the same workflow.

Prerelease releases (checkbox or `--prerelease`, or SemVer pre-release tags
like `-rc.1`) do **not** move the image `:latest` tag.

After the first publish, make the GHCR packages **public** if anonymous pulls
should work: Package settings → Change visibility → Public
(`kohen` image and `kohen/charts/kohen` chart).

### Project site

Source lives on **`main`** under [`site/`](../site/). Published by
[`.github/workflows/pages.yml`](../.github/workflows/pages.yml) with
`actions/deploy-pages` (no `gh-pages` branch). Served at
**https://kohen.zimakov.net/** (`site/CNAME`).

**One-time setup:**
1. Settings → Pages → Source **GitHub Actions**
2. DNS: `CNAME` record `kohen` → `ozimakov.github.io` (in the zimakov.net zone)
3. After GitHub verifies the domain, enable **Enforce HTTPS**
4. Optional: delete the legacy `gh-pages` branch if it still exists
