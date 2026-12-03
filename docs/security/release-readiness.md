# Release readiness and security audit — metrics-executor

Date: 2026-11-13
Scope: current worktree `chore/metrics-executor-release-prep` plus locally
reachable Git history. Target at this stage is the internal GitLab repository;
a later public migration is out of scope.

## Method

- Read every tracked source, build, deployment, CI and documentation file.
- Inspected deleted files and author metadata in locally reachable history.
- `gitleaks` 8.x on the working tree and the current branch history (28 commits),
  plus a manual pattern scan of `git log --all -p` (41 commits across refs).
- `govulncheck` (latest), `golangci-lint` v2 (latest), `go vet`, `gofmt`,
  `go test -race`, and a local binary HTTP smoke test.
- No source or secret was sent to a third-party scanning service.

## Summary

| Area | Result |
|---|---|
| Committed credentials or private keys | None found in tree or history |
| Personal data in the current tree | None (placeholder contact only) |
| Personal data in history metadata | Personal and corporate author identities; one workstation-hostname email |
| Internal infrastructure detail in current tree | Yes — expected for internal GitLab, blocking for public release |
| Internal infrastructure detail in history | Yes — deleted files remain recoverable |
| Application dependency vulnerabilities | None after bumping `golang.org/x/text` to v0.41.0 |
| Go standard library vulnerability | **High** — GO-2026-6859; trigger removed in code, toolchain fix pending |
| Hardening applied in this change | Error redaction, DSN construction, request-ID validation, CORS allowlist, request timeout, concurrency cap, security headers, pod hardening |

## Personal data

1. **Workstation-hostname author email (Low, history only).**
   One commit is authored as `mkleinhe@mkleinhe-thinkpadx1carbongen11.rmtde.csb`
   — a personal machine name and corporate DNS suffix. Present in commit
   metadata, not the tree. Publisher decision: rewrite or keep with attribution.
2. **Corporate author identities (informational, history only).**
   `kpiwko@redhat.com`, `mkleinhe@redhat.com`, `rsoaresd@redhat.com` appear as
   commit authors/committers. OSS projects normally publish these; they are
   personal data in some jurisdictions but also the attribution record.
3. **Code of Conduct contact (Medium, governance).**
   `CODE_OF_CONDUCT.md` still contains a placeholder reporting address
   (`TODO-CONDUCT-CONTACT@example.com`). Deferred by decision; must be resolved
   before any public release.
4. **Personal data in request handling (Medium, design).**
   The service executes caller-supplied workflow inputs and can return
   database content. It does not persist request bodies. Client IP logging is
   now off by default and, when enabled, uses the connection address rather
   than the spoofable `X-Forwarded-For` header.
5. **Logs at DEBUG (Low).** Workflow debug logs include query labels, resolved
   SQL with placeholders and parameter counts, but not parameter values.
   `docs/adr/0003` already forbids logging sensitive values; ensure deployment
   runs at `INFO` in production.

## Internal information in the current tree (blocking for public release)

These are appropriate for the internal GitLab repository and were intentionally
retained so staging deployment keeps working:

- internal GitLab repository path in `.tekton/*` and the Git remote;
- Konflux namespace/component identifiers and the image pull secret name in
  `deploy/workflows.template.yaml`, `.tekton/*`;
- read-only database secret names (`dashboard-readonly-db-creds`,
  `devlake-readonly-db-creds`, `devlake-mysql-db`) in the deployment template;
- internal CI runner tags in `.gitlab-ci.yml`;
- Red Hat registry base images in `Containerfile` (publicly pullable, so not a
  disclosure, but part of the internal supply chain);
- `secalert@redhat.com` in `SECURITY.md`.

Before public release: replace with generic placeholders or move deployment
manifests to a private repository, and point security reporting at the public
repository's process.

## Internal information in history (blocking for public release)

`7562c9c` sanitised the tree but not history. Still recoverable from commits:

- the pre-sanitisation ADR containing the internal Vault secret catalogue
  (`docs/adr/0001-database-access-and-vault-secret-mapping.md`);
- the deployment/secrets design spec under `docs/superpowers/specs/`;
- the older ADR copy under `docs/workflows/adr/`;
- the pre-rename `.env.example` with the previous database defaults;
- Tekton manifests for a sibling component, removed in `a9f5b5a`.

None of these contain credentials. They disclose internal service names,
secret names and deployment topology. A public migration needs a fresh history
or a careful `git filter-repo` pass.

`gitleaks` found no credential-like findings in the working tree or the current
branch history; a manual scan of all refs confirmed the only password-like
strings are local-only examples (`changeme`, `root`, `merico`, `testpass`).
The DevLake defaults (`merico`/`merico`) are documented upstream defaults, not
credentials for this deployment.

## Vulnerabilities

### High — GO-2026-6859, `net/http` MaxBytesReader header race

The advisory (CVE-2026-97054) affects Go before 1.26.11 and 1.27.0–1.27.3. The
panic requires a handler to use `http.MaxBytesReader` or `http.MaxBytesHandler`
and read the body concurrently with writing a response header, which the
standard library handles without synchronisation when the limit is exceeded.

Mitigation applied: the request-body cap no longer uses `MaxBytesReader`. It
reads at most `MaxRequestBodyBytes+1` bytes through `io.LimitReader` and
returns `413` when the limit is exceeded, so the vulnerable code path is never
entered. `TestWorkflow_POST_BodyTooLarge` and
`TestWorkflow_POST_BodyJustUnderLimit` cover the behaviour.

