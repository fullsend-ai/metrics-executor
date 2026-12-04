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
   in `cmd/`, `internal/`; docs go in `docs/`. The GitHub-only fullsend install lives in
   `.github/` and `.fullsend/`; these are not stray files (see
   [Syncing GitHub with GitLab](#syncing-github-with-gitlab)).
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

## Syncing GitHub with GitLab

GitLab `main` is the primary branch. GitHub `main` is periodically synced to match it.
GitHub also carries the fullsend install, which does not exist on GitLab. A full-tree sync
deletes it, and then pull requests opened on GitHub get no fullsend review and no warning.

These GitHub-only paths must survive every sync:

- `.github/workflows/fullsend.yaml`
- `.github/workflows/fullsend-fork-pr.yaml`
- `.github/workflows/prioritize.yml`
- `.fullsend/` (including `.fullsend/config.yaml`)

When preparing a sync PR on GitHub:

1. Keep the paths above in the sync branch. Do not delete them or replace them with the
   GitLab tree.
2. Before merging, check that the sync PR deletes none of them. Run this from the sync
   branch, with `origin` pointing at GitHub (use the GitHub remote's name if it differs):

   ```sh
   git diff --name-status origin/main...HEAD -- .github .fullsend | grep '^D'
   ```

   The check passes when this prints nothing. If it prints any line, restore those files
   before merging.
3. State in the sync PR description that the fullsend files were kept.
