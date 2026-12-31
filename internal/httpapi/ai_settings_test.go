package httpapi

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"budget-agent/internal/ai"
	"budget-agent/internal/db"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestPerWorkspaceAISettingsAPI(t *testing.T) {
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		content := `{"account_name":"Wallet","amount_minor":-1500000,"description":"Coffee","tag_names":[],"confidence":0.95}`
		if len(req.Messages) > 0 {
			if s, ok := req.Messages[0].Content.(string); ok && strings.Contains(s, "receipt parser") {
				content = `{"merchant":"Cafe","total_minor":1500000,"tax_minor":0,"tag_names":[],"line_items":[]}`
			} else if len(req.Messages) > 1 {
				if parts, ok := req.Messages[0].Content.([]any); ok && len(parts) > 0 {
					content = `{"merchant":"Cafe","total_minor":1500000,"tax_minor":0,"tag_names":[],"line_items":[]}`
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": content}},
			},
		})
	}))
	defer mockAI.Close()

	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "budget.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	h := New(Options{
		Logger:               testLogger(),
		DB:                   database,
		AuthMode:             "tailnet",
		TokenPepper:          "ai-settings-test-pepper",
		DefaultCurrency:      "IDR",
		ReceiptsDir:          filepath.Join(dir, "receipts"),
		AdminTailscaleLogins: []string{"admin@example.com"},
	})

	ownerHeaders := map[string]string{"Tailscale-User-Login": "alice@example.com"}
	memberHeaders := map[string]string{"Tailscale-User-Login": "bob@example.com"}
	adminHeaders := map[string]string{"Tailscale-User-Login": "admin@example.com"}

	// Create Alice's personal workspace and invite Bob as a member.
	rec := doAuthReq(h, http.MethodGet, "/api/v1/me", ownerHeaders, nil)
	var aliceMe struct {
		WorkspaceID string `json:"workspace_id"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&aliceMe)

	rec = doAuthReq(h, http.MethodPost, "/api/v1/admin/workspaces/"+aliceMe.WorkspaceID+"/members", adminHeaders, map[string]any{
		"login": "bob@example.com",
		"role":  "member",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("add bob = %d: %s", rec.Code, rec.Body.String())
	}

	// Owner saves AI settings with API key.
	rec = doAuthReq(h, http.MethodPut, "/api/v1/settings/ai", ownerHeaders, map[string]any{
		"enabled":         true,
		"base_url":        mockAI.URL,
		"api_key":         "sk-super-secret",
		"model":           "gpt-4o-mini",
		"timeout_seconds": 15,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PUT /settings/ai = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-super-secret") {
		t.Fatal("API key leaked in PUT response")
	}
	var saved ai.WorkspaceSettings
	_ = json.NewDecoder(rec.Body).Decode(&saved)
	if saved.Source != "workspace" || !saved.Enabled || !saved.HasAPIKey {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}

	// Member can GET (never sees secret) but cannot PUT/DELETE/POST test.
	bobAliceWS := map[string]string{
		"Tailscale-User-Login": "bob@example.com",
		"X-Workspace-Id":       aliceMe.WorkspaceID,
	}
	rec = doAuthReq(h, http.MethodGet, "/api/v1/settings/ai", bobAliceWS, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member GET /settings/ai = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-super-secret") {
		t.Fatal("API key leaked in GET response")
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/settings/ai"},
		{http.MethodDelete, "/api/v1/settings/ai"},
		{http.MethodPost, "/api/v1/settings/ai/test"},
	} {
		rec = doAuthReq(h, tc.method, tc.path, bobAliceWS, map[string]any{})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("member %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Bearer token cannot mutate AI settings.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/tokens", ownerHeaders, map[string]any{
		"name":   "ci",
		"scopes": []string{"read", "write", "mcp"},
	})
	var createdTok struct {
		Plaintext string `json:"plaintext"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&createdTok)
	tokHeaders := map[string]string{"Authorization": "Bearer " + createdTok.Plaintext}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/settings/ai"},
		{http.MethodDelete, "/api/v1/settings/ai"},
		{http.MethodPost, "/api/v1/settings/ai/test"},
	} {
		rec = doAuthReq(h, tc.method, tc.path, tokHeaders, map[string]any{})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("token %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// Owner tests connection successfully.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/settings/ai/test", ownerHeaders, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("test connection = %d: %s", rec.Code, rec.Body.String())
	}
	var testRes ai.TestConnectionResult
	_ = json.NewDecoder(rec.Body).Decode(&testRes)
	if !testRes.OK {
		t.Fatalf("expected ok=true, got %+v", testRes)
	}

	// Alice's workspace parses transactions via its configured AI endpoint.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/ai/parse-transaction", ownerHeaders, map[string]any{
		"text": "coffee 15k",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("alice parse-transaction = %d: %s", rec.Code, rec.Body.String())
	}

	// Upload PNG receipt in Alice's workspace -> marked pending_ai even without Tesseract.
	pngReq := httptest.NewRequest(http.MethodPost, "/api/v1/receipts", bytes.NewReader(makeTestPNG(t)))
	pngReq.Header.Set("Tailscale-User-Login", "alice@example.com")
	pngRec := httptest.NewRecorder()
	h.ServeHTTP(pngRec, pngReq)
	if pngRec.Code != http.StatusCreated {
		t.Fatalf("upload receipt = %d: %s", pngRec.Code, pngRec.Body.String())
	}
	var uploaded struct {
		ReceiptID string `json:"receipt_id"`
		OCRStatus string `json:"ocr_status"`
	}
	_ = json.NewDecoder(pngRec.Body).Decode(&uploaded)
	if uploaded.OCRStatus != "pending_ai" {
		t.Fatalf("receipt ocr_status = %q, want pending_ai", uploaded.OCRStatus)
	}

	// Explicit consent process-ai succeeds using Alice's provider.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/receipts/"+uploaded.ReceiptID+"/process-ai", ownerHeaders, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("process-ai = %d: %s", rec.Code, rec.Body.String())
	}
	var proc struct {
		OCRStatus string `json:"ocr_status"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&proc)
	if proc.OCRStatus != "done" {
		t.Fatalf("process-ai status = %q, want done", proc.OCRStatus)
	}

	// Bob's own unconfigured workspace gets 503 on parse-transaction.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/ai/parse-transaction", memberHeaders, map[string]any{
		"text": "coffee 15k",
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("bob unconfigured parse-transaction = %d, want 503", rec.Code)
	}

	// Admin who is not a member of Alice's workspace cannot switch into it via X-Workspace-Id.
	adminAliceWS := map[string]string{
		"Tailscale-User-Login": "admin@example.com",
		"X-Workspace-Id":       aliceMe.WorkspaceID,
	}
	rec = doAuthReq(h, http.MethodDelete, "/api/v1/settings/ai", adminAliceWS, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member admin DELETE /settings/ai = %d, want 403", rec.Code)
	}

	// Once admin is a member (even non-owner) of Alice's workspace, admin can reset its AI settings.
	rec = doAuthReq(h, http.MethodPost, "/api/v1/admin/workspaces/"+aliceMe.WorkspaceID+"/members", adminHeaders, map[string]any{
		"login": "admin@example.com",
		"role":  "member",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("add admin as member = %d: %s", rec.Code, rec.Body.String())
	}
	rec = doAuthReq(h, http.MethodDelete, "/api/v1/settings/ai", adminAliceWS, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin DELETE /settings/ai = %d: %s", rec.Code, rec.Body.String())
	}
	var reset ai.WorkspaceSettings
	_ = json.NewDecoder(rec.Body).Decode(&reset)
	if reset.Source != "none" || reset.Enabled || reset.HasAPIKey {
		t.Fatalf("unexpected reset settings: %+v", reset)
	}
}
