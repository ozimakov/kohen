# Roadmap

What is planned, in order, and why. Behavior is specified in
[`SPEC.md`](./SPEC.md); shipped changes are in [`CHANGELOG.md`](./CHANGELOG.md).

## 1.2: ready for new users (done)

1.1 was complete for the case it was built for. These are the questions someone who
finds the project today would stop at, so they come before we tell people about it.

1. **"Can I see it work?"** A [quickstart](./docs/quickstart.md) that needs only a
   cluster and that CI runs, a [comparison](./docs/comparison.md) with the usual tools,
   and a project page that shows the thing instead of describing it.
2. **"Where do I put config that all environments share?"** One `path` means copying
   common files into every environment. [`basePaths`](./docs/reference.md#shared-config) adds
   shared files, and a file in `path` replaces the shared one. No templating.
3. **"Do I have to wait for a poll?"** An optional [receiver](./docs/webhooks.md) takes
   push webhooks from GitHub, GitLab and others. Polling stays, so a lost webhook only costs time.
4. **"Is it still alpha?"** The API is now `v1beta1`, with a
   [compatibility promise](./docs/upgrade-uninstall.md#product-semver-vs-api-version).
   `v1alpha1` keeps working in 1.x.

## Next, when someone needs it

From here, what users run into decides. Open an [issue](https://github.com/ozimakov/kohen/issues) if one of these stops you:

- Rotated secrets picked up at once instead of at the next poll
- A preview of what a change would do before it is merged
- Verification of signed commits
- Policy for clusters shared by teams that do not trust each other
- Progressive rollouts (Argo Rollouts)

SPEC §19 has the full backlog.

## Not planned

Templating, storing secrets, deploying applications, and config larger than a
`ConfigMap`. Other tools do these well; see the [comparison](./docs/comparison.md).
