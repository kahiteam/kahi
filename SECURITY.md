# Security Policy

## Supported Versions

| Version                                              | Supported                                    |
| ---------------------------------------------------- | -------------------------------------------- |
| latest minor (`0.1.x` today; latest `1.x` after 1.0) | Yes                                          |
| previous minor                                       | Security fixes for 30 days after a new minor |
| older pre-release alphas/betas                       | No                                           |

Kahi is pre-1.0: the current supported line is the latest `0.x` minor. Only the
latest minor release receives security updates. Once a new minor is released,
the previous minor is supported for 30 days to allow time for upgrades. The
same policy applies to `1.x` after the 1.0 release.

## Reporting a Vulnerability

**Do not open a public issue for security vulnerabilities.**

### Primary Channel: GitHub Private Vulnerability Reporting

Use [GitHub private vulnerability
reporting](https://github.com/kahiteam/kahi/security/advisories/new)
to submit a report directly through the repository. This keeps the report
confidential and allows us to collaborate on a fix before public disclosure.

### Email Fallback

If you cannot use GitHub private vulnerability reporting, send an email to:

```text
schwicht+kahi+security@gmail.com
```

Include the following in your report:

- Description of the vulnerability
- Steps to reproduce (minimal reproduction case preferred)
- Affected version(s)
- Impact assessment (what an attacker could achieve)

## Response SLA

| Milestone          | Timeframe       |
| ------------------ | --------------- |
| Acknowledgment     | Within 48 hours |
| Initial assessment | Within 7 days   |
| Fix or mitigation  | Within 90 days  |

If we cannot meet the 90-day fix timeline, we will communicate the delay
and provide a revised timeline before the deadline expires.

## Scope

The following are considered security issues:

- Remote code execution
- Privilege escalation (process escaping its configured uid/gid/umask)
- Unauthorized access to the control API or Unix socket
- Path traversal in configuration file inclusion
- Log injection leading to terminal escape attacks
- Denial of service through crafted configuration

The following are **not** considered security issues:

- Crashes or panics that require local access to trigger
- Performance degradation under heavy load
- Misconfiguration by the operator (e.g., world-readable socket)
- Vulnerabilities in dependencies (report these upstream; we will update)

## Dependency Advisories That Do Not Affect Kahi

Kahi has two dependency sets:

- the `kahi` binary, built from the root `go.mod`; it is what every release
  archive and the container image contain;
- the build and test tooling, pinned in `tools/go.mod` and
  `tools/actionlint/go.mod` (goreleaser, govulncheck, gotestsum and others). It
  runs on CI and developer machines and is never linked into the binary or
  shipped.

An advisory for a module that only the tooling uses has no impact on the
released artifacts. When no fixed version exists and the vulnerable code is
not reached by our build either, the Dependabot alert is dismissed as
"vulnerable code is not actually used" and recorded here. Each entry is
re-checked on every release: `govulncheck ./cmd/kahi/...` runs against the
binary's entry point, and `go mod why -m` shows how the tooling pulls the
module in.

| Advisory                                | Module                     | Pulled in by                                      | Why Kahi is not affected                                                                                                                                                                                                                                                                                                                                                                      | Recorded   |
| --------------------------------------- | -------------------------- | ------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------- |
| GHSA-8r27-mm5g-38ww (GO-2026-6905), DoS | `github.com/blakesmith/ar` | `tools/go.mod`: goreleaser → nfpm (`deb` package) | Build tooling only; not in the `kahi` binary or any release artifact. The bug is a panic in `ar.Reader` on a negative member size; nfpm only uses `ar.NewWriter` to build `.deb` files, and `.goreleaser.yml` builds no `.deb` (no `nfpms` section), so the code never runs. govulncheck reports the module as required but the vulnerable function as never called. No fixed version exists. | 2026-12-06 |

## Coordinated Disclosure

We follow a coordinated disclosure process:

1. Reporter submits vulnerability through a private channel.
2. We acknowledge receipt within 48 hours.
3. We work with the reporter to understand and reproduce the issue.
4. We develop and test a fix on a private branch.
5. We assign a CVE identifier if applicable.
6. We release the fix and publish a security advisory simultaneously.
7. Reporter may publish their own writeup after the advisory is public.

We ask reporters to avoid public disclosure until a fix is available or
90 days have elapsed, whichever comes first.

## Security Configuration

This repository has the following GitHub security features enabled:

- **Private vulnerability reporting** -- confidential advisory workflow
- **Secret scanning** -- detects accidentally committed secrets
- **Push protection** -- blocks pushes containing detected secrets
