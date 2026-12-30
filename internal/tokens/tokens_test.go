package tokens

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"budget-agent/internal/accounts"
	"budget-agent/internal/db"
)

func openTestDB(t *testing.T) *Service {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := accounts.EnsureDefaultWorkspace(context.Background(), database); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	return NewService(database, "test-pepper-secret")
}

func TestTokenLifecycle(t *testing.T) {
	ctx := context.Background()
	svc := openTestDB(t)

	// Validation: empty name and invalid scope.
	if _, err := svc.Create(ctx, "default", "  ", nil); err == nil {
		t.Fatal("expected error for empty name")
	}
	if _, err := svc.Create(ctx, "default", "Bad", []string{"admin"}); err == nil {
		t.Fatal("expected error for invalid scope")
	}

	// Create with default scopes.
	res, err := svc.Create(ctx, "default", "MCP Client", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(res.Plaintext, "ba_") {
		t.Fatalf("plaintext missing prefix: %q", res.Plaintext)
	}
	if !res.Token.HasScope("read") || !res.Token.HasScope("write") || !res.Token.HasScope("mcp") {
		t.Fatalf("expected default scopes, got %v", res.Token.Scopes)
	}

	// Authenticate valid token and verify last_used_at is populated.
	authed, err := svc.Authenticate(ctx, res.Plaintext)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if authed.ID != res.Token.ID || authed.WorkspaceID != "default" {
		t.Fatalf("unexpected authed token: %+v", authed)
	}
	if authed.LastUsedAt == nil || *authed.LastUsedAt == "" {
		t.Fatal("expected last_used_at to be updated")
	}

	// Reject invalid token and wrong pepper.
	if _, err := svc.Authenticate(ctx, "ba_wrong"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("wrong token err = %v, want ErrInvalidToken", err)
	}
	wrongPepper := NewService(svc.db, "other-pepper")
	if _, err := wrongPepper.Authenticate(ctx, res.Plaintext); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("wrong pepper err = %v, want ErrInvalidToken", err)
	}

	// List includes created token.
	list, err := svc.List(ctx, "default")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 || list[0].ID != res.Token.ID {
		t.Fatalf("unexpected list: %+v", list)
	}

	// Revoke and verify subsequent auth fails and double-revoke returns ErrNotFound.
	if err := svc.Revoke(ctx, "default", res.Token.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err := svc.Revoke(ctx, "default", res.Token.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double revoke err = %v, want ErrNotFound", err)
	}
	if _, err := svc.Authenticate(ctx, res.Plaintext); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("revoked token err = %v, want ErrInvalidToken", err)
	}
}
