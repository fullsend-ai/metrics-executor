# ADR: Liveness, Readiness, and Health Probe Architecture

## Status

Accepted

## Context

The `metrics-executor` service runs as a stateless workflow execution runtime in OpenShift/Kubernetes, executing analytical SQL queries against a DevLake database with JavaScript (goja) transforms and caching workflow definitions from a Dashboard (Definitions) database.

Previously, the service provided a single HTTP endpoint at `GET /health` that unconditionally returned HTTP 200 with `{"status": "ok"}`. The OpenShift deployment template (`deploy/workflows.template.yaml`) mapped both the `livenessProbe` and `readinessProbe` to this endpoint.

This configuration introduced critical operational risks:
1. **False Readiness:** The pod is marked ready to receive user traffic even if database connections fail or are uninitialized, causing incoming workflow execution requests to fail with 500/503 errors.
2. **Risk of Liveness Cascades:** If the single health endpoint were modified to perform synchronous database pings, transient database outages would cause the Kubernetes liveness probe to fail, triggering simultaneous pod restarts across all replicas and amplifying database load during recovery (thundering herd).
3. **Lack of Information Security & Diagnostic Separation:** Health checks must never leak database connection credentials, internal hostnames, or raw database driver errors in HTTP responses, while still providing detailed error diagnostics in application logs.

We need an architectural standard for health and readiness verification, endpoint naming, dependency checking semantics, failure handling, and deployment probe configurations.

## Decision

1. **Endpoint Separation and Semantics:**
   - **Liveness Probe (`GET /health/live`):**
     - Purely checks application process vitality and HTTP listener responsiveness.
     - **Must not** check external infrastructure, database, or network dependencies.
     - Returns HTTP 200 `{"status": "ok"}`.
     - Returns a 5xx status code only if the process runtime itself is unrecoverable without a container restart.
     - Fast and extremely lightweight.
   - **Readiness Probe (`GET /health/ready`):**
     - Verifies the application is capable of serving normal workflow execution traffic.
     - Verifies database connectivity through existing connection pool(s) using `PingContext` with a strict context timeout (1-2 seconds).
     - Evaluates all active database pools (Dashboard DB and DevLake DB if distinct).
     - Returns HTTP 200 `{"status": "ok"}` when healthy.
     - Returns HTTP 503 `{"status": "not_ready"}` when any required database or pool is unavailable or times out.
     - Readiness failures **must not** terminate or restart the application process.
   - **Legacy Health Endpoint (`GET /health`):**
     - **Completely removed.** No longer serves any request.
     - Requests to `/health` return HTTP 404 Not Found.

2. **Component Architecture & Dependency Injection:**
   - Introduce a minimal `Pinger` interface in `internal/server`:
     ```go
     type Pinger interface {
         PingContext(ctx context.Context) error
     }
     ```
   - Standard `*sql.DB` instances from `database/sql` implement `Pinger` natively.
   - Inject `pingers ...Pinger` (or `[]Pinger`) into the `Server` struct during construction (`server.New(store, engine, pingers...)`).
   - If Dashboard DB and DevLake DB share the same connection pool (`devlakeDSN == dashDSN`), a single pinger is passed; if distinct, both are passed and checked sequentially/concurrently.

3. **Timeout, Error Logging & Information Security:**
   - Database readiness checks must execute with a strict context timeout (1–2 seconds, e.g. `2 * time.Second`).
   - Responses contain minimal JSON without internal diagnostics:
     - Healthy: HTTP 200 `{"status": "ok"}`
     - Unhealthy: HTTP 503 `{"status": "not_ready"}`
    - Health responses **must never** leak database credentials, hostnames, SQL errors, or stack traces.
     - When a readiness check fails, the underlying error is logged via standard server logging (`log.Printf("readiness check failed: %v", err)`) for operator diagnostics.

