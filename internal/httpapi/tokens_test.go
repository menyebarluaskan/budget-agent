package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"budget-agent/internal/db"
	"budget-agent/internal/tokens"
)

func newTestTailnetHandler(t *testing.T) http.Handler {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(Options{
		Logger:      testLogger(),
		DB:          database,
		AuthMode:    "tailnet",
		TokenPepper: "test-pepper-123",
	})
}

func doAuthReq(h http.Handler, method, path string, headers map[string]string, payload any) *httptest.ResponseRecorder {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTokenAuthTailnet(t *testing.T) {
	h := newTestTailnetHandler(t)
	alice := map[string]string{"Tailscale-User-Login": "alice@example.com"}

	// Invalid Bearer token must fail with 401 even if Tailscale header is also sent.
	rec := doAuthReq(h, http.MethodGet, "/api/v1/accounts", map[string]string{
		"Authorization":        "Bearer totally-fake",
		"Tailscale-User-Login": "alice@example.com",
	}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("fake bearer status = %d, want 401: %s", rec.Code, rec.Body.String())
	}

	// Tailnet user creates a full-scope token.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/tokens", alice, map[string]any{
		"name":   "Full CLI",
		"scopes": []string{"read", "write", "mcp"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create full token status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var fullRes tokens.CreateResult
	if err := json.NewDecoder(rec.Body).Decode(&fullRes); err != nil {
		t.Fatalf("decode full token: %v", err)
	}
	fullAuth := map[string]string{"Authorization": "Bearer " + fullRes.Plaintext}

	// Full token can GET and POST accounts.
	if rec := doAuthReq(h, http.MethodGet, "/api/v1/accounts", fullAuth, nil); rec.Code != http.StatusOK {
		t.Fatalf("full GET accounts = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := doAuthReq(h, http.MethodPost, "/api/v1/accounts", fullAuth, map[string]any{
		"name":     "CLI Wallet",
		"type":     "wallet",
		"currency": "IDR",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("full POST accounts = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	// Bearer token cannot cross workspaces via X-Workspace-Id.
	if rec := doAuthReq(h, http.MethodGet, "/api/v1/accounts", map[string]string{
		"Authorization":  "Bearer " + fullRes.Plaintext,
		"X-Workspace-Id": "other-workspace",
	}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-workspace status = %d, want 403", rec.Code)
	}

	// Bearer token cannot create or revoke API tokens.
	if rec := doAuthReq(h, http.MethodPost, "/api/v1/tokens", fullAuth, map[string]any{"name": "Nested"}); rec.Code != http.StatusForbidden {
		t.Fatalf("bearer POST tokens = %d, want 403", rec.Code)
	}
	if rec := doAuthReq(h, http.MethodDelete, "/api/v1/tokens/"+fullRes.Token.ID, fullAuth, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bearer DELETE tokens = %d, want 403", rec.Code)
	}

	// Read-only token can GET, cannot POST accounts or POST /mcp.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/tokens", alice, map[string]any{
		"name":   "Read Only",
		"scopes": []string{"read"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create readonly token = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var roRes tokens.CreateResult
	_ = json.NewDecoder(rec.Body).Decode(&roRes)
	roAuth := map[string]string{"Authorization": "Bearer " + roRes.Plaintext}

	if rec := doAuthReq(h, http.MethodGet, "/api/v1/accounts", roAuth, nil); rec.Code != http.StatusOK {
		t.Fatalf("readonly GET accounts = %d, want 200", rec.Code)
	}
	if rec := doAuthReq(h, http.MethodPost, "/api/v1/accounts", roAuth, map[string]any{
		"name":     "Blocked",
		"type":     "wallet",
		"currency": "IDR",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("readonly POST accounts = %d, want 403", rec.Code)
	}
	if rec := doAuthReq(h, http.MethodPost, "/mcp", roAuth, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("readonly POST /mcp = %d, want 403", rec.Code)
	}

	// Revoked token immediately fails with 401.
	if rec := doAuthReq(h, http.MethodDelete, "/api/v1/tokens/"+fullRes.Token.ID, alice, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke token = %d, want 204: %s", rec.Code, rec.Body.String())
	}
	if rec := doAuthReq(h, http.MethodGet, "/api/v1/accounts", fullAuth, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token GET accounts = %d, want 401", rec.Code)
	}
}
