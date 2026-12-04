package engine

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"

	"github.com/fullsend-ai/metrics-executor/internal/logging"
	"github.com/fullsend-ai/metrics-executor/internal/store"
)

// QueryRunner executes SQL against the DevLake database.
type QueryRunner interface {
	RunQuery(ctx context.Context, sqlText string, args []any) ([]map[string]any, error)
}

type WorkflowTokenResolver interface {
	ResolveWorkflowToken(ctx context.Context, key string) (string, error)
}

type PersonalJiraResolver interface {
	ResolvePersonalJira(ctx context.Context, email string) (store.PersonalJiraCredentials, error)
}

// DefaultScriptTimeout bounds the wall-clock time of a single input or output
// transform so a runaway script cannot pin a CPU core indefinitely.
const DefaultScriptTimeout = 30 * time.Second

type Engine struct {
	runner               QueryRunner
	scriptTimeout        time.Duration
	puller               *jsonPuller
	tokenResolver        WorkflowTokenResolver
	personalJiraResolver PersonalJiraResolver
	pullJSONAllowPrivate bool
	pullJSONRootCAs      *x509.CertPool
}

type Option func(*Engine)

// WithScriptTimeout overrides DefaultScriptTimeout. A value <= 0 disables the
// timeout; scripts are then only aborted when the request context is cancelled.
func WithScriptTimeout(d time.Duration) Option {
	return func(e *Engine) { e.scriptTimeout = d }
}

// WithPullJSONAllowPrivate lets workflow-supplied URLs resolve to private or
// loopback addresses.
func WithPullJSONAllowPrivate(allow bool) Option {
	return func(e *Engine) { e.pullJSONAllowPrivate = allow }
}

// WithPullJSONRootCAs appends the provided roots to the system roots used for
// external workflow JSON requests.
func WithPullJSONRootCAs(rootCAs *x509.CertPool) Option {
	return func(e *Engine) { e.pullJSONRootCAs = rootCAs }
}

func WithWorkflowTokenResolver(resolver WorkflowTokenResolver) Option {
	return func(e *Engine) { e.tokenResolver = resolver }
}

func WithPersonalJiraResolver(resolver PersonalJiraResolver) Option {
	return func(e *Engine) { e.personalJiraResolver = resolver }
}

func New(runner QueryRunner, opts ...Option) *Engine {
	e := &Engine{runner: runner, scriptTimeout: DefaultScriptTimeout}
	for _, opt := range opts {
		opt(e)
	}
	e.puller = newJSONPuller(e.pullJSONAllowPrivate, e.pullJSONRootCAs)
	return e
}

type pullJSONResult struct {
	data any
	err  error
}

// startPullJSON fetches settings.pullJSONURL concurrently with the SQL stages.
// It returns nil when the workflow has no URL configured.
func (e *Engine) startPullJSON(ctx context.Context, settings WorkflowSettings) <-chan pullJSONResult {
	if settings.PullJSONURL == "" {
		return nil
	}
	ch := make(chan pullJSONResult, 1)
	go func() {
		bearerToken, err := e.resolvePullJSONBearerToken(ctx, settings.PullJSONBearerToken)
		if err != nil {
			ch <- pullJSONResult{err: err}
			return
		}
		data, err := e.puller.Pull(ctx, settings.PullJSONURL, bearerToken)
		ch <- pullJSONResult{data: data, err: err}
	}()
	return ch
}

func (e *Engine) resolvePullJSONBearerToken(ctx context.Context, value string) (string, error) {
	if value == "" || !strings.HasPrefix(value, "@") {
		return value, nil
	}
	if e.tokenResolver == nil {
		return "", errors.New("workflow token store is not configured")
	}
	token, err := e.tokenResolver.ResolveWorkflowToken(ctx, strings.TrimPrefix(value, "@"))
	if err != nil {
		return "", fmt.Errorf("resolve workflow token: %w", err)
	}
	return token, nil
}

