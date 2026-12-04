# Agents

Base rules for AI assistants working in this repository. Claude-Code-specific tool/skill
hygiene lives in [CLAUDE.md](./CLAUDE.md); this file is the source of truth for project
conventions and structure.

## Golden rules

1. **One message = all related operations** — batch reads, writes, shell commands, and
   agent spawns together.
2. **No working files in repo root** — root holds only `README.md`, `AGENTS.md`,
   `CLAUDE.md`, `LICENSE`, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, `SECURITY.md`,
   `.gitignore`, `.golangci.yml`, `env.example`, `go.mod`/`go.sum`, `Makefile`,
   `Containerfile`, `compose-dev.yaml`, `.gitlab-ci.yml`. Code goes
   in `cmd/`, `internal/`; docs go in `docs/`.
3. **Prefer editing over creating** — edit existing files rather than creating new ones.
4. **Prefer Grep/Glob over shell find/grep** when searching.

## Project overview

metrics-executor is the workflow execution service for the Org Pulse Leading Forward Metrics.
It reads workflow definitions from a metrics definitions database and executes their
SQL queries against a DevLake database, with JavaScript (goja) input/output transforms.
A workflow can also pull an external JSON document (`settings.pullJSONURL`) into its output
transform; those fetches are cached ~5 minutes and guarded by `internal/netguard`.
This component only serves published workflow endpoints — management is handled by a
separate component.

Serves `/health/live`, `/health/ready`, `/metrics`, and `GET/POST /workflows/{name}` on `:7070` from a
single Go binary. Both database connections are read-only.

## Repository structure

| Directory | Purpose |
|---|---|
| `cmd/metrics-executor/` | Entry point — config from env vars, database connections, wires server |
| `internal/config/` | Environment variable parsing |
| `internal/store/` | Workflow store — reads definitions (scripts, queries, settings) from the metrics definitions database |
| `internal/cache/` | In-memory workflow definition cache, refreshed every `REFRESH_INTERVAL_SECONDS` |
| `internal/engine/` | Execution pipeline — JS transforms (goja) + SQL queries against DevLake + optional `pullJSONURL` fetch (`pulljson.go`) |
| `internal/netguard/` | Outbound HTTP guard for workflow-supplied URLs (blocks link-local/metadata and private addresses by default) |
| `internal/logging/` | Structured logging (`log/slog`) helpers |
| `internal/server/` | HTTP server, handlers, request logging middleware |
| `docs/` | Workflow specification and design docs |
| `deploy/` | OpenShift deployment template |
| `.tekton/` | Konflux/Tekton CI pipeline definitions |

## Build and test

```sh
make build      # compile to bin/metrics-executor
make test       # run tests with race detector (mock DB, no real DB needed)
make vet        # go vet
make lint       # golangci-lint (config in .golangci.yml)
make fmt-check  # verify gofmt formatting
make image      # build container image
```

## Configuration

All config via environment variables. Two databases:
- **Definitions DB** (`DB_*`) — workflow metadata (read-only)
- **DevLake DB** (`DEVLAKE_DB_*`) — target for workflow SQL queries (read-only)

See README.md for the full table.

## Key conventions

- Go 1.26, standard library plus vetted third-party packages (see `go.mod`) — avoid
  unnecessary new dependencies
- Tests use `net/http/httptest` for HTTP tests and mock interfaces for database access
- No comments unless the "why" is non-obvious

## Security invariants

The executor runs author-written code for any caller. Check every change that adds a
script-visible capability, reads a request header, or handles credentials against these
rules. Background: [Jira accessor](docs/workflows.md#jira-accessor) and
[Endpoints](docs/workflows.md#endpoints) in `docs/workflows.md`, and the
[release-readiness audit](docs/security/release-readiness.md).

- **Workflow endpoints are unauthenticated.** `GET/POST /workflows/{name}` has no
  authentication, so treat every request header, query parameter, and body field as
  attacker-controlled. Trust a caller identity only after cryptographic verification —
  today the HMAC-signed `X-Workflow-User-*` headers checked by `withWorkflowIdentity`
  (`internal/workflowidentity`). Never take identity or authorization from an unsigned
  header.
- **Workflow scripts are untrusted.** Workflow authors write the input, output, and
  pull-data scripts, which then run for whoever calls the workflow. Never give a script a
  capability backed by the caller's credentials if that script can also reach the network
  (`jira` is withheld from `pulldata.js` because it has `rest.*`). Keep caller credentials
  in Go; scripts get results, never the caller's tokens.
- **Caller credentials need HTTPS.** Outbound requests that carry credentials resolved for
  the caller must require HTTPS and refuse redirects that change scheme or host (see
  `internal/engine/jira.go`). `netguard` limits which addresses are dialed but does not
  enforce TLS, and `checkPullJSONURL` accepts `http`.
- **Script I/O honors the script deadline.** Every I/O call a script can trigger must use
  the script phase's context from `scriptContext`, so it stops at `SCRIPT_TIMEOUT_SECONDS`
  or when the client disconnects.

## Commit style

[Conventional Commits](https://www.conventionalcommits.org/):
`<type>(<scope>): <description>`. Types: `feat`, `fix`, `docs`, `style`, `refactor`,
`test`, `chore`.

When AI assists with a commit, include a trailer:

```
feat: add user authentication

Co-Authored-By: Claude Sonnet 5 <noreply@anthropic.com>
```

**Never push to a remote or open an MR without explicit user approval.**

## Git workflow

- Work happens on a feature branch, never directly on `main`.
- Branch naming: `<type>/<short-description>` (matches commit types).
- Use `glab` for MR operations (GitLab repo), not `gh`.
