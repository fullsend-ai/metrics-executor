package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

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
	srv := workflowServer(t, Options{}, eng)
	req := httptest.NewRequest(http.MethodGet, "/workflows/wf", nil)
	req.Header.Set(workflowidentity.HeaderEmail, "person@example.com")
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)

	if eng.email != "person@example.com" {
		t.Fatalf("forwarded email = %q", eng.email)
	}
}
