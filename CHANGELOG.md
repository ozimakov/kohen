# Changelog

All notable changes to Kohen are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [1.2.0] — 2026-12-28

New features, compatible with 1.1.0. The CRD changes, so
[update it](./docs/upgrade-uninstall.md) before the operator.

### Added

- The API is now `kohen.dev/v1beta1`. `v1alpha1` is the same API and keeps working in
  every 1.x release

- `spec.basePaths`: config that several apps or environments share. A file in
  `spec.path` replaces the shared one
- [Sync on push](./docs/webhooks.md): an optional receiver for webhooks from GitHub,
  GitLab, Gitea, Forgejo and Bitbucket (`receiver.enabled`)
- A [quickstart](./docs/quickstart.md) that needs only a cluster, a
  [comparison](./docs/comparison.md) with other tools and how to
  [verify a release](./docs/install.md#verify-a-release)

## [1.1.0] — 2026-12-28

New features, compatible with 1.0.0. The CRD changes, so
[update it](./docs/upgrade-uninstall.md) before the operator.

### Added

- `spec.suspend` pauses a sync without deleting it: nothing is fetched or changed,
  and `Ready` reports `Unknown/Suspended`. `kubectl get configsync` shows the
  reason of the `Ready` condition
- `DaemonSet` targets (`workloadRef.kind: DaemonSet`)
- Sealed Secrets: a `SealedSecret` under `spec.path` is applied, and the workload
  rolls once it is unsealed
- `ca.crt` in the git credential Secret trusts a private CA for HTTPS, so
  self-hosted git no longer needs `insecure-skip-tls-verify`
- Helm chart: `ServiceMonitor`, `PodDisruptionBudget`, `NetworkPolicy` (all off by
  default), `extraEnv`, and a size limit for the checkout volume
  (`tmpVolume.sizeLimit`, 2Gi)
- Helm chart: `values.schema.json` rejects misspelled or malformed values

### Documentation

- Argo CD (with Server-Side Apply) and Flux need no ignore rules next to Kohen.
  CI now verifies this against both

## [1.0.0] — 2026-12-28

First stable release. The API group/version is `kohen.dev/v1alpha1` (see
[`docs/upgrade-uninstall.md`](./docs/upgrade-uninstall.md), which also covers
upgrading from 1.0.0-rc.1). Changes since 1.0.0-rc.1:

### Security

- `sourceAllowList` URL prefixes match the exact host and whole path segments.
  `https://github.com` used to allow `https://github.com.evil.example` and
  `https://github.com@evil.example`. **Breaking:** partial prefixes such as
  `https://git.` or `https://github.com/acme/team-` no longer match
- HTTP redirects must satisfy `sourceAllowList`, and blocked addresses are
  checked when connecting, which closes a DNS rebinding gap, for SSH too
- The operator refuses to start on unknown config keys or malformed
  `sourceAllowList` entries instead of ignoring them
- Log redaction covers overlapping secrets completely, and credentials embedded in
  `source.url`
- Response bodies of git servers no longer appear in status and events

### Fixed

- A commit that does not change the files under `spec.path` no longer restarts
  the workload; changing `spec.path` or `spec.source.ref` at the same commit now
  does when the content differs. The config version is
  `git:<commit>-cfg:<content-hash>[-sec:<hash>]`; stamps written by 1.0.0-rc.1
  are recognized, so upgrading alone does not restart a workload (one exception
  below), but the first commit after it does once
- Edits to `wiring`, `configMap.name`, and `secretRefs` reach the workload right
  away instead of with the next commit, and wiring that another client stripped
  is restored
- Changing `workloadRef` removes Kohen's fields from the previous workload once
  the new one is wired
- An `ExternalSecret` whose `spec.target.name` differs from its own name is wired
  to the Secret it creates, not to a nonexistent one
- Replaced ConfigMaps and removed ExternalSecrets are deleted only after the
  rollout, also that of a workload the sync moved away from, so pods of the
  previous version can still start. An ExternalSecret that `secretRefs` still names
  is kept
- A value rotated in the secret store reaches workloads that use it as an
  environment variable through an ExternalSecret. **Upgrading restarts these
  workloads once**, as they may run with an outdated value
- Deleting one of two ConfigSyncs that target the same workload leaves the other
  one's wiring in place
- A long error, such as an HTML error page from a git server, no longer prevents
  the status update, which left an outdated `Ready=True`
- Switching `rollout` between `auto` and `none` does not restart the workload
- `ContainerNotFound` and `WireFailed` are reported by name in metrics
- The one-`ConfigSync`-per-workload check no longer passes when it cannot list
  ConfigSyncs, and `ProgressDeadlineExceeded` is counted once per stuck rollout
- One slow or unresponsive git server no longer blocks every other sync: up to
  `maxConcurrentReconciles` (10) run at once, at most half of them against the same
  host, and a fetch ends after `gitTimeout` (2m), for SSH too
- Failing syncs keep their retry backoff (1s to 5 min) instead of retrying at once
  when the error text changes
- The operator no longer keeps every ConfigMap, Deployment and StatefulSet of the
  cluster in memory
- A StatefulSet with a rolling-update `partition` reaches `RolloutComplete`
- `sync.interval` below 5s is treated as 5s
- Checkouts left behind by a crashed container are removed at startup

### Changed

- SSH sources use the user from the URL (default `git`), and report a missing
  `ssh-privatekey` as `AuthFailed`
- Project site deploy: publish `site/` from **`main`** via GitHub Actions Pages
  (`actions/deploy-pages`); stop publishing an orphan `gh-pages` branch
- Site and docs: position Kohen as a **Kubernetes-native** operator (native
  ConfigMaps/Secrets, no sidecars or private volumes)
- Release publishing automation: SemVer validation, dry-run packaging,
  digest-based cosign, OCI chart under `ghcr.io/ozimakov/kohen/charts`,
  pinned manifest image tags, `SHA256SUMS`, prerelease-aware `:latest`
- Release workflow triggers on **GitHub Release `published`** and attaches
  artifacts to that release (replacing tag-push → create-release)
- Dependencies: go-git 5.19, controller-runtime 0.25, Kubernetes libraries 0.37,
  Go 1.27 toolchain; CI runs `govulncheck` and Dependabot is enabled
- CI matrix: Kubernetes 1.37 (Helm and plain manifests) and 1.31

## [1.0.0-rc.1] — 2026-07-19

First public build.

### Added

- Config-only and secret-aware `ConfigSync` operator (ESO + native Secret)
- Helm chart + cluster-scoped and namespaced plain-manifest bundles
- Multi-arch release pipeline (amd64/arm64 image, Helm OCI chart, SBOM, cosign)
- Docs suite + project site (`site/`) for GitHub Pages
- U3 acceptance gate automating A1–A12 on kind

### Fixed (pre-tag gap review)

- Retract `kohen-stamp` object annotation on `ConfigSync` deletion
- Reset stale `status.rolloutInProgress` on `rollout: none` and wiring failures
- Skip workload Wire/Stamp writes when the version stamp already matches (A3)
- Observability: secret resolution transition events; apply/prune/wire metrics;
  stuck rollout (`ProgressDeadlineExceeded`) maps to Ready=Degraded

### Documentation

- SPEC promoted from Draft v0.6 to **v1.0**
- Closed nested-path key separator (`__`); documented poll-bounded rotation
- Kubernetes floor aligned to **1.28+**; SECURITY supports **1.0.x**

[Unreleased]: https://github.com/ozimakov/kohen/compare/v1.2.0...main
[1.2.0]: https://github.com/ozimakov/kohen/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/ozimakov/kohen/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/ozimakov/kohen/compare/1.0.0-rc.1...v1.0.0
[1.0.0-rc.1]: https://github.com/ozimakov/kohen/releases/tag/1.0.0-rc.1
