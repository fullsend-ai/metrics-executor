package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/fullsend-ai/metrics-executor/internal/store"
	"github.com/fullsend-ai/metrics-executor/internal/workflowidentity"
)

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
	req.Header.Set(workflowidentity.HeaderSignature, workflowidentity.Sign([]byte(key), email, timestamp, req.Method, req.URL.Path, req.URL.RawQuery, workflowidentity.BodyDigest(nil)))
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)

	if eng.email != email {
		t.Fatalf("forwarded email = %q", eng.email)
	}
}

func TestWorkflowHandlerRejectsIdentityForModifiedBody(t *testing.T) {
	eng := &identityEngine{}
	key := "shared-secret"
	srv := workflowServer(t, Options{WorkflowIdentitySigningKey: key}, eng)
	body := []byte(`{"team":"other"}`)
	req := httptest.NewRequest(http.MethodPost, "/workflows/wf", bytes.NewReader(body))
	email := "person@example.com"
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set(workflowidentity.HeaderEmail, email)
	req.Header.Set(workflowidentity.HeaderTimestamp, timestamp)
	req.Header.Set(workflowidentity.HeaderSignature, workflowidentity.Sign([]byte(key), email, timestamp, req.Method, req.URL.Path, req.URL.RawQuery, workflowidentity.BodyDigest([]byte(`{"team":"original"}`))))
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)

	if eng.email != "" {
		t.Fatalf("modified body accepted identity for %q", eng.email)
	}
}

func TestWorkflowHandlerRejectsIdentityForModifiedQuery(t *testing.T) {
	eng := &identityEngine{}
	key := "shared-secret"
	srv := workflowServer(t, Options{WorkflowIdentitySigningKey: key}, eng)
	req := httptest.NewRequest(http.MethodGet, "/workflows/wf?scope=other", nil)
	email := "person@example.com"
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set(workflowidentity.HeaderEmail, email)
	req.Header.Set(workflowidentity.HeaderTimestamp, timestamp)
	req.Header.Set(workflowidentity.HeaderSignature, workflowidentity.Sign([]byte(key), email, timestamp, req.Method, req.URL.Path, "scope=original", workflowidentity.BodyDigest(nil)))
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)

	if eng.email != "" {
		t.Fatalf("modified query accepted identity for %q", eng.email)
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
