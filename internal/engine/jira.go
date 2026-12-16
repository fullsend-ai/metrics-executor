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
		"searchComplete": func(call goja.FunctionCall) goja.Value {
			issues, complete, err := jiraSearchAll(ctx, strings.TrimSpace(call.Argument(0).String()), resolver, client)
			if err != nil {
				return vm.ToValue(map[string]any{"error": err.Error()})
			}
			return vm.ToValue(map[string]any{"issues": issues, "complete": complete})
		},
	}
}

func jiraSearch(ctx context.Context, jql string, resolver PersonalJiraResolver, client *http.Client) ([]map[string]any, error) {
	target, err := resolveJiraSearchTarget(ctx, jql, resolver)
	if err != nil {
		return nil, err
	}
	page, err := jiraSearchPage(ctx, jql, target, client, false, "", pullJSONMaxBytes)
	return page.issues, err
}

const jiraSearchMaxPages = 10

type jiraSearchResult struct {
	issues   []map[string]any
	next     string
	complete bool
	valid    bool
	bytes    int
}

type jiraSearchTarget struct {
	endpoint *url.URL
	username string
	token    string
}

func jiraSearchAll(ctx context.Context, jql string, resolver PersonalJiraResolver, client *http.Client) ([]map[string]any, bool, error) {
	return jiraSearchAllWithLimit(ctx, jql, resolver, client, pullJSONMaxBytes)
}

func jiraSearchAllWithLimit(ctx context.Context, jql string, resolver PersonalJiraResolver, client *http.Client, maxBytes int) ([]map[string]any, bool, error) {
	target, err := resolveJiraSearchTarget(ctx, jql, resolver)
	if err != nil {
		return nil, false, err
	}
	issues := []map[string]any{}
	token := ""
	remaining := maxBytes
	for range jiraSearchMaxPages {
		if remaining <= 0 {
			return issues, false, nil
		}
		page, err := jiraSearchPage(ctx, jql, target, client, true, token, remaining)
		if err != nil {
			return nil, false, err
		}
		remaining -= page.bytes
		if !page.valid {
			return issues, false, nil
		}
		issues = append(issues, page.issues...)
		if page.next == "" {
			return issues, page.complete, nil
		}
		token = page.next
	}
	return issues, false, nil
}

func resolveJiraSearchTarget(ctx context.Context, jql string, resolver PersonalJiraResolver) (jiraSearchTarget, error) {
	var empty jiraSearchTarget
	if jql == "" {
		return empty, fmt.Errorf("JQL query is required")
	}
	user, ok := workflowidentity.FromContext(ctx)
	if !ok || strings.TrimSpace(user.Email) == "" {
		return empty, fmt.Errorf("Jira queries require an authenticated user")
	}
	if resolver == nil {
		return empty, fmt.Errorf("personal Jira token storage is unavailable")
	}
	credentials, err := resolver.ResolvePersonalJira(ctx, user.Email)
	if err != nil {
		return empty, err
	}
	endpoint, err := checkJiraURL(credentials.Endpoint)
	if err != nil {
		return empty, err
	}
	return jiraSearchTarget{endpoint: endpoint, username: credentials.Username, token: credentials.Token}, nil
}

func jiraSearchPage(ctx context.Context, jql string, target jiraSearchTarget, client *http.Client, journeyFields bool, pageToken string, maxBytes int) (jiraSearchResult, error) {
	var empty jiraSearchResult

	query := map[string]any{"jql": jql, "maxResults": 100}
	if pageToken != "" {
		query["nextPageToken"] = pageToken
	}
	if journeyFields {
		query["fields"] = []string{"key", "summary", "status", "updated", "labels", "parent", "issuetype"}
	}
	body, err := json.Marshal(query)
	if err != nil {
		return empty, fmt.Errorf("encode JQL query: %w", err)
	}
	baseURL := strings.TrimSuffix(strings.TrimRight(target.endpoint.String(), "/"), "/rest")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/rest/api/3/search/jql", bytes.NewReader(body))
	if err != nil {
		return empty, fmt.Errorf("build Jira request: %w", err)
	}
	req.SetBasicAuth(target.username, target.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	jiraClient := *client
	jiraClient.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		if next.URL.Scheme != "https" || next.URL.Host != target.endpoint.Host {
			return fmt.Errorf("Jira redirects must remain on the original HTTPS endpoint")
		}
		return nil
	}
	resp, err := jiraClient.Do(req)
	if err != nil {
		return empty, fmt.Errorf("query Jira: %w", err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return empty, fmt.Errorf("read Jira response: %w", err)
	}
	if len(responseBody) > maxBytes {
		return empty, fmt.Errorf("Jira response exceeds %d bytes", maxBytes)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return empty, fmt.Errorf("Jira search returned %d: %s", resp.StatusCode, strings.TrimSpace(string(responseBody)))
	}
	var result struct {
		Issues        []map[string]any `json:"issues"`
		NextPageToken string           `json:"nextPageToken"`
		IsLast        *bool            `json:"isLast"`
		Total         *int             `json:"total"`
	}
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return empty, fmt.Errorf("decode Jira response: %w", err)
	}
	hasIssues := result.Issues != nil
	complete := hasIssues && result.NextPageToken == "" && ((result.IsLast != nil && *result.IsLast) || (result.IsLast == nil && pageToken == "" && result.Total != nil && *result.Total == len(result.Issues)))
	if result.Issues == nil {
		result.Issues = []map[string]any{}
	}
	return jiraSearchResult{issues: result.Issues, next: result.NextPageToken, complete: complete, valid: hasIssues, bytes: len(responseBody)}, nil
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
