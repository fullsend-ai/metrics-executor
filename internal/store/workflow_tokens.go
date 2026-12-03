package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const encryptedTokenPrefix = "enc:v1:"

type secretBox struct {
	aead cipher.AEAD
}

func ParseSecretKey(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if key, err := base64.StdEncoding.DecodeString(value); err == nil && len(key) == 32 {
		return key, nil
	}
	if key, err := hex.DecodeString(value); err == nil && len(key) == 32 {
		return key, nil
	}
	return nil, errors.New("CONFIG_ENCRYPTION_KEY must be 32 bytes, base64- or hex-encoded")
}

func newSecretBox(key []byte) (*secretBox, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &secretBox{aead: aead}, nil
}

func (s *MySQLStore) EnableTokenEncryption(value string) error {
	if value == "" {
		return nil
	}
	key, err := ParseSecretKey(value)
	if err != nil {
		return err
	}
	box, err := newSecretBox(key)
	if err != nil {
		return err
	}
	s.secrets = box
	return nil
}

// ResolveWorkflowToken returns a value for a workflow settings token reference.
// The executor is intentionally read-only and accesses this shared table directly.
func (s *MySQLStore) ResolveWorkflowToken(ctx context.Context, key string) (string, error) {
	var value string
	if err := s.db.QueryRowContext(ctx, `SELECT token_value FROM workflow_tokens WHERE token_key=?`, key).Scan(&value); err != nil {
		return "", fmt.Errorf("query workflow token: %w", err)
	}
	if !strings.HasPrefix(value, encryptedTokenPrefix) {
		return value, nil
	}
	if s.secrets == nil {
		return "", errors.New("workflow token is encrypted but CONFIG_ENCRYPTION_KEY is not set")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, encryptedTokenPrefix))
	if err != nil {
		return "", fmt.Errorf("decode workflow token: %w", err)
	}
	nonceSize := s.secrets.aead.NonceSize()
	if len(raw) < nonceSize {
		return "", errors.New("decrypt workflow token: ciphertext too short")
	}
	plain, err := s.secrets.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt workflow token: %w", err)
	}
	return string(plain), nil
}
