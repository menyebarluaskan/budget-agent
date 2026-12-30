// Package tokens manages workspace-scoped, HMAC-SHA256-hashed API bearer tokens.
package tokens

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const tokenPrefix = "ba_"

var (
	ErrNotFound     = errors.New("token not found")
	ErrInvalidToken = errors.New("invalid or revoked token")
)

var validScopes = map[string]bool{
	"read":  true,
	"write": true,
	"mcp":   true,
}

var defaultScopes = []string{"read", "write", "mcp"}

// Token is the public representation of an API token (never includes the hash).
type Token struct {
	ID          string   `json:"id"`
	WorkspaceID string   `json:"workspace_id"`
	Name        string   `json:"name"`
	Scopes      []string `json:"scopes"`
	LastUsedAt  *string  `json:"last_used_at,omitempty"`
	CreatedAt   string   `json:"created_at"`
	RevokedAt   *string  `json:"revoked_at,omitempty"`
}

// HasScope reports whether the token grants the given scope.
func (t Token) HasScope(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// CreateResult returns the stored token metadata and the one-time plaintext value.
type CreateResult struct {
	Token     Token  `json:"token"`
	Plaintext string `json:"plaintext"`
}

// Service creates, lists, authenticates, and revokes workspace API tokens.
type Service struct {
	db     *sql.DB
	pepper string
}

func NewService(db *sql.DB, pepper string) *Service {
	return &Service{db: db, pepper: pepper}
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

func hashToken(raw, pepper string) string {
	mac := hmac.New(sha256.New, []byte(pepper))
	_, _ = mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}

func normalizeScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		out := make([]string, len(defaultScopes))
		copy(out, defaultScopes)
		return out, nil
	}
	seen := make(map[string]bool, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		s := strings.ToLower(strings.TrimSpace(raw))
		if !validScopes[s] {
			return nil, fmt.Errorf("invalid scope %q (must be read, write, or mcp)", raw)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

func generatePlaintext() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *Service) Create(ctx context.Context, workspaceID, name string, scopes []string) (CreateResult, error) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return CreateResult{}, fmt.Errorf("name required")
	}
	if s.pepper == "" {
		return CreateResult{}, fmt.Errorf("token pepper not configured")
	}
	normalized, err := normalizeScopes(scopes)
	if err != nil {
		return CreateResult{}, err
	}
	plaintext, err := generatePlaintext()
	if err != nil {
		return CreateResult{}, err
	}
	scopesJSON, err := json.Marshal(normalized)
	if err != nil {
		return CreateResult{}, err
	}

	id := uuid.NewString()
	now := nowUTC()
	hash := hashToken(plaintext, s.pepper)
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO api_tokens (id, workspace_id, name, token_hash, scopes_json, created_at)
		VALUES (?,?,?,?,?,?)`,
		id, workspaceID, trimmedName, hash, string(scopesJSON), now)
	if err != nil {
		return CreateResult{}, err
	}

	return CreateResult{
		Token: Token{
			ID:          id,
			WorkspaceID: workspaceID,
			Name:        trimmedName,
			Scopes:      normalized,
			CreatedAt:   now,
		},
		Plaintext: plaintext,
	}, nil
}

func (s *Service) List(ctx context.Context, workspaceID string) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, workspace_id, name, scopes_json, last_used_at, created_at, revoked_at
		FROM api_tokens
		WHERE workspace_id = ?
		ORDER BY created_at DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Token{}
	for rows.Next() {
		var tok Token
		var scopesJSON string
		var lastUsed, revoked sql.NullString
		if err := rows.Scan(&tok.ID, &tok.WorkspaceID, &tok.Name, &scopesJSON, &lastUsed, &tok.CreatedAt, &revoked); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(scopesJSON), &tok.Scopes); err != nil || tok.Scopes == nil {
			tok.Scopes = []string{}
		}
		if lastUsed.Valid {
			v := lastUsed.String
			tok.LastUsedAt = &v
		}
		if revoked.Valid {
			v := revoked.String
			tok.RevokedAt = &v
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

func (s *Service) Revoke(ctx context.Context, workspaceID, id string) error {
	now := nowUTC()
	res, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens SET revoked_at = ?
		WHERE id = ? AND workspace_id = ? AND revoked_at IS NULL`,
		now, id, workspaceID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) Authenticate(ctx context.Context, rawToken string) (Token, error) {
	if s.pepper == "" || rawToken == "" || !strings.HasPrefix(rawToken, tokenPrefix) {
		return Token{}, ErrInvalidToken
	}
	want := []byte(hashToken(rawToken, s.pepper))

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, workspace_id, name, token_hash, scopes_json, last_used_at, created_at
		FROM api_tokens
		WHERE revoked_at IS NULL`)
	if err != nil {
		return Token{}, err
	}
	defer rows.Close()

	var matched *Token
	for rows.Next() {
		var tok Token
		var storedHash, scopesJSON string
		var lastUsed sql.NullString
		if err := rows.Scan(&tok.ID, &tok.WorkspaceID, &tok.Name, &storedHash, &scopesJSON, &lastUsed, &tok.CreatedAt); err != nil {
			return Token{}, err
		}
		if subtle.ConstantTimeCompare([]byte(storedHash), want) == 1 && matched == nil {
			if err := json.Unmarshal([]byte(scopesJSON), &tok.Scopes); err != nil || tok.Scopes == nil {
				tok.Scopes = []string{}
			}
			if lastUsed.Valid {
				v := lastUsed.String
				tok.LastUsedAt = &v
			}
			c := tok
			matched = &c
		}
	}
	if err := rows.Err(); err != nil {
		return Token{}, err
	}
	if err := rows.Close(); err != nil {
		return Token{}, err
	}
	if matched == nil {
		return Token{}, ErrInvalidToken
	}

	now := nowUTC()
	_, _ = s.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, now, matched.ID)
	matched.LastUsedAt = &now
	return *matched, nil
}