func (e *Engine) Execute(ctx context.Context, wf *store.Workflow, input map[string]any) (any, error) {
	settings, err := ParseWorkflowSettings(wf.Settings)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}

	// Input transform
	inputStart := time.Now()
	params, err := runInputTransform(ctx, wf.InputScript, input, wf.Name, e.scriptTimeout, e.personalJiraResolver, e.puller.client)
	if err != nil {
		return nil, fmt.Errorf("input transform: %w", err)
	}
	inputDuration := time.Since(inputStart)

	logger := logging.FromContext(ctx)
	logger.DebugContext(ctx, "input transform completed", "workflow", wf.Name, "duration_ms", inputDuration.Milliseconds(), "param_keys", getKeys(params))

	pullStart := time.Now()
	pullCh := e.startPullJSON(ctx, settings)
	pullDataCh := e.startPullData(ctx, wf.PullDataScript, params, wf.Name)

	// Execute queries
	results, err := e.executeQueries(ctx, wf.Queries, params, logger, wf.Name)
	if err != nil {
		return nil, err
	}

	var extra map[string]any
	if pullCh != nil {
		var pulled pullJSONResult
		select {
		case pulled = <-pullCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if pulled.err != nil {
			logger.ErrorContext(ctx, "pull JSON failed", "workflow", wf.Name, "duration_ms", time.Since(pullStart).Milliseconds(), "error", pulled.err)
			return nil, fmt.Errorf("pull_json: %w", pulled.err)
		}
		logger.DebugContext(ctx, "pull JSON completed", "workflow", wf.Name, "duration_ms", time.Since(pullStart).Milliseconds())
		extra = map[string]any{"pulledJSON": pulled.data}
	}
	if pullDataCh != nil {
		var pulled pullDataResult
		select {
		case pulled = <-pullDataCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if pulled.err != nil {
			logger.ErrorContext(ctx, "pull data failed", "workflow", wf.Name, "duration_ms", time.Since(pullStart).Milliseconds(), "error", pulled.err)
			return nil, fmt.Errorf("pull_data: %w", pulled.err)
		}
		if extra == nil {
			extra = make(map[string]any)
		}
		extra["context"] = pulled.context
		logger.DebugContext(ctx, "pull data completed", "workflow", wf.Name, "duration_ms", time.Since(pullStart).Milliseconds(), "context_keys", getKeys(pulled.context))
	}

	// Output transform
	outputStart := time.Now()
	output, err := runOutputTransform(ctx, wf.OutputScript, input, results, extra, wf.Name, e.scriptTimeout, e.personalJiraResolver, e.puller.client)
	if err != nil {
		return nil, fmt.Errorf("output transform: %w", err)
	}
	outputDuration := time.Since(outputStart)

	logger.DebugContext(ctx, "output transform completed", "workflow", wf.Name, "duration_ms", outputDuration.Milliseconds())

	return output, nil
}

func runInputTransform(ctx context.Context, script string, input map[string]any, wfName string, timeout time.Duration, jiraResolver PersonalJiraResolver, client *http.Client) (map[string]any, error) {
	if script == "" {
		return input, nil
	}

	ctx, cancel := scriptContext(ctx, timeout)
	defer cancel()
	logger := logging.FromContext(ctx)

	vm := goja.New()
	if err := setupConsole(vm, ctx, logger, wfName, "input_transform"); err != nil {
		return nil, err
	}
	if err := vm.Set("input", input); err != nil {
		return nil, err
	}
	if err := vm.Set("jira", jiraAPI(vm, ctx, jiraResolver, client)); err != nil {
		return nil, err
	}

	val, err := runScriptWithContext(ctx, vm, script, timeout)
	if err != nil {
		return nil, err
	}

	exported := val.Export()
	m, ok := exported.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("input script must return an object, got %T", exported)
	}
	return m, nil
}

func runOutputTransform(ctx context.Context, script string, input map[string]any, results map[string]any, extra map[string]any, wfName string, timeout time.Duration, jiraResolver PersonalJiraResolver, client *http.Client) (any, error) {
	if script == "" {
		return results, nil
	}

	ctx, cancel := scriptContext(ctx, timeout)
	defer cancel()
	logger := logging.FromContext(ctx)

	vm := goja.New()
	if err := setupConsole(vm, ctx, logger, wfName, "output_transform"); err != nil {
		return nil, err
	}
	if err := vm.Set("input", input); err != nil {
		return nil, err
	}
	if err := vm.Set("results", results); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if err := vm.Set(k, v); err != nil {
			return nil, err
		}
	}
	if err := vm.Set("jira", jiraAPI(vm, ctx, jiraResolver, client)); err != nil {
		return nil, err
	}

	val, err := runScriptWithContext(ctx, vm, script, timeout)
	if err != nil {
		return nil, err
	}
	return val.Export(), nil
}

