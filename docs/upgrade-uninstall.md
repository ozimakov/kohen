# Upgrade & uninstall

## Versioning (NFR10)

Kohen follows [Semantic Versioning](https://semver.org/):

- **MAJOR** — breaking API or behavior changes (new API version with conversion)
- **MINOR** — backward-compatible features
- **PATCH** — backward-compatible fixes

The Helm chart `version` and `appVersion` equal the product version.

### Product SemVer vs API version

- **Product** releases follow SemVer (`v1.0.0`, chart `version` / `appVersion`).
- The served CRD API in v1.0.x is **`kohen.dev/v1alpha1`**. That is intentional:
  the alpha API version signals that a future `v1beta1`/`v1` may introduce
  conversion. Within `1.0.x`, compatible field additions are preferred over
  breaks.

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
- **Breaking changes** require a new API version (`v1beta1`, etc.) with a
  conversion webhook — not expected in v1.0.x.
- Always review the [CHANGELOG](../CHANGELOG.md) / release notes before upgrading
  across minor versions.

## Helm upgrade

Upgrades roll the operator Deployment when the image or config changes. Running
`ConfigSync` resources continue to reconcile.

```bash
VERSION=1.0.0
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
  -f https://github.com/ozimakov/kohen/releases/download/v1.0.0/kohen.yaml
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

Tagged releases (`v*`) publish via
[`.github/workflows/release.yml`](../.github/workflows/release.yml):

| Artifact | Location |
| --- | --- |
| Operator image (amd64/arm64) | `ghcr.io/ozimakov/kohen:<version>` (+ `:latest` for non-prereleases) |
| Image SBOM + provenance | attached by `build-push-action` |
| Cosign signature (keyless) | image **by digest** (hard-fail) + Helm chart OCI tag |
| Helm chart (OCI) | `oci://ghcr.io/ozimakov/kohen/charts/kohen` |
| GitHub Release files | chart `.tgz`, `kohen.yaml`, `kohen-namespaced.yaml` (image tag pinned), `SHA256SUMS` |

### Cut a release

Publishing is driven by a **GitHub Release** (not a bare tag push). Creating /
publishing the release runs [`.github/workflows/release.yml`](../.github/workflows/release.yml),
which builds the image, pushes the chart, signs artifacts, and **attaches**
files to that same release.

```bash
# 1) Rehearse packaging (Actions → Release → dry_run=true), or locally:
make release-package VERSION=1.0.0-rc.1

# 2) Publish a GitHub Release for the tag (UI or CLI). Example with gh:
git checkout main && git pull
gh release create v1.0.0-rc.1 \
  --title "v1.0.0-rc.1" \
  --notes-file dist/release-notes.md \
  --prerelease \
  --target main
# → triggers the Release workflow; assets appear on the release when it finishes.
```

Or in the GitHub UI: **Releases → Draft a new release →** choose/create tag
`v1.0.0-rc.1` → **Publish release**.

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
