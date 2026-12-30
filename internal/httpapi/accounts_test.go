package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"budget-agent/internal/accounts"
	"budget-agent/internal/db"
)

func newTestAccountHandler(t *testing.T) http.Handler {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := accounts.EnsureDefaultWorkspace(context.Background(), database); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	return New(Options{Logger: testLogger(), DB: database, AuthMode: "dev"})
}

func doAccountJSON(handler http.Handler, method, path string, payload any) *httptest.ResponseRecorder {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestAccountCreditLimitCRUD(t *testing.T) {
	handler := newTestAccountHandler(t)

	// Reject credit_limit_minor on non-credit account at creation.
	rec := doAccountJSON(handler, http.MethodPost, "/api/v1/accounts", map[string]any{
		"name":               "Cash",
		"type":               "wallet",
		"currency":           "IDR",
		"credit_limit_minor": 1000000,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wallet with credit limit status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Create wallet without limit.
	rec = doAccountJSON(handler, http.MethodPost, "/api/v1/accounts", map[string]any{
		"name":     "Cash",
		"type":     "wallet",
		"currency": "IDR",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create wallet status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var wallet accounts.Account
	if err := json.NewDecoder(rec.Body).Decode(&wallet); err != nil {
		t.Fatalf("decode wallet: %v", err)
	}

	// Reject setting credit_limit_minor on wallet via PATCH.
	rec = doAccountJSON(handler, http.MethodPatch, "/api/v1/accounts/"+wallet.ID, map[string]any{
		"credit_limit_minor": 500000,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("patch wallet limit status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Create credit account with negative opening balance and credit limit.
	rec = doAccountJSON(handler, http.MethodPost, "/api/v1/accounts", map[string]any{
		"name":                  "Visa",
		"type":                  "credit",
		"currency":              "IDR",
		"opening_balance_minor": -500000,
		"credit_limit_minor":    10000000,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create credit status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	var credit accounts.Account
	if err := json.NewDecoder(rec.Body).Decode(&credit); err != nil {
		t.Fatalf("decode credit: %v", err)
	}
	if credit.CreditLimitMinor == nil || *credit.CreditLimitMinor != 10000000 {
		t.Fatalf("credit_limit_minor = %v, want 10000000", credit.CreditLimitMinor)
	}

	// GET single and list include credit_limit_minor.
	rec = doAccountJSON(handler, http.MethodGet, "/api/v1/accounts/"+credit.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get credit status = %d, want 200", rec.Code)
	}
	var fetched accounts.Account
	_ = json.NewDecoder(rec.Body).Decode(&fetched)
	if fetched.CreditLimitMinor == nil || *fetched.CreditLimitMinor != 10000000 {
		t.Fatalf("fetched credit_limit_minor = %v, want 10000000", fetched.CreditLimitMinor)
	}

	rec = doAccountJSON(handler, http.MethodGet, "/api/v1/accounts", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list accounts status = %d, want 200", rec.Code)
	}
	var listResp struct {
		Accounts []accounts.Account `json:"accounts"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&listResp)
	found := false
	for _, a := range listResp.Accounts {
		if a.ID == credit.ID && a.CreditLimitMinor != nil && *a.CreditLimitMinor == 10000000 {
			found = true
		}
	}
	if !found {
		t.Fatalf("list accounts missing credit limit: %+v", listResp.Accounts)
	}

	// PATCH update credit limit.
	rec = doAccountJSON(handler, http.MethodPatch, "/api/v1/accounts/"+credit.ID, map[string]any{
		"credit_limit_minor": 15000000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch credit limit status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var updated accounts.Account
	_ = json.NewDecoder(rec.Body).Decode(&updated)
	if updated.CreditLimitMinor == nil || *updated.CreditLimitMinor != 15000000 {
		t.Fatalf("updated credit_limit_minor = %v, want 15000000", updated.CreditLimitMinor)
	}

	// PATCH reject negative credit limit.
	rec = doAccountJSON(handler, http.MethodPatch, "/api/v1/accounts/"+credit.ID, map[string]any{
		"credit_limit_minor": -100,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("negative limit status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// PATCH clear with null.
	rec = doAccountJSON(handler, http.MethodPatch, "/api/v1/accounts/"+credit.ID, map[string]any{
		"credit_limit_minor": nil,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear with null status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var cleared accounts.Account
	_ = json.NewDecoder(rec.Body).Decode(&cleared)
	if cleared.CreditLimitMinor != nil {
		t.Fatalf("expected nil after null clear, got %d", *cleared.CreditLimitMinor)
	}

	// Re-set then clear with 0.
	rec = doAccountJSON(handler, http.MethodPatch, "/api/v1/accounts/"+credit.ID, map[string]any{
		"credit_limit_minor": 5000000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-set limit status = %d, want 200", rec.Code)
	}
	rec = doAccountJSON(handler, http.MethodPatch, "/api/v1/accounts/"+credit.ID, map[string]any{
		"credit_limit_minor": 0,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear with 0 status = %d, want 200", rec.Code)
	}
	cleared = accounts.Account{}
	_ = json.NewDecoder(rec.Body).Decode(&cleared)
	if cleared.CreditLimitMinor != nil {
		t.Fatalf("expected nil after 0 clear, got %d", *cleared.CreditLimitMinor)
	}
}
