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

	"github.com/dop251/goja"

	"github.com/fullsend-ai/metrics-executor/internal/workflowidentity"
)

func jiraAPI(vm *goja.Runtime, ctx context.Context, resolver PersonalJiraResolver, client *http.Client) map[string]func(goja.FunctionCall) goja.Value {
	return map[string]func(goja.FunctionCall) goja.Value{
		"search": func(call goja.FunctionCall) goja.Value {
			issues, err := jiraSearch(ctx, strings.TrimSpace(call.Argument(0).String()), resolver, client)
			if err != nil {
				return vm.ToValue(map[string]any{"error": err.Error()})
			}
			return vm.ToValue(issues)
		},
	}
}

func jiraSearch(ctx context.Context, jql string, resolver PersonalJiraResolver, client *http.Client) ([]map[string]any, error) {
	if jql == "" {
		return nil, fmt.Errorf("JQL query is required")
	}
	user, ok := workflowidentity.FromContext(ctx)
	if !ok || strings.TrimSpace(user.Email) == "" {
		return nil, fmt.Errorf("Jira queries require an authenticated user")
	}
	if resolver == nil {
		return nil, fmt.Errorf("personal Jira token storage is unavailable")
	}
	credentials, err := resolver.ResolvePersonalJira(ctx, user.Email)
	if err != nil {
		return nil, err
	}
	endpoint, err := checkJiraURL(credentials.Endpoint)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(map[string]any{"jql": jql, "maxResults": 100})
	if err != nil {
		return nil, fmt.Errorf("encode JQL query: %w", err)
	}
	baseURL := strings.TrimSuffix(strings.TrimRight(endpoint.String(), "/"), "/rest")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/rest/api/3/search/jql", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build Jira request: %w", err)
	}
	req.SetBasicAuth(credentials.Username, credentials.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	jiraClient := *client
	jiraClient.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		if next.URL.Scheme != "https" || next.URL.Host != endpoint.Host {
			return fmt.Errorf("Jira redirects must remain on the original HTTPS endpoint")
		}
		return nil
	}
	resp, err := jiraClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query Jira: %w", err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, pullJSONMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Jira response: %w", err)
	}
	if len(responseBody) > pullJSONMaxBytes {
		return nil, fmt.Errorf("Jira response exceeds %d bytes", pullJSONMaxBytes)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("Jira search returned %d: %s", resp.StatusCode, strings.TrimSpace(string(responseBody)))
	}
	var result struct {
		Issues []map[string]any `json:"issues"`
	}
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return nil, fmt.Errorf("decode Jira response: %w", err)
	}
	if result.Issues == nil {
		result.Issues = []map[string]any{}
	}
	return result.Issues, nil
}

func checkJiraURL(raw string) (*url.URL, error) {
	if err := checkPullJSONURL(raw); err != nil {
		return nil, fmt.Errorf("invalid personal Jira endpoint: %w", err)
	}
	endpoint, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid personal Jira endpoint: %w", err)
	}
	if endpoint.Scheme != "https" {
		return nil, fmt.Errorf("personal Jira endpoint must use HTTPS")
	}
	return endpoint, nil
}
