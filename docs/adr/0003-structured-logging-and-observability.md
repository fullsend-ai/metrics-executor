# ADR: Leveled Structured Logging and Workflow Execution Observability

## Status

Accepted

## Context

The `metrics-executor` service acts as the execution runtime for the Org Pulse Leading Forward Metrics, serving public workflow endpoints (`GET/POST /workflows/{name}`) and health probes (`/health/live`, `/health/ready`). Each workflow execution traverses a multi-stage pipeline:
1. Input transformation via JavaScript (goja)
2. Dependency-ordered SQL query execution (stages in sequence, queries within stages in parallel) against the DevLake database
3. Output transformation via JavaScript (goja)

### Current Limitations
1. **Unstructured & Unleveled Logging:** The codebase uses Go's basic `log.Printf` and `log.Fatalf` packages across `cmd/`, `internal/server/`, and `internal/cache/`. All log lines are emitted as plain text at an implicit single level without structured attributes.
2. **Lack of Workflow Execution Visibility:** When a workflow executes, operators and developers receive minimal runtime visibility. Only top-level errors and final HTTP access logs are recorded. There is no insight into:
   - Workflow version resolution (production version vs draft/latest)
   - Input transform timing, parameter validation, and execution results
   - SQL query stage progression, individual query latency, resolved query structure, and row counts
   - Output transform timing and data transformation results
3. **No-Op JavaScript Console:** In `internal/engine/engine.go`, `setupConsole(vm)` initializes `console.log`, `console.info`, `console.warn`, `console.error`, and `console.debug` as no-op functions (`func(goja.FunctionCall) goja.Value { return goja.Undefined() }`). Any diagnostic messages emitted by workflow script authors are silently swallowed in the live execution runtime.
4. **No Request Correlation:** Incoming HTTP requests lack a consistent correlation identifier (Request ID / Trace ID) to tie together the incoming request, cache lookups, JS script executions, SQL queries, and response logs.
5. **No Environment-Driven Formatting:** Log formatting cannot be toggled between human-readable text for local development and structured JSON for OpenShift/Kubernetes log aggregators (e.g., Vector, Fluentd, Loki, Elasticsearch).

We need a unified logging and observability architecture that provides deep workflow execution tracing, leveled output, configurable formatting, JS console integration, and data sanitization without introducing heavy third-party dependencies.

## Decision

1. **Standard Library `log/slog` Architecture:**
    - Standardize entirely on Go's built-in `log/slog` package (standard library in Go 1.21+, currently Go 1.26).
   - Reject third-party logging libraries (`zap`, `logrus`, `zerolog`) in accordance with repository dependency minimization principles.
   - Introduce an `internal/logging` package to manage logger initialization, context propagation, and handler configuration.
   - Configure `slog.Default()` on application startup to ensure all packages have access to structured logging.

2. **Configuration (`LOG_LEVEL` and `LOG_FORMAT`):**
    - Add two environment variables to `internal/config`:
      - `LOG_LEVEL`: Log level threshold (`DEBUG`, `INFO`, `WARN`, `ERROR`). Case-insensitive. Default: `INFO`.
      - `LOG_FORMAT`: Output format (`json` or `text`). Case-insensitive. Default: `json` (production container standard; local development overrides via `LOG_FORMAT=text`).
    - The deployment template `deploy/workflows.template.yaml` sets `LOG_LEVEL=DEBUG` by default to ensure diagnostic visibility during initial rollout, while the Go application's runtime default remains `INFO` when `LOG_LEVEL` is not set.
   - Use dynamic `slog.LevelVar` to allow programmatic or runtime log-level adjustments.

3. **Request Correlation & Context Propagation:**
   - Introduce request tracing middleware in `internal/server`:
     - Extract `X-Request-ID` or `X-Correlation-ID` from incoming HTTP headers. If absent, generate a random 16-byte hex identifier.
     - Inject `request_id` into the request's `context.Context`.
     - Echo `X-Request-ID` back in HTTP response headers.
   - Provide context helper functions (`logging.WithContext`, `logging.FromContext`) to retrieve a `*slog.Logger` pre-bound with contextual attributes (`request_id`, `workflow`, etc.).
   - All server, engine, cache, and store methods accept `context.Context` and use context-aware logging methods (`logger.InfoContext(ctx, ...)`, `logger.DebugContext(ctx, ...)`).

4. **Workflow Execution Pipeline Observability:**
   Instrument the execution lifecycle with distinct log levels:

   - **Request Access (INFO / DEBUG):**
     - Respect ADR 0002 suppression rules (suppress 200 OK for `/health/live`, `/health/ready`, and `/metrics`).
     - On workflow request entry (`DEBUG`): method, path, workflow name, client IP, parameter count/keys.
     - On request completion (`INFO`): HTTP status code, total request duration, workflow name, response bytes written, request ID.

   - **Cache & Version Resolution (DEBUG):**
     - Workflow lookup: cache hit/miss, serving version (`v<productionVersion>` or `latest`), query count, execution stage count.

   - **Input Transform Stage (DEBUG / ERROR):**
     - At `DEBUG`: Input transform start, execution duration, transformed parameter count, resulting parameter keys.
     - At `ERROR`: Input script runtime error or validation failure with duration, script line/col details, and error message.

   - **SQL Query Execution Stages (DEBUG / ERROR):**
     - At `DEBUG`: Multi-stage progression:
       - Stage start: stage number, query count in stage, query labels.
       - Per-query execution: query label, stage index, resolved SQL (with `?` placeholders), positional argument count, execution duration, row count returned.
     - At `ERROR`: Query execution failure: query label, stage index, duration, database error message (sanitized).

   - **Output Transform Stage (DEBUG / ERROR):**
     - At `DEBUG`: Output transform start, execution duration, result type/keys.
     - At `ERROR`: Output script runtime error with duration and error message.

   - **Workflow Execution Summary (INFO):**
     - Single summary log at `INFO` upon successful workflow execution containing:
       - `workflow`: workflow name
       - `version`: version number or label
       - `duration_ms`: total execution duration
       - `stages`: total stages executed
       - `queries`: total queries executed
       - `rows`: total rows returned across all queries

