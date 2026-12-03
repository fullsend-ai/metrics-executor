# ADR: Database Access Model and Secret Mapping for metrics-executor

## Status

Accepted

## Context

`metrics-executor` is a workflow execution runtime. It exposes HTTP endpoints for executing published workflows (`GET/POST /workflows/{name}`) and operational endpoints (`/health/live`, `/health/ready`, `/metrics`).

To execute workflows, the service uses two databases:

1. **Definitions database (dashboard / config DB):** stores workflow definitions (`workflows`, `workflow_versions`, `workflow_queries`). `metrics-executor` reads published definitions from it into an in-memory cache.
2. **DevLake database:** the analytical data lake holding ingested software engineering metrics (commits, pull requests, issues, deployments, teams). Workflow queries run against it (`SELECT` statements and `CALL` of pre-deployed stored procedures).

Management functions — workflow authoring, drafts, version publishing, stored procedure DDL (`CREATE PROCEDURE`, `DROP PROCEDURE`) and admin authentication — belong to a separate management component and are outside the boundary of `metrics-executor`.

Database credentials are provided to the service by the deployment platform (for example as Kubernetes secrets). We need to define the database privileges the service requires, which credentials it may receive, and a consistent environment variable naming scheme.

## Decision

1. **Component boundary**
   - `metrics-executor` is a stateless, read-only execution runtime.
   - Management APIs, drafting and publishing, and stored procedure DDL belong to the management component.
   - Stored procedures invoked by workflows (`CALL procedure_name(:param)`) are deployed to the DevLake database beforehand by the management component or migration tooling.

2. **Read-only database access**
   - **Definitions DB:** read-only credentials (`SELECT` only).
   - **DevLake DB:** read-only credentials (`SELECT` and `EXECUTE` for stored procedures).
   - Read-write credentials and admin API keys must **not** be provided to `metrics-executor`.

3. **Secret mapping**
   - One read-only credential secret per database, each exposing a user and a password, mapped to the corresponding `*_DB_USER` / `*_DB_PASSWORD` variables.
   - Connection details (host, port) and, when TLS is used, the CA certificate are provided separately and may be shared by both databases.

4. **Environment variable conventions**
   - **Definitions DB:** `DASHBOARD_DB_HOST`, `DASHBOARD_DB_PORT`, `DASHBOARD_DB_USER`, `DASHBOARD_DB_PASSWORD`, `DASHBOARD_DB_NAME`, `DASHBOARD_DB_CA_PATH`.
   - **DevLake DB:** `DEVLAKE_DB_HOST`, `DEVLAKE_DB_PORT`, `DEVLAKE_DB_USER`, `DEVLAKE_DB_PASSWORD`, `DEVLAKE_DB_NAME`, `DEVLAKE_DB_CA_PATH`.
   - Neither set falls back to the other.

## Rationale

- **Least privilege:** read-only roles ensure that a compromised runtime or a faulty workflow query cannot modify, truncate or drop data or stored procedures in either database.
- **Reduced attack surface:** credentials are only distributed to components that need them.
- **Clear boundary:** separating the execution runtime from the management component gives a single source of truth for each responsibility.
- **Prefix isolation:** distinct `DASHBOARD_DB_*` and `DEVLAKE_DB_*` prefixes remove ambiguity when the two databases live on different servers, instances or schemas.

## Consequences

- Deployments must provide read-only credentials for both databases.
- Stored procedures must exist in the DevLake database before workflows that call them are executed.
- `internal/config` loads both connection configurations independently.

## Constraints

- When a database requires TLS, the CA certificate must be mounted and referenced via `*_DB_CA_PATH`.
- Configuration is supplied entirely through environment variables; no credentials are hardcoded.

## Alternatives Considered

- **Read-write DevLake credentials for in-band stored procedure deployment:** rejected; `metrics-executor` does not deploy procedures, and granting DDL privileges to an execution engine violates least privilege.
- **Single database connection:** rejected; in production the definitions DB and the DevLake DB are typically separate instances with distinct connection parameters.
