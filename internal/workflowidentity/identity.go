package workflowidentity

import (
	"context"
)

const HeaderEmail = "X-Workflow-User-Email"

type User struct {
	Email string
}

type contextKey struct{}

func WithUser(ctx context.Context, user User) context.Context {
	return context.WithValue(ctx, contextKey{}, user)
}

func FromContext(ctx context.Context) (User, bool) {
	user, ok := ctx.Value(contextKey{}).(User)
	return user, ok
}