// runScript executes script on vm and interrupts it when timeout elapses or ctx
// is cancelled. goja can only interrupt JavaScript code, not native built-ins
// such as a single long-running regular expression match.
func runScript(ctx context.Context, vm *goja.Runtime, script string, timeout time.Duration) (goja.Value, error) {
	ctx, cancel := scriptContext(ctx, timeout)
	defer cancel()
	return runScriptWithContext(ctx, vm, script, timeout)
}

func scriptContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func runScriptWithContext(ctx context.Context, vm *goja.Runtime, script string, timeout time.Duration) (goja.Value, error) {
	stop := context.AfterFunc(ctx, func() { vm.Interrupt(ctx.Err()) })
	defer stop()

	val, err := vm.RunString(script)
	if err != nil {
		var interrupted *goja.InterruptedError
		if errors.As(err, &interrupted) && ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && timeout > 0 {
				return nil, fmt.Errorf("script exceeded time limit of %s: %w", timeout, ctx.Err())
			}
			return nil, fmt.Errorf("script aborted: %w", ctx.Err())
		}
		return nil, err
	}
	return val, nil
}

func (e *Engine) executeQueries(ctx context.Context, queries []store.Query, params map[string]any, logger *slog.Logger, wfName string) (map[string]any, error) {
	stages := groupByStage(queries)
	results := make(map[string]any)
	var mu sync.Mutex

	for stageIdx, stage := range stages {
		scope := buildScope(results, params)

		labels := make([]string, len(stage))
		for i, q := range stage {
			labels[i] = q.Label
		}
		logger.DebugContext(ctx, "executing stage queries", "workflow", wfName, "stage", stageIdx, "query_count", len(stage), "query_labels", labels)

		var wg sync.WaitGroup
		errs := make([]error, len(stage))

		for i, q := range stage {
			wg.Add(1)
			go func(idx int, query store.Query) {
				defer wg.Done()
				stageStart := time.Now()
				resolvedSQL, args := resolveNamedParams(query.SQLText, scope)
				rows, err := e.runner.RunQuery(ctx, resolvedSQL, args)
				duration := time.Since(stageStart)

				if err != nil {
					errs[idx] = fmt.Errorf("query %q: %w", query.Label, err)
					logger.ErrorContext(ctx, "query execution failed", "workflow", wfName, "stage", stageIdx, "label", query.Label, "duration_ms", duration.Milliseconds(), "error", err)
					return
				}
				mu.Lock()
				results[query.Label] = rows
				mu.Unlock()
				logger.DebugContext(ctx, "query executed", "workflow", wfName, "stage", stageIdx, "label", query.Label, "sql", resolvedSQL, "args_count", len(args), "duration_ms", duration.Milliseconds(), "rows_returned", len(rows))
			}(i, q)
		}
		wg.Wait()

		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
	}

	return results, nil
}

func buildScope(results map[string]any, params map[string]any) map[string]any {
	scope := make(map[string]any, len(results)+len(params))
	for k, v := range results {
		scope[k] = v
	}
	for k, v := range params {
		scope[k] = v
	}
	return scope
}

