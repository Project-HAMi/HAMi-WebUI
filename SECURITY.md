# Security Policy

## Supported Versions

Only the latest minor release of HAMi-WebUI receives security fixes.

## Reporting a Vulnerability

Please report security vulnerabilities privately through [GitHub Security Advisories](https://github.com/Project-HAMi/HAMi-WebUI/security/advisories/new). Do not open a public issue or pull request.

Include a clear description of the issue, reproduction steps, potential impact, and a suggested fix if you have one. Maintainers aim to respond within 5 working days. There is currently no public bug bounty program.

## Scope

HAMi-WebUI is a read-only cluster observability dashboard and does not include built-in authentication or user RBAC. Deployments exposed outside a trusted network should sit behind an authenticating proxy or Ingress.

- Reports that allow bypassing the read-only boundary, leaking unintended cluster or process data, XSS in the Web UI, or abusing Prometheus/Kubernetes queries are in scope.
- Missing built-in login or user RBAC is an expected deployment boundary, not a vulnerability by itself.

## Known Mitigations

- **GO-2026-5471 (CVE-2026-6993, `github.com/go-kratos/kratos/v2`)**: Kratos v2 currently has no patched release for the `http.DefaultServeMux` fallback issue. HAMi-WebUI mitigates this at the application layer by configuring explicit `NotFoundHandler` and `MethodNotAllowedHandler` handlers on all production HTTP servers (`server/internal/server/http.go`, see #192). We will upgrade once an upstream v2 fix is released.
