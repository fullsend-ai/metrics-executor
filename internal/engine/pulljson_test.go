package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullsend-ai/metrics-executor/internal/store"
)

func TestParseWorkflowSettings(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
		wantErr          bool
	}{
		{name: "empty", text: "", want: ""},
		{name: "empty object", text: "{}", want: ""},
		{name: "url", text: `{"pullJSONURL": " https://example.com/x.json "}`, want: "https://example.com/x.json"},
		{name: "not object", text: `[1]`, wantErr: true},
		{name: "invalid", text: `{`, wantErr: true},
		{name: "bad scheme", text: `{"pullJSONURL": "file:///etc/passwd"}`, wantErr: true},
		{name: "no host", text: `{"pullJSONURL": "https://"}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWorkflowSettings(tc.text)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && got.PullJSONURL != tc.want {
				t.Fatalf("PullJSONURL = %q, want %q", got.PullJSONURL, tc.want)
			}
		})
	}
}

func jsonServer(t *testing.T, body string, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestJSONPullerCachesAndDedupes(t *testing.T) {
	srv, hits := jsonServer(t, `{"a":1}`, http.StatusOK)
	p := newJSONPuller(true, nil)
	now := time.Now()
	p.now = func() time.Time { return now }

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.Pull(context.Background(), srv.URL, ""); err != nil {
				t.Errorf("pull: %v", err)
			}
		}()
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("concurrent pulls hit server %d times, want 1", hits.Load())
	}
	now = now.Add(pullJSONCacheTTL - time.Second)
	_, _ = p.Pull(context.Background(), srv.URL, "")
	if hits.Load() != 1 {
		t.Fatalf("cached pull refetched, hits=%d", hits.Load())
	}
	now = now.Add(2 * time.Second)
	_, _ = p.Pull(context.Background(), srv.URL, "")
	if hits.Load() != 2 {
		t.Fatalf("expired entry not refetched, hits=%d", hits.Load())
	}
}

func TestJSONPullerErrorsNotCached(t *testing.T) {
	srv, hits := jsonServer(t, `x`, http.StatusBadGateway)
	p := newJSONPuller(true, nil)
	for range 2 {
		if _, err := p.Pull(context.Background(), srv.URL, ""); err == nil {
			t.Fatal("expected error")
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}
}

func TestJSONPullerEvictsResponsesOverCacheBudget(t *testing.T) {
	srv, _ := jsonServer(t, `{"value":"cached"}`, http.StatusOK)
	p := newJSONPuller(true, nil)
	p.maxCacheBytes = len(`{"value":"cached"}`)

	if _, err := p.Pull(context.Background(), srv.URL+"/one", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Pull(context.Background(), srv.URL+"/two", ""); err != nil {
		t.Fatal(err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cacheBytes > p.maxCacheBytes {
		t.Fatalf("cache size = %d, budget = %d", p.cacheBytes, p.maxCacheBytes)
	}
	if len(p.entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(p.entries))
	}
}

func TestJSONPullerBlocksLoopbackByDefault(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	srv, hits := jsonServer(t, `{}`, http.StatusOK)
	if _, err := newJSONPuller(false, nil).Pull(context.Background(), srv.URL, ""); err == nil {
		t.Fatal("expected loopback to be refused")
	}
	if hits.Load() != 0 {
		t.Fatal("refused URL must not be contacted")
	}
}

func TestExecute_CancellationDoesNotWaitForPullJSON(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	eng := New(&mockRunner{}, WithPullJSONAllowPrivate(true))
	done := make(chan error, 1)
	go func() {
		_, err := eng.Execute(ctx, &store.Workflow{
			OutputScript: `({})`,
			Settings:     `{"pullJSONURL":"` + srv.URL + `"}`,
		}, map[string]any{})
		done <- err
	}()

	<-started
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("Execute error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Execute waited for the detached JSON fetch")
	}
}

func TestJSONPullerSendsBearerTokenAndSeparatesCache(t *testing.T) {
	var headers []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	p := newJSONPuller(true, nil)
	if _, err := p.Pull(context.Background(), srv.URL, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Pull(context.Background(), srv.URL, "second"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(headers) != 2 || headers[0] != "Bearer first" || headers[1] != "Bearer second" {
		t.Fatalf("authorization headers = %v", headers)
	}
}

type testTokenResolver map[string]string

func (r testTokenResolver) ResolveWorkflowToken(_ context.Context, key string) (string, error) {
	return r[key], nil
}

func TestExecute_ResolvesBearerTokenReference(t *testing.T) {
	var gotAuthorization string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	eng := New(&mockRunner{},
		WithPullJSONAllowPrivate(true),
		WithWorkflowTokenResolver(testTokenResolver{"metrics": "stored-token"}),
		WithWorkflowTokenAccess(map[string][]string{"wf": {"metrics"}}))
	wf := &store.Workflow{
		Name:         "wf",
		InputScript:  `(input)`,
		OutputScript: `({ok: pulledJSON.ok})`,
		Settings:     `{"pullJSONURL":"` + srv.URL + `","pullJSONBearerToken":"@metrics"}`,
	}
	if _, err := eng.Execute(context.Background(), wf, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if gotAuthorization != "Bearer stored-token" {
		t.Fatalf("Authorization = %q", gotAuthorization)
	}
}

func TestExecute_PulledJSONWithQueries(t *testing.T) {
	srv, hits := jsonServer(t, `{"teams":["a","b"]}`, http.StatusOK)
	runner := &mockRunner{results: map[string][]map[string]any{"SELECT 1": {{"n": 1}}}}
	eng := New(runner, WithPullJSONAllowPrivate(true))
	wf := &store.Workflow{
		Name:        "wf",
		InputScript: `(input)`,
		// Mutations must not leak into later executions through the cache.
		OutputScript: `var n = pulledJSON.teams.length; pulledJSON.teams.push("x"); ({teams: n, rows: results.q.length})`,
		Settings:     `{"pullJSONURL": "` + srv.URL + `"}`,
		Queries:      []store.Query{{Label: "q", SQLText: "SELECT 1"}},
	}
	for range 2 {
		out, err := eng.Execute(context.Background(), wf, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		m := out.(map[string]any)
		if m["teams"] != int64(2) || m["rows"] != int64(1) {
			t.Fatalf("output = %v", m)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected one fetch across executions, hits=%d", hits.Load())
	}
}

func TestExecute_PullJSONError(t *testing.T) {
	srv, _ := jsonServer(t, `x`, http.StatusNotFound)
	eng := New(&mockRunner{}, WithPullJSONAllowPrivate(true))
	wf := &store.Workflow{OutputScript: `({})`, Settings: `{"pullJSONURL": "` + srv.URL + `"}`}
	_, err := eng.Execute(context.Background(), wf, map[string]any{})
	if err == nil || !strings.HasPrefix(err.Error(), "pull_json:") {
		t.Fatalf("err = %v, want pull_json error", err)
	}
}

func TestExecute_NoSettingsLeavesPulledJSONUndefined(t *testing.T) {
	eng := New(&mockRunner{})
	out, err := eng.Execute(context.Background(), &store.Workflow{OutputScript: `(typeof pulledJSON)`}, map[string]any{})
	if err != nil || out != "undefined" {
		t.Fatalf("got (%v, %v)", out, err)
	}
}

func TestExecute_InvalidSettings(t *testing.T) {
	eng := New(&mockRunner{})
	_, err := eng.Execute(context.Background(), &store.Workflow{OutputScript: `({})`, Settings: `{bad`}, map[string]any{})
	if err == nil || !strings.HasPrefix(err.Error(), "settings:") {
		t.Fatalf("err = %v, want settings error", err)
	}
}