func resolveNamedParams(sqlText string, scope map[string]any) (string, []any) {
	var args []any
	var out strings.Builder
	i, n := 0, len(sqlText)

	for i < n {
		c := sqlText[i]

		if c == '-' && i+1 < n && sqlText[i+1] == '-' {
			start := i
			i += 2
			for i < n && sqlText[i] != '\n' {
				i++
			}
			out.WriteString(sqlText[start:i])
			continue
		}

		if c == '/' && i+1 < n && sqlText[i+1] == '*' {
			start := i
			i += 2
			for i+1 < n && !(sqlText[i] == '*' && sqlText[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			out.WriteString(sqlText[start:i])
			continue
		}

		// MySQL treats '#' as a line comment, like '-- '.
		if c == '#' {
			start := i
			for i < n && sqlText[i] != '\n' {
				i++
			}
			out.WriteString(sqlText[start:i])
			continue
		}

		// Quoted strings ('...', "...") and identifiers (`...`) are copied
		// verbatim so a ':name' inside them is never treated as a parameter.
		// A doubled quote character escapes itself; inside strings a
		// backslash escapes the next character (MySQL default sql_mode).
		if c == '\'' || c == '"' || c == '`' {
			start := i
			i++
			for i < n {
				if sqlText[i] == '\\' && c != '`' && i+1 < n {
					i += 2
					continue
				}
				if sqlText[i] == c {
					i++
					if i < n && sqlText[i] == c {
						i++
						continue
					}
					break
				}
				i++
			}
			out.WriteString(sqlText[start:i])
			continue
		}

		if c == ':' && i+1 < n && isParamStart(sqlText[i+1]) {
			i++
			start := i
			for i < n && isWordChar(sqlText[i]) {
				i++
			}
			name := sqlText[start:i]
			val := scope[name]
			if slice, ok := toSlice(val); ok {
				if len(slice) == 0 {
					out.WriteString("NULL")
				} else {
					for j, v := range slice {
						if j > 0 {
							out.WriteString(", ")
						}
						out.WriteByte('?')
						args = append(args, v)
					}
				}
			} else {
				out.WriteByte('?')
				args = append(args, val)
			}
			continue
		}

		out.WriteByte(c)
		i++
	}

	return out.String(), args
}

func isParamStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isWordChar(c byte) bool {
	return isParamStart(c) || (c >= '0' && c <= '9')
}

func toSlice(v any) ([]any, bool) {
	if v == nil {
		return nil, false
	}
	if s, ok := v.([]any); ok {
		return s, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		result := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			result[i] = rv.Index(i).Interface()
		}
		return result, true
	}
	return nil, false
}

func groupByStage(queries []store.Query) [][]store.Query {
	if len(queries) == 0 {
		return nil
	}
	stageMap := make(map[int][]store.Query)
	for _, q := range queries {
		stageMap[q.Stage] = append(stageMap[q.Stage], q)
	}
	nums := make([]int, 0, len(stageMap))
	for s := range stageMap {
		nums = append(nums, s)
	}
	sort.Ints(nums)
	stages := make([][]store.Query, len(nums))
	for i, s := range nums {
		stages[i] = stageMap[s]
	}
	return stages
}

func getKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func setupConsole(vm *goja.Runtime, ctx context.Context, logger *slog.Logger, wfName, stage string) error {
	console := vm.NewObject()

	// Helper to stringify values safely
	stringify := func(v any) string {
		switch val := v.(type) {
		case nil:
			return "null"
		case string:
			return val
		case error:
			return val.Error()
		case fmt.Stringer:
			return val.String()
		default:
			// Try JSON encoding for complex objects
			if b, err := json.Marshal(val); err == nil {
				return string(b)
			}
			return fmt.Sprintf("%v", val)
		}
	}

	// Combine multiple arguments into a single message
	joinArgs := func(args []goja.Value) string {
		strs := make([]string, len(args))
		for i, v := range args {
			strs[i] = stringify(v.Export())
		}
		return strings.Join(strs, " ")
	}

	for _, fn := range []string{"log", "info", "warn", "error", "debug"} {
		err := console.Set(fn, func(call goja.FunctionCall) goja.Value {
			msg := joinArgs(call.Arguments)
			// Truncate long messages (UTF-8 safe)
			runes := []rune(msg)
			if len(runes) > 2048 {
				msg = string(runes[:2048]) + " [truncated]"
			}

			// Map console functions to slog levels
			switch fn {
			case "log", "debug":
				logger.DebugContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)
			case "info":
				logger.InfoContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)
			case "warn":
				logger.WarnContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)
			case "error":
				logger.ErrorContext(ctx, msg, "source", "script", "workflow", wfName, "stage", stage)
			}
			return goja.Undefined()
		})
		if err != nil {
			return err
		}
	}
	return vm.Set("console", console)
}
