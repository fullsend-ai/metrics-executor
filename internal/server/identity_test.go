package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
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
