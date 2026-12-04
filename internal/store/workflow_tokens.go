package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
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

type PersonalJiraCredentials struct {
	Endpoint string
	Username string
	Token    string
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

// CheckTokenEncryption verifies that encrypted workflow tokens can be read
// before the service starts accepting workflow requests.
func (s *MySQLStore) CheckTokenEncryption(ctx context.Context) error {
	for _, check := range []struct {
		name  string
		query string
	}{
		{"workflow token", `SELECT token_value FROM workflow_tokens WHERE token_value LIKE ? LIMIT 1`},
		{"personal Jira token", `SELECT config_value FROM entity_config WHERE config_key = 'personal_jira_token' AND config_value LIKE ? LIMIT 1`},
	} {
		var value string
		err := s.db.QueryRowContext(ctx, check.query, encryptedTokenPrefix+"%").Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check encrypted %s: %w", check.name, err)
		}
		if s.secrets == nil {
			return fmt.Errorf("encrypted %ss exist but CONFIG_ENCRYPTION_KEY is not set", check.name)
		}
		if _, err := s.decrypt(value); err != nil {
			return fmt.Errorf("decrypt %s: %w", check.name, err)
		}
	}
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
	return s.decryptWorkflowToken(value)
}

func (s *MySQLStore) decryptWorkflowToken(value string) (string, error) {
	if s.secrets == nil {
		return "", errors.New("workflow token is encrypted but CONFIG_ENCRYPTION_KEY is not set")
	}
	return s.decrypt(value)
}

func (s *MySQLStore) decrypt(value string) (string, error) {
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

func (s *MySQLStore) ResolvePersonalJira(ctx context.Context, email string) (PersonalJiraCredentials, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT config_key, COALESCE(config_value, '') FROM entity_config
		 WHERE entity_type = 'user' AND entity_id = ? AND config_key IN
		 ('personal_jira_endpoint', 'personal_jira_token', 'personal_jira_username')`, email)
	if err != nil {
		return PersonalJiraCredentials{}, fmt.Errorf("query personal Jira configuration: %w", err)
	}
	defer rows.Close()

	values := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return PersonalJiraCredentials{}, fmt.Errorf("scan personal Jira configuration: %w", err)
		}
		if strings.HasPrefix(value, encryptedTokenPrefix) {
			if s.secrets == nil {
				return PersonalJiraCredentials{}, errors.New("personal Jira token is encrypted but CONFIG_ENCRYPTION_KEY is not set")
			}
			value, err = s.decrypt(value)
			if err != nil {
				return PersonalJiraCredentials{}, fmt.Errorf("decrypt personal Jira token: %w", err)
			}
		}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		return PersonalJiraCredentials{}, fmt.Errorf("read personal Jira configuration: %w", err)
	}

	credentials := PersonalJiraCredentials{
		Endpoint: values["personal_jira_endpoint"],
		Username: values["personal_jira_username"],
		Token:    values["personal_jira_token"],
	}
	if credentials.Endpoint == "" || credentials.Token == "" {
		return PersonalJiraCredentials{}, errors.New("no personal Jira token configured")
	}
	return credentials, nil
}
