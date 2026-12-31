package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"budget-agent/internal/db"
)

func openAITestDB(t *testing.T) (*SettingsService, func(string) string) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "ai_test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, ws := range []string{"ws-a", "ws-b"} {
		if _, err := database.Exec(`INSERT INTO workspaces (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)`, ws, ws, now, now); err != nil {
			t.Fatalf("insert workspace %s: %v", ws, err)
		}
	}
	readRawKey := func(wsID string) string {
		var enc string
		_ = database.QueryRow(`SELECT api_key_enc FROM workspace_ai_settings WHERE workspace_id = ?`, wsID).Scan(&enc)
		return enc
	}
	return NewSettingsService(database, "test-pepper-secret", nil, nil), readRawKey
}

func TestEncryptDecryptAPIKey(t *testing.T) {
	enc1, err := encryptAPIKey("pepper-1", "ws-a", "sk-secret-123")
	if err != nil {
		t.Fatalf("encrypt 1: %v", err)
	}
	enc2, err := encryptAPIKey("pepper-1", "ws-a", "sk-secret-123")
	if err != nil {
		t.Fatalf("encrypt 2: %v", err)
	}
	if enc1 == enc2 {
		t.Fatal("expected random nonce to produce distinct ciphertexts")
	}
	if strings.Contains(enc1, "sk-secret-123") {
		t.Fatal("ciphertext must not contain plaintext")
	}

	got, err := decryptAPIKey("pepper-1", "ws-a", enc1)
	if err != nil || got != "sk-secret-123" {
		t.Fatalf("decrypt = (%q, %v), want sk-secret-123", got, err)
	}
	if _, err := decryptAPIKey("pepper-1", "ws-b", enc1); err == nil {
		t.Fatal("expected AAD workspace mismatch to fail")
	}
	if _, err := decryptAPIKey("wrong-pepper", "ws-a", enc1); err == nil {
		t.Fatal("expected wrong pepper to fail")
	}
	if _, err := encryptAPIKey("", "ws-a", "sk-secret"); err == nil {
		t.Fatal("expected empty pepper to fail for non-empty key")
	}
	if empty, err := encryptAPIKey("", "ws-a", ""); err != nil || empty != "" {
		t.Fatalf("empty key without pepper = (%q, %v), want empty", empty, err)
	}
}

func TestSettingsServiceLifecycleAndFallback(t *testing.T) {
	ctx := context.Background()
	svc, readRawKey := openAITestDB(t)

	// Default: no configuration.
	st, err := svc.Get(ctx, "ws-a")
	if err != nil {
		t.Fatalf("get default: %v", err)
	}
	if st.Source != "none" || st.Enabled || st.HasAPIKey || st.ServerFallback {
		t.Fatalf("unexpected default settings: %+v", st)
	}

	// Attach a server fallback to a new service instance sharing the same DB.
	fallback := &OpenAIConfig{
		BaseURL:     "https://fallback.example/v1/",
		APIKey:      "sk-server-fallback",
		Model:       "fallback-model",
		VisionModel: "fallback-vision",
		Timeout:     45 * time.Second,
	}
	svcFallback := NewSettingsService(svc.db, "test-pepper-secret", fallback, nil)

	st, err = svcFallback.Get(ctx, "ws-a")
	if err != nil {
		t.Fatalf("get fallback: %v", err)
	}
	if st.Source != "server" || !st.Enabled || !st.HasAPIKey || !st.ServerFallback || st.BaseURL != "https://fallback.example/v1" {
		t.Fatalf("unexpected fallback settings: %+v", st)
	}

	// Validation error on enabled without base_url/model.
	if _, err := svcFallback.Update(ctx, "ws-a", UpdateSettingsInput{Enabled: true}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}

	// Save workspace override with API key -> stored encrypted.
	st, err = svcFallback.Update(ctx, "ws-a", UpdateSettingsInput{
		Enabled:        true,
		BaseURL:        "https://workspace.example/v1/",
		APIKey:         "sk-ws-secret",
		Model:          "ws-model",
		TimeoutSeconds: 60,
	})
	if err != nil {
		t.Fatalf("update ws-a: %v", err)
	}
	if st.Source != "workspace" || !st.Enabled || !st.HasAPIKey || st.BaseURL != "https://workspace.example/v1" || st.TimeoutSeconds != 60 {
		t.Fatalf("unexpected workspace settings: %+v", st)
	}
	rawEnc := readRawKey("ws-a")
	if rawEnc == "" || rawEnc == "sk-ws-secret" || strings.Contains(rawEnc, "sk-ws-secret") {
		t.Fatalf("expected encrypted api_key_enc, got %q", rawEnc)
	}

	// Updating without APIKey preserves the stored key.
	st, err = svcFallback.Update(ctx, "ws-a", UpdateSettingsInput{
		Enabled:        true,
		BaseURL:        "https://workspace.example/v1",
		Model:          "ws-model-2",
		TimeoutSeconds: 30,
	})
	if err != nil {
		t.Fatalf("update preserve key: %v", err)
	}
	if !st.HasAPIKey || readRawKey("ws-a") != rawEnc {
		t.Fatal("expected existing encrypted key to be preserved")
	}

	// Explicit workspace disable overrides server fallback.
	if _, err := svcFallback.Update(ctx, "ws-a", UpdateSettingsInput{
		Enabled:        false,
		BaseURL:        "https://workspace.example/v1",
		Model:          "ws-model-2",
		TimeoutSeconds: 30,
	}); err != nil {
		t.Fatalf("disable ws-a: %v", err)
	}
	if p, enabled, err := svcFallback.Resolve(ctx, "ws-a"); err != nil || enabled || p != nil {
		t.Fatalf("expected disabled ws-a to override fallback, got (%v, %v, %v)", p, enabled, err)
	}
	// ws-b still uses server fallback.
	if p, enabled, err := svcFallback.Resolve(ctx, "ws-b"); err != nil || !enabled || p == nil {
		t.Fatalf("expected ws-b to use server fallback, got (%v, %v, %v)", p, enabled, err)
	}

	// ClearAPIKey removes stored key.
	st, err = svcFallback.Update(ctx, "ws-a", UpdateSettingsInput{
		Enabled:        true,
		BaseURL:        "https://workspace.example/v1",
		ClearAPIKey:    true,
		Model:          "ws-model-2",
		TimeoutSeconds: 30,
	})
	if err != nil {
		t.Fatalf("clear key: %v", err)
	}
	if st.HasAPIKey || readRawKey("ws-a") != "" {
		t.Fatal("expected stored key to be cleared")
	}

	// Reset restores server fallback.
	st, err = svcFallback.Reset(ctx, "ws-a")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if st.Source != "server" || !st.Enabled {
		t.Fatalf("expected server fallback after reset, got %+v", st)
	}
}

