package httpapi

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"budget-agent/internal/db"
	"budget-agent/internal/workspaces"
)

func newTestAdminHandler(t *testing.T) http.Handler {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(Options{
		Logger:               testLogger(),
		DB:                   database,
		AuthMode:             "tailnet",
		TokenPepper:          "admin-test-pepper",
		AdminTailscaleLogins: []string{"admin@example.com"},
	})
}

func TestAdminAndWorkspaceManagement(t *testing.T) {
	h := newTestAdminHandler(t)
	admin := map[string]string{"Tailscale-User-Login": "admin@example.com"}
	member := map[string]string{"Tailscale-User-Login": "member@example.com"}

	// /api/v1/me reports is_admin accurately.
	rec := doAuthReq(h, http.MethodGet, "/api/v1/me", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin /me = %d, want 200", rec.Code)
	}
	var adminMe struct {
		UserID      string `json:"user_id"`
		Login       string `json:"login"`
		WorkspaceID string `json:"workspace_id"`
		IsAdmin     bool   `json:"is_admin"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&adminMe)
	if !adminMe.IsAdmin || adminMe.Login != "admin@example.com" {
		t.Fatalf("unexpected admin /me: %+v", adminMe)
	}

	rec = doAuthReq(h, http.MethodGet, "/api/v1/me", member, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member /me = %d, want 200", rec.Code)
	}
	var memberMe struct {
		IsAdmin bool `json:"is_admin"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&memberMe)
	if memberMe.IsAdmin {
		t.Fatal("expected member is_admin=false")
	}

	// Non-admin rejected from all /api/v1/admin/* endpoints.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/admin/workspaces"},
		{http.MethodGet, "/api/v1/admin/telegram-links"},
		{http.MethodPut, "/api/v1/admin/telegram-links"},
		{http.MethodDelete, "/api/v1/admin/telegram-links/123"},
		{http.MethodPost, "/api/v1/admin/workspaces/" + adminMe.WorkspaceID + "/members"},
	} {
		rec := doAuthReq(h, tc.method, tc.path, member, map[string]any{})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Cannot delete user's only workspace.
	if rec := doAuthReq(h, http.MethodDelete, "/api/v1/workspaces/"+adminMe.WorkspaceID, admin, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("delete only workspace = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Create a new workspace ("Household").
	rec = doAuthReq(h, http.MethodPost, "/api/v1/workspaces", admin, map[string]any{"name": "Household"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create workspace = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var household workspaces.Workspace
	_ = json.NewDecoder(rec.Body).Decode(&household)
	if household.Name != "Household" || household.Role != "owner" {
		t.Fatalf("unexpected household workspace: %+v", household)
	}

	// Admin lists all workspaces and adds member@example.com to Household.
	rec = doAuthReq(h, http.MethodGet, "/api/v1/admin/workspaces", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list workspaces = %d, want 200", rec.Code)
	}
	rec = doAuthReq(h, http.MethodPost, "/api/v1/admin/workspaces/"+household.ID+"/members", admin, map[string]any{
		"login": "member@example.com",
		"role":  "member",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin add member = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	// Member can now list members of Household.
	rec = doAuthReq(h, http.MethodGet, "/api/v1/workspaces/"+household.ID+"/members", member, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member list members = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// Admin upserts Telegram link for member, verifies workspaces populated, switches active workspace, then deletes link.
	rec = doAuthReq(h, http.MethodPut, "/api/v1/admin/telegram-links", admin, map[string]any{
		"telegram_user_id": 11223344,
		"tailscale_login":  "member@example.com",
		"label":            "Member Phone",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert telegram link = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var link workspaces.TelegramLink
	_ = json.NewDecoder(rec.Body).Decode(&link)
	if link.TelegramUserID != 11223344 || len(link.Workspaces) < 2 {
		t.Fatalf("unexpected link: %+v", link)
	}

	rec = doAuthReq(h, http.MethodPut, "/api/v1/admin/telegram-links", admin, map[string]any{
		"telegram_user_id":    11223344,
		"tailscale_login":     "member@example.com",
		"active_workspace_id": household.ID,
		"label":               "Member Phone",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update telegram link active ws = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	_ = json.NewDecoder(rec.Body).Decode(&link)
	if link.ActiveWorkspaceID != household.ID {
		t.Fatalf("active_workspace_id = %q, want %q", link.ActiveWorkspaceID, household.ID)
	}

	rec = doAuthReq(h, http.MethodGet, "/api/v1/admin/telegram-links", admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list telegram links = %d, want 200", rec.Code)
	}
	if rec := doAuthReq(h, http.MethodDelete, "/api/v1/admin/telegram-links/11223344", admin, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete telegram link = %d, want 204", rec.Code)
	}

	// Admin can delete the second workspace.
	if rec := doAuthReq(h, http.MethodDelete, "/api/v1/workspaces/"+household.ID, admin, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete household workspace = %d, want 204: %s", rec.Code, rec.Body.String())
	}
}