Residual risk: `govulncheck` still reports the advisory because its call graph
includes generic header-writing symbols that the fix also touched; the
triggering API is no longer used. The definitive fix is a Go toolchain of
1.26.11+ or 1.27.4+.

Availability checked on 2026-11-13: `registry.access.redhat.com/ubi9/go-toolset`
publishes `1.26.10` (also `1.26`) and `1.27.3` (also `1.27`). No `1.26.11` or
`1.27.4` tag exists yet, so bumping UBI9 alone would not fix the issue and a
`toolchain` directive would break Konflux hermetic builds. Revisit when Red Hat
publishes a fixed toolset, then update the `go` directive and the pinned digest
together and verify `govulncheck` is clean.

### Fixed in this change

- **`golang.org/x/text` v0.40.0 → v0.41.0** for GO-2026-6629 (not reachable
  from this code, but a cheap and safe bump).
- **Internal error leakage** from `/workflows/{name}`; responses now return a
  generic message plus a request ID, with details only in logs.
- **DSN injection / breakage**: DSNs are built with `mysql.Config.FormatDSN`
  instead of string concatenation, so credentials containing `@ : / ? &`
  round-trip correctly.
- **Log injection**: client-supplied `X-Request-ID` / `X-Correlation-ID` values
  are accepted only if 1–128 characters of `[A-Za-z0-9._-]`; otherwise a fresh
  ID is generated.
- **Spoofable client IP logging**: `X-Forwarded-For` is no longer trusted or
  logged; IP logging is opt-in and uses the connection address.
- **CORS**: allowlist via `CORS_ALLOWED_ORIGINS` (default `*` preserved), with
  explicit methods and headers instead of `Allow-Headers: *`.
- **Unbounded execution**: `REQUEST_TIMEOUT_SECONDS` (default 300) and
  `MAX_CONCURRENT_EXECUTIONS` (default 32, `503` when saturated).
- **Missing response headers**: `X-Content-Type-Options: nosniff` and
  `Cache-Control: no-store` on workflow responses.
- **Pod hardening**: non-root, dropped capabilities, no privilege escalation,
  `RuntimeDefault` seccomp, read-only root filesystem with a `/tmp` emptyDir,
  service-account token not mounted.

## Remaining risks and publication gates

| Risk | Severity | Decision |
|---|---|---|
| Unauthenticated workflow execution and SQL surface | Medium | By design; SECURITY.md requires network controls and read-only DB roles. Keep `/metrics` non-public. |
| `SQL SECURITY DEFINER` stored procedures can exceed the read-only account's rights | Medium | Documented in SECURITY.md; audit `CALL` targets before publishing workflows. |
| goja memory is not capped; timeouts cannot interrupt every native builtin | Medium | Documented; workflow definitions are trusted code. Monitor memory and keep `MAX_CONCURRENT_EXECUTIONS` conservative. |
| Workflow-controlled outbound HTTP (`settings.pullJSONURL`) | Low | Definitions are trusted; dial-time guard blocks link-local/metadata addresses, and private ones when `PULL_JSON_BLOCK_PRIVATE=true` (allowed by default to match current deployments); 20 MiB / 20 s limits. Add an egress NetworkPolicy where only known hosts should be reachable. |
| CORS default `*` | Low | Preserved for compatibility; set `CORS_ALLOWED_ORIGINS` where browsers should not read responses. |
| No TLS on the listener | Low | Ingress/reverse-proxy termination required; documented. |
| Database credentials via environment variables | Low | Standard for this deployment; file-based secrets are a future improvement. |
| No NetworkPolicy / PodDisruptionBudget in the template | Low | Deployment-level concern, out of repository scope. |
| No SBOM, provenance or image signing | Medium (release gate) | Deferred with the registry/CI migration. |
| No `govulncheck` step in CI | Medium (release gate) | `.gitlab-ci.yml` intentionally unchanged; add to the pipeline before production. |
| Code of Conduct and security-reporting contacts | Medium (release gate) | Deferred by decision. |
| Internal infrastructure disclosure in tree and history | High (release gate) | Deferred to the public-migration discussion. |
| Indefinite growth of `internal/server/server.go` | Low | Deferred refactor; `options` and middleware keep responsibilities separable. |

## Verification evidence

| Check | Result |
|---|---|
| `gofmt -l .` | no output |
| `make fmt-check vet test build` | pass (race detector, all packages) |
| `golangci-lint run` (v2 latest) | 0 issues |
| `govulncheck ./...` | 1 finding: GO-2026-6859 still listed; vulnerable trigger removed (see above) |
| `rg 'MaxBytesReader|MaxBytesHandler'` | no usage |
| `gitleaks` working tree | no leaks |
| `gitleaks` current branch history | no leaks |
| Manual `git log --all -p` secret scan | no credentials; example values only |
| Local smoke: `/health/live` | 200 |
| Local smoke: `/health/ready` (no DB) | 503 |
| Local smoke: `/metrics` | 200 |
| Local smoke: `/workflows/nope` (no DB) | 503 |
| Response headers | `nosniff`, `no-store`, `X-Request-ID` present |
| `.tekton/*` and `.gitlab-ci.yml` diff vs `main` | empty |
| Image repository references | unchanged |
| `go.sum` | unchanged except `golang.org/x/text` |