func TestConnectionAndNoKeyLeakToDifferentBaseURL(t *testing.T) {
	ctx := context.Background()
	var seenAuth []string
	var failNext bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		if failNext {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "OK"}}},
		})
	}))
	defer srv.Close()

	var otherSeenAuth string
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherSeenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "OK"}}},
		})
	}))
	defer otherSrv.Close()

	svc, _ := openAITestDB(t)
	if _, err := svc.Update(ctx, "ws-a", UpdateSettingsInput{
		Enabled:        true,
		BaseURL:        srv.URL,
		APIKey:         "sk-stored-secret",
		Model:          "test-model",
		TimeoutSeconds: 10,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	// Same base URL reuses stored key.
	res, err := svc.TestConnection(ctx, "ws-a", TestConnectionInput{})
	if err != nil {
		t.Fatalf("test ok: %v", err)
	}
	if !res.OK || res.Model != "test-model" || res.LatencyMS < 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(seenAuth) != 1 || seenAuth[0] != "Bearer sk-stored-secret" {
		t.Fatalf("expected stored key header, got %v", seenAuth)
	}

	// Different base URL must NOT receive the stored key.
	res, err = svc.TestConnection(ctx, "ws-a", TestConnectionInput{BaseURL: otherSrv.URL, Model: "other"})
	if err != nil {
		t.Fatalf("test other url: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected ok on other server: %+v", res)
	}
	if otherSeenAuth != "" {
		t.Fatalf("SECURITY: stored key leaked to different base URL: %q", otherSeenAuth)
	}

	// Upstream 401 returns ok=false without panicking.
	failNext = true
	res, err = svc.TestConnection(ctx, "ws-a", TestConnectionInput{})
	if err != nil {
		t.Fatalf("test 401 err: %v", err)
	}
	if res.OK || !strings.Contains(res.Message, "401") {
		t.Fatalf("expected 401 failure, got %+v", res)
	}
}

func TestStripJSONFencesInParseTransaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "```json\n{\"account_name\":\"Wallet\",\"amount_minor\":-1500000,\"description\":\"coffee\",\"confidence\":0.95}\n```"}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "qwen2.5:7b"})
	d, err := p.ParseTransaction(context.Background(), ParseInput{Text: "coffee 15k"})
	if err != nil {
		t.Fatalf("parse fenced json: %v", err)
	}
	if d.AmountMinor != -1500000 || d.AccountName != "Wallet" {
		t.Fatalf("unexpected draft: %+v", d)
	}
}