4. **Request Logging Policy (Option B):**
   - Access logs are suppressed for successful (`200 OK`) requests to `/health/live`, `/health/ready`, and `/metrics` to prevent log pollution in OpenShift/Kubernetes.
   - Probe and metrics request failures (non-200 responses) are logged in access logs.
   - Workflow requests are always logged in access logs.
   - Underlying readiness errors are logged with diagnostic detail to server logs.

5. **Deployment Template Probe Specifications (`deploy/workflows.template.yaml`):**
   - **Liveness Probe:**
     - Path: `/health/live`
     - Port: `http` (or containerPort `7070`)
     - `periodSeconds`: 20
     - `timeoutSeconds`: 3
     - `failureThreshold`: 3
     - `initialDelaySeconds`: 5
   - **Readiness Probe:**
     - Path: `/health/ready`
     - Port: `http` (or containerPort `7070`)
     - `periodSeconds`: 10
     - `timeoutSeconds`: 3
     - `failureThreshold`: 2
     - `initialDelaySeconds`: 5

## Rationale

- **Prevention of Container Restart Loops:** Decoupling liveness from database health guarantees that transient network or database outages will take the pod out of the service endpoint rotation (via readiness failure) without triggering container restart loops.
- **Immediate Traffic Protection:** Ensuring readiness validates active database connectivity guarantees that incoming client requests are only routed to pods capable of executing queries.
- **Zero-Allocation DB Checking:** Using `PingContext` against existing `*sql.DB` connection pools leverages pooled connections and driver heartbeat mechanisms without creating extra connections or issuing heavy SQL statements.
- **Security by Default:** Returning sanitized, minimal JSON statuses (`ok` vs `not_ready`) prevents reconnaissance and information leakage while retaining complete observability in container logs.

## Consequences

- `internal/server` must define `Pinger`, update `Server` struct and constructor `server.New()`, and implement `handleLiveness` and `handleReadiness`.
- `cmd/metrics-executor/main.go` must pass database connection handles (`dashDB`, `devlakeDB`) to `server.New()`.
- `deploy/workflows.template.yaml` probe configurations are updated to separate `/health/live` and `/health/ready`.
- Unit tests in `internal/server/server_test.go` must verify liveness and readiness behaviors under healthy, degraded/down, and timeout conditions.

## Constraints

- Database pings during readiness probes must never exceed the 2-second timeout.
- The service must remain strictly read-only and must not perform write transactions or DDL during health probes.
- Zero external dependencies are permitted in the liveness probe.

## Alternatives Considered

- **Single `/health` Endpoint for Both Probes:** Rejected because tying container liveness to database availability causes cascading restart loops during transient database outages.
- **Executing Heavy SQL (`SELECT 1`) on Every Probe:** Rejected in favor of `PingContext`, which utilizes built-in driver connection pool validation without query planning overhead.
- **Exposing Detailed Diagnostic JSON in HTTP Response:** Rejected to prevent potential exposure of internal infrastructure details (hostnames, connection pool metrics, error traces).

## Implementation Guidance

1. **Server Package Updates (`internal/server/server.go`):**
   - Define `Pinger` interface with `PingContext(ctx context.Context) error`.
   - Update `New(s WorkflowStore, e WorkflowEngine, pingers ...Pinger) *Server`.
   - Add routes:
     - `GET /health/live` -> `handleLiveness`
     - `GET /health/ready` -> `handleReadiness`
     - `GET /health` -> 404 Not Found (legacy endpoint removed)
2. **Main Wiring (`cmd/metrics-executor/main.go`):**
   - Collect unique pingers from `dashDB` and `devlakeDB`.
   - Pass pingers to `server.New()`.
3. **Deployment Template (`deploy/workflows.template.yaml`):**
   - Update `livenessProbe` to path `/health/live` (`periodSeconds: 20`, `timeoutSeconds: 3`, `failureThreshold: 3`).
   - Update `readinessProbe` to path `/health/ready` (`periodSeconds: 10`, `timeoutSeconds: 3`, `failureThreshold: 2`).
