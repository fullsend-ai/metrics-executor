package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dop251/goja"

	"github.com/fullsend-ai/metrics-executor/internal/logging"
)

type pullDataResult struct {
	context map[string]any
	err     error
}

// startPullData runs the optional script concurrently with SQL and pullJSON.
func (e *Engine) startPullData(ctx context.Context, script string, input map[string]any, wfName string) <-chan pullDataResult {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	input = clonePullDataInput(input)
	ch := make(chan pullDataResult, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				ch <- pullDataResult{err: fmt.Errorf("pull data panic: %v", recovered)}
			}
		}()
		data, err := runPullDataScript(ctx, script, input, wfName, e.scriptTimeout, e.tokenResolver,
			e.puller.client, func(key string) bool { return e.allowsWorkflowToken(wfName, key) })
		ch <- pullDataResult{context: data, err: err}
	}()
	return ch
}

func clonePullDataInput(input map[string]any) map[string]any {
	copy := make(map[string]any, len(input))
	for key, value := range input {
		copy[key] = clonePullDataValue(value)
	}
	return copy
}

func clonePullDataValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return clonePullDataInput(value)
	case []any:
		copy := make([]any, len(value))
		for i, item := range value {
			copy[i] = clonePullDataValue(item)
		}
		return copy
	default:
		return value
	}
}

func runPullDataScript(ctx context.Context, script string, input map[string]any, wfName string, timeout time.Duration, tokens WorkflowTokenResolver, client *http.Client, allowsToken func(string) bool) (map[string]any, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	logger := logging.FromContext(ctx)
	vm := goja.New()
	if err := setupConsole(vm, ctx, logger, wfName, "pull_data"); err != nil {
		return nil, err
	}
	data := map[string]any{}
	if err := vm.Set("input", input); err != nil {
		return nil, err
	}
	if err := vm.Set("context", data); err != nil {
		return nil, err
	}
	if err := vm.Set("tokens", tokenAPI(vm, ctx, tokens, allowsToken)); err != nil {
		return nil, err
	}
	if err := vm.Set("rest", restAPI(vm, ctx, client)); err != nil {
		return nil, err
	}
	if _, err := runScript(ctx, vm, script, 0); err != nil {
		return nil, err
	}
	return data, nil
}

func tokenAPI(vm *goja.Runtime, ctx context.Context, tokens WorkflowTokenResolver, allowsToken func(string) bool) map[string]func(goja.FunctionCall) goja.Value {
	return map[string]func(goja.FunctionCall) goja.Value{"get": func(call goja.FunctionCall) goja.Value {
		if tokens == nil {
			panic(vm.NewGoError(fmt.Errorf("workflow token store is not configured")))
		}
		key := strings.TrimSpace(call.Argument(0).String())
		if !workflowTokenKeyRe.MatchString(key) {
			panic(vm.NewGoError(fmt.Errorf("invalid workflow token key")))
		}
		if !allowsToken(key) {
			panic(vm.NewGoError(fmt.Errorf("workflow is not authorized to resolve token %q", key)))
		}
		value, err := tokens.ResolveWorkflowToken(ctx, key)
		if err != nil {
			panic(vm.NewGoError(fmt.Errorf("resolve workflow token: %w", err)))
		}
		return vm.ToValue(value)
	}}
}

func restAPI(vm *goja.Runtime, ctx context.Context, client *http.Client) map[string]func(goja.FunctionCall) goja.Value {
	request := func(method string, call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			panic(vm.NewTypeError("rest request requires a URL"))
		}
		response, err := doRESTRequest(ctx, client, method, call.Argument(0).String(), call.Argument(1).Export())
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(response)
	}
	return map[string]func(goja.FunctionCall) goja.Value{
		"request": func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError("rest.request(method, url, options) requires a method and URL"))
			}
			return request(call.Argument(0).String(), goja.FunctionCall{Arguments: call.Arguments[1:]})
		},
		"get":    func(call goja.FunctionCall) goja.Value { return request(http.MethodGet, call) },
		"post":   func(call goja.FunctionCall) goja.Value { return request(http.MethodPost, call) },
		"put":    func(call goja.FunctionCall) goja.Value { return request(http.MethodPut, call) },
		"patch":  func(call goja.FunctionCall) goja.Value { return request(http.MethodPatch, call) },
		"delete": func(call goja.FunctionCall) goja.Value { return request(http.MethodDelete, call) },
	}
}

func doRESTRequest(ctx context.Context, client *http.Client, method, rawURL string, rawOptions any) (map[string]any, error) {
	if err := checkPullJSONURL(rawURL); err != nil {
		return nil, err
	}
	options, _ := rawOptions.(map[string]any)
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if query, ok := options["query"].(map[string]any); ok {
		values := u.Query()
		for key, value := range query {
			values.Set(key, fmt.Sprint(value))
		}
		u.RawQuery = values.Encode()
	}
	var body io.Reader
	if value, ok := options["body"]; ok && value != nil {
		if text, ok := value.(string); ok {
			body = strings.NewReader(text)
		} else {
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("encode request body: %w", err)
			}
			body = bytes.NewReader(encoded)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if headers, ok := options["headers"].(map[string]any); ok {
		for key, value := range headers {
			req.Header.Set(key, fmt.Sprint(value))
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", u.Redacted(), err)
	}
	defer resp.Body.Close()
	bytes, err := io.ReadAll(io.LimitReader(resp.Body, pullJSONMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(bytes) > pullJSONMaxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", pullJSONMaxBytes)
	}
	out := map[string]any{"ok": resp.StatusCode >= 200 && resp.StatusCode < 300, "status": resp.StatusCode, "text": string(bytes), "headers": resp.Header}
	if json.Valid(bytes) {
		var parsed any
		if err := json.Unmarshal(bytes, &parsed); err == nil {
			out["json"] = parsed
		}
	}
	return out, nil
}
