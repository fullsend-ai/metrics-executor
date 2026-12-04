package workflowidentity

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
)

const (
	HeaderEmail     = "X-Workflow-User-Email"
	HeaderTimestamp = "X-Workflow-User-Timestamp"
	HeaderSignature = "X-Workflow-User-Signature"
)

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

func BodyDigest(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func Sign(key []byte, email, timestamp, method, path, rawQuery, bodyDigest string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(email))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(method))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(path))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(rawQuery))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(bodyDigest))
	return hex.EncodeToString(mac.Sum(nil))
}

func Verify(key []byte, email, timestamp, method, path, rawQuery, bodyDigest, signature string) bool {
	expected, err := hex.DecodeString(Sign(key, email, timestamp, method, path, rawQuery, bodyDigest))
	if err != nil {
		return false
	}
	actual, err := hex.DecodeString(signature)
	if err != nil || len(actual) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare(actual, expected) == 1
}
