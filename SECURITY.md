# Security Policy

## Supported versions

| Version | Supported |
| --- | --- |
| Latest 1.x minor release | Yes |
| Older releases and release candidates | No |

## Reporting a vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Use [**Report a vulnerability**](https://github.com/ozimakov/kohen/security/advisories/new)
(private to the maintainers). If the form is not available, open an issue that asks
for a private contact and says nothing about the vulnerability. Include:

- A description of the issue
- Steps to reproduce
- Impact assessment
- Suggested fix (if any)

We aim to acknowledge reports within 5 business days.

## Security architecture

See [`docs/security.md`](./docs/security.md) and
[`docs/adr/000-threat-model.md`](./docs/adr/000-threat-model.md).

## Automated assurance

- Secret-leak scanners on reconcile/logging packages (R8.3, NFR9)
- RBAC and pod-security conformance tests (A9)
- Abuse-case regression suite (A11)
