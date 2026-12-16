package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/fullsend-ai/metrics-executor/internal/store"
	"github.com/fullsend-ai/metrics-executor/internal/workflowidentity"
)

func TestWorkflowSignatureMatchesOrgPulse(t *testing.T) {
	body := []byte(`{"team_id":"fullsend-ai"}`)
	got := workflowidentity.Sign([]byte("shared-secret"), "person@example.com", "1700000000", "POST", "/workflows/wf", "mode=active", body)
	const expected = "5e247f3e79d79972734f9086956b2a461c5c518a49154d8d903009c0bdcc98b6"
	if got != expected {
		t.Fatalf("signature = %s", got)
	}
}

func TestWorkflowIdentityBindsBodyAndQuery(t *testing.T) {
	key, email := "shared-secret", "person@example.com"
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	body := []byte(`{"team_id":"fullsend-ai"}`)
	signature := workflowidentity.Sign([]byte(key), email, timestamp, "POST", "/workflows/wf", "mode=active", body)
	for _, tc := range []struct {
		name, query  string
		body         []byte
		wantIdentity bool
	}{
		{"valid", "mode=active", body, true},
		{"changed body", "mode=active", []byte(`{"team_id":"other"}`), false},
		{"changed query", "mode=other", body, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			h := withWorkflowIdentity(key, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				called = true
				_, ok := workflowidentity.FromContext(r.Context())
				if ok != tc.wantIdentity {
					t.Errorf("identity present = %t", ok)
				}
				got, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(got, tc.body) {
					t.Errorf("body = %q, err = %v", got, err)
				}
			}))
			req := httptest.NewRequest("POST", "/workflows/wf?"+tc.query, bytes.NewReader(tc.body))
			req.Header.Set(workflowidentity.HeaderEmail, email)
			req.Header.Set(workflowidentity.HeaderTimestamp, timestamp)
			req.Header.Set(workflowidentity.HeaderSignature, signature)
			h.ServeHTTP(httptest.NewRecorder(), req)
			if !called {
				t.Fatal("handler not called")
			}
		})
	}
}

func TestWorkflowIdentityBodyErrorsUseJSON(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       io.Reader
		wantStatus int
		wantError  string
	}{
		{"unreadable", iotest.ErrReader(io.ErrUnexpectedEOF), http.StatusBadRequest, "invalid request body"},
		{"oversized", strings.NewReader(strings.Repeat("x", MaxRequestBodyBytes+1)), http.StatusRequestEntityTooLarge, "request body too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := withWorkflowIdentity("secret", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected handler call") }))
			req := httptest.NewRequest(http.MethodPost, "/workflows/wf", tc.body)
			req.Header.Set(workflowidentity.HeaderEmail, "person@example.com")
			req.Header.Set(workflowidentity.HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
			req.Header.Set(workflowidentity.HeaderSignature, "present")
			response := httptest.NewRecorder()
			h.ServeHTTP(response, req)
			if response.Code != tc.wantStatus || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") || !strings.Contains(response.Body.String(), tc.wantError) {
				t.Fatalf("status=%d content-type=%q body=%q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
			}
		})
	}
}

func TestWorkflowIdentitySkipsBodyForUnsignedRequests(t *testing.T) {
	called := false
	h := withWorkflowIdentity("secret", http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { called = true }))
	req := httptest.NewRequest(http.MethodPost, "/health/live", iotest.ErrReader(io.ErrUnexpectedEOF))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("unsigned request did not reach handler")
	}
}

type blockingIdentityBody struct {
	started chan struct{}
	release chan struct{}
}

func (body *blockingIdentityBody) Read(_ []byte) (int, error) {
	close(body.started)
	<-body.release
	return 0, io.EOF
}

func TestWorkflowIdentityBodyReadRespectsConcurrencyLimit(t *testing.T) {
	srv := workflowServer(t, Options{WorkflowIdentitySigningKey: "secret", MaxConcurrentExecutions: 1}, &mockEngine{})
	body := &blockingIdentityBody{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	defer func() {
		close(body.release)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("first request did not finish")
		}
	}()
	req := httptest.NewRequest(http.MethodPost, "/workflows/wf", body)
	req.Header.Set(workflowidentity.HeaderEmail, "person@example.com")
	req.Header.Set(workflowidentity.HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set(workflowidentity.HeaderSignature, "invalid")
	go func() { srv.Handler().ServeHTTP(httptest.NewRecorder(), req); close(done) }()
	select {
	case <-body.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first body read did not start")
	}
	second := httptest.NewRequest(http.MethodPost, "/workflows/wf", iotest.ErrReader(io.ErrUnexpectedEOF))
	second.Header = req.Header.Clone()
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, second)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("saturated request status = %d, want 503", response.Code)
	}
}

func TestWorkflowIdentityIsNotAppliedToHealth(t *testing.T) {
	srv := NewWithOptions(Options{WorkflowIdentitySigningKey: "secret"}, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/health/live", iotest.ErrReader(io.ErrUnexpectedEOF))
	req.Header.Set(workflowidentity.HeaderEmail, "person@example.com")
	req.Header.Set(workflowidentity.HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set(workflowidentity.HeaderSignature, "invalid")
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", response.Code)
	}
}

type identityEngine struct {
	email string
}

func (e *identityEngine) Execute(ctx context.Context, _ *store.Workflow, _ map[string]any) (any, error) {
	user, ok := workflowidentity.FromContext(ctx)
	if ok {
		e.email = user.Email
	}
	return map[string]any{}, nil
}

func TestWorkflowHandlerPassesForwardedUserIdentity(t *testing.T) {
	eng := &identityEngine{}
	key := "shared-secret"
	srv := workflowServer(t, Options{WorkflowIdentitySigningKey: key}, eng)
	req := httptest.NewRequest(http.MethodGet, "/workflows/wf", nil)
	email := "person@example.com"
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set(workflowidentity.HeaderEmail, email)
	req.Header.Set(workflowidentity.HeaderTimestamp, timestamp)
	req.Header.Set(workflowidentity.HeaderSignature, workflowidentity.Sign([]byte(key), email, timestamp, req.Method, req.URL.Path, req.URL.RawQuery, nil))
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)

	if eng.email != email {
		t.Fatalf("forwarded email = %q", eng.email)
	}
}

func TestWorkflowHandlerIgnoresUnsignedUserIdentity(t *testing.T) {
	eng := &identityEngine{}
	srv := workflowServer(t, Options{WorkflowIdentitySigningKey: "shared-secret"}, eng)
	req := httptest.NewRequest(http.MethodGet, "/workflows/wf", nil)
	req.Header.Set(workflowidentity.HeaderEmail, "person@example.com")
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)

	if eng.email != "" {
		t.Fatalf("unsigned identity was accepted for %q", eng.email)
	}
}