5. **Goja JavaScript Console Integration:**
   - Replace the no-op functions in `internal/engine/engine.go` with a structured bridge from the Goja runtime to `log/slog`.
   - Pass context and logger to `setupConsole(vm, ctx, logger, wfName, stage)`:
     - `console.debug(...)` -> routes to `logger.DebugContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)`
     - `console.log(...)` -> routes to `logger.DebugContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)`
     - `console.info(...)` -> routes to `logger.InfoContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)`
     - `console.warn(...)` -> routes to `logger.WarnContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)`
     - `console.error(...)` -> routes to `logger.ErrorContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)`
   - Script console messages are stringified safely (handling primitives, objects, errors, and arrays) and truncated to prevent runaway log injection.

6. **Security, Sanitization, and PII Protection:**
   - **Database Credentials:** Database connection logs in `cmd/metrics-executor` must never print DSNs with raw passwords. Always log connection endpoints as `user@host:port/dbname`.
   - **SQL Parameters & Values:** At `INFO` level, query values must never be logged. At `DEBUG` level, log parameterized SQL statements (`?` placeholders) and parameter names/counts. Never log raw query argument values for sensitive keys matching `token`, `password`, `secret`, `auth`, `key`, `credential`, `email`, `ssn`.
   - **SQL Result Sets:** Never log full database row contents or full HTTP response payloads. Log row counts, column names, and payload byte counts only.
   - **HTTP Headers:** Scrub `Authorization`, `Cookie`, `X-Auth-Token`, and related sensitive headers from debug logs.

## Rationale

- **Standard Library Alignment (`log/slog`):** `log/slog` provides high-performance structured logging, standard interfaces, context integration, and zero external dependency footprint, fully aligning with Go 1.26 standards.
- **Deep Operational Visibility Without Log Spam:** Setting the default level to `INFO` gives operators high-level lifecycle and performance metrics (request status, total execution time, row count, cache updates) without log volume explosion. Setting `LOG_LEVEL=DEBUG` unlocks complete diagnostic visibility into every query, script transform, and parameter resolution.
- **Developer Enablement via Script Logging:** Enabling `console.log/info/warn/error` allows workflow authors writing JavaScript transforms in `devlake-dashboard` to debug their scripts directly via execution logs without affecting production performance when running at default `INFO` level.
- **Correlation Across Systems:** `request_id` propagation enables distributed tracing across ingress routers, `metrics-executor`, DevLake MySQL logs, and upstream callers.
- **Cloud-Native Compatibility:** JSON format natively integrates with OpenShift/Kubernetes log forwarding pipelines (e.g., Vector, Loki, CloudWatch), while text format preserves developer ergonomics during local execution.

## Consequences

- Configuration in `internal/config` must parse `LOG_LEVEL` and `LOG_FORMAT`.
- A new package `internal/logging` is introduced to provide logger initialization and context helpers.
- `internal/server`, `internal/cache`, `internal/store`, `internal/engine`, and `cmd/metrics-executor` must replace `log.Printf` / `log.Fatalf` with structured `slog` calls.
- `internal/engine/engine.go` is updated to pass context and logger into script transforms and query executions, replacing no-op console implementations.
- `deploy/workflows.template.yaml` and `env.example` are updated to document and expose `LOG_LEVEL` and `LOG_FORMAT`.
- Unit tests across `internal/server`, `internal/engine`, `internal/config`, and `internal/cache` must be updated to verify logging behavior, context propagation, and console capture.

## Constraints

- Zero new external dependencies in `go.mod`.
- Must strictly maintain backward compatibility with existing HTTP endpoint contracts (`GET/POST /workflows/{name}`, `/health/live`, `/health/ready`, `/metrics`).
- Database credentials and query result payloads must never be leaked into log streams.
- Script console logging must not cause memory leaks or panics on malformed JavaScript objects.

## Alternatives Considered

- **External Logging Libraries (Uber `zap`, `zerolog`, `logrus`):** Rejected because `log/slog` is standard library in Go 1.26, offers comparable performance for our operational scale, and avoids third-party dependency maintenance.
- **OpenTelemetry Tracing (OTEL Tracing SDK):** Considered for distributed tracing. Deferred as overly heavy for the current architecture; standard `log/slog` with `request_id` context propagation provides immediate diagnostic power and can easily bridge to OTEL trace spans in the future.
- **Always Logging Full Query Results and Payloads:** Rejected due to performance degradation, memory pressure, log storage costs, and severe risk of exposing confidential or PII metrics data.
- **Capturing Console Logs in HTTP Response Bodies:** Rejected because published endpoint callers expect raw output transform payloads matching their defined schema, not wrapped execution envelopes.
