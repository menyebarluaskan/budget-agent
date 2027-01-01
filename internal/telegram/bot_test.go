package telegram

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"budget-agent/internal/accounts"
	"budget-agent/internal/ai"
	"budget-agent/internal/budgets"
	"budget-agent/internal/config"
	"budget-agent/internal/db"
)

func openTestBot(t *testing.T, cfg config.Config) *Bot {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	if cfg.DefaultCurrency == "" {
		cfg.DefaultCurrency = "IDR"
	}
	return newBotWithDB(cfg, nil, database, nil)
}

func TestIsAllowed(t *testing.T) {
	open := openTestBot(t, config.Config{})
	if !open.isAllowed(12345) {
		t.Error("expected empty allowlist to allow any user")
	}

	restricted := openTestBot(t, config.Config{TelegramAllowedUserIDs: []string{"45730196"}})
	if !restricted.isAllowed(45730196) {
		t.Error("expected allowlisted user to be allowed")
	}
	if restricted.isAllowed(99999999) {
		t.Error("expected non-allowlisted user to be denied")
	}
}

func TestResolveWorkspaceID(t *testing.T) {
	ctx := context.Background()

	// Fallback to "default" when no workspaces exist.
	bot := openTestBot(t, config.Config{})
	wsID, err := bot.resolveWorkspaceID(ctx)
	if err != nil {
		t.Fatalf("resolve default: %v", err)
	}
	if wsID != "default" {
		t.Errorf("got %q, want default", wsID)
	}

	// Auto-picks first non-default workspace when present.
	personalWS, err := accounts.EnsurePersonalWorkspace(ctx, bot.db, "user@example.com")
	if err != nil {
		t.Fatalf("ensure personal workspace: %v", err)
	}
	wsID, err = bot.resolveWorkspaceID(ctx)
	if err != nil {
		t.Fatalf("resolve auto personal: %v", err)
	}
	if wsID != personalWS {
		t.Errorf("got %q, want %q", wsID, personalWS)
	}

	// Tailscale login overrides auto-pick.
	loginBot := newBotWithDB(config.Config{TelegramTailscaleLogin: "other@example.com", DefaultCurrency: "IDR"}, nil, bot.db, nil)
	otherWS, err := loginBot.resolveWorkspaceID(ctx)
	if err != nil {
		t.Fatalf("resolve tailscale login: %v", err)
	}
	if otherWS == personalWS || otherWS == "default" || otherWS == "" {
		t.Errorf("unexpected workspace for tailscale login: %q", otherWS)
	}

	// Explicit workspace ID wins over everything.
	explicitBot := newBotWithDB(config.Config{
		TelegramWorkspaceID:    "ws-explicit",
		TelegramTailscaleLogin: "other@example.com",
		DefaultCurrency:        "IDR",
	}, nil, bot.db, nil)
	wsID, err = explicitBot.resolveWorkspaceID(ctx)
	if err != nil {
		t.Fatalf("resolve explicit: %v", err)
	}
	if wsID != "ws-explicit" {
		t.Errorf("got %q, want ws-explicit", wsID)
	}
}

func TestCreateTransactionAndFormatters(t *testing.T) {
	ctx := context.Background()
	bot := openTestBot(t, config.Config{DefaultCurrency: "IDR"})
	wsID, err := accounts.EnsurePersonalWorkspace(ctx, bot.db, "owner@example.com")
	if err != nil {
		t.Fatalf("ensure workspace: %v", err)
	}

	// Error when no accounts exist.
	_, err = bot.createTransaction(ctx, wsID, &ai.TransactionDraft{
		AmountMinor: -15000,
		Description: "coffee",
	})
	if err == nil {
		t.Fatal("expected error when workspace has no accounts")
	}

	// Create accounts (IDR stored in 2-decimal minor units: x100).
	wallet, err := bot.accountsSvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         wsID,
		Name:                "Wallet",
		Type:                "wallet",
		Currency:            "IDR",
		OpeningBalanceMinor: 10000000,
	})
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	savings, err := bot.accountsSvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         wsID,
		Name:                "Savings",
		Type:                "savings",
		Currency:            "IDR",
		OpeningBalanceMinor: 50000000,
	})
	if err != nil {
		t.Fatalf("create savings: %v", err)
	}
	// Ensure deterministic created_at order (accounts.List orders by second-precision created_at).
	if _, err := bot.db.ExecContext(ctx, `UPDATE accounts SET created_at = '2026-01-01T00:00:00Z' WHERE id = ?`, wallet.ID); err != nil {
		t.Fatalf("update wallet created_at: %v", err)
	}

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// Default account fallback + auto-created tag + source="telegram".
	tx1, err := bot.createTransaction(ctx, wsID, &ai.TransactionDraft{
		AmountMinor: -1500000,
		OccurredAt:  now.Format(time.RFC3339),
		Description: "coffee",
		TagNames:    []string{"food"},
	})
	if err != nil {
		t.Fatalf("create tx1: %v", err)
	}
	if tx1.AccountID != wallet.ID {
		t.Errorf("tx1.AccountID = %q, want %q", tx1.AccountID, wallet.ID)
	}
	if tx1.Source != "telegram" {
		t.Errorf("tx1.Source = %q, want telegram", tx1.Source)
	}
	if len(tx1.TagIDs) != 1 {
		t.Fatalf("expected 1 auto-created tag, got %d", len(tx1.TagIDs))
	}

	// Case-insensitive account match.
	tx2, err := bot.createTransaction(ctx, wsID, &ai.TransactionDraft{
		AccountName: "savings",
		AmountMinor: 5000000,
		OccurredAt:  now.Format(time.RFC3339),
		Description: "bonus",
	})
	if err != nil {
		t.Fatalf("create tx2: %v", err)
	}
	if tx2.AccountID != savings.ID {
		t.Errorf("tx2.AccountID = %q, want %q", tx2.AccountID, savings.ID)
	}

	// Existing tag is reused rather than duplicated.
	tagList, err := bot.tagsSvc.List(ctx, wsID)
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	if len(tagList) != 1 {
		t.Fatalf("expected 1 tag, got %d", len(tagList))
	}
	_, err = bot.createTransaction(ctx, wsID, &ai.TransactionDraft{
		AmountMinor: -2500000,
		OccurredAt:  now.Format(time.RFC3339),
		Description: "lunch",
		TagNames:    []string{"FOOD"},
	})
	if err != nil {
		t.Fatalf("create tx3: %v", err)
	}
	tagList, _ = bot.tagsSvc.List(ctx, wsID)
	if len(tagList) != 1 {
		t.Errorf("expected tag FOOD to reuse food, got %d tags", len(tagList))
	}

	// Create a budget matching the "food" tag.
	_, err = bot.budgetsSvc.Create(ctx, budgets.CreateInput{
		WorkspaceID: wsID,
		Name:        "Food",
		AmountMinor: 10000000,
		Period:      "monthly",
		StartDate:   "2026-12-01",
		TagIDs:      []string{tagList[0].ID},
	})
	if err != nil {
		t.Fatalf("create budget: %v", err)
	}

	// Create a credit account with a limit and verify /accounts displays limit & available credit.
	limit := int64(1000000000)
	if _, err := bot.accountsSvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         wsID,
		Name:                "Visa",
		Type:                "credit",
		Currency:            "IDR",
		OpeningBalanceMinor: -50000000,
		CreditLimitMinor:    &limit,
	}); err != nil {
		t.Fatalf("create credit account: %v", err)
	}

	// Verify formatAccounts reflects updated balances and credit limit/available.
	accOut, err := bot.formatAccounts(ctx, wsID)
	if err != nil {
		t.Fatalf("formatAccounts: %v", err)
	}
	if !strings.Contains(accOut, "IDR 60,000.00") {
		t.Errorf("expected Wallet balance IDR 60,000.00 in output:\n%s", accOut)
	}
	if !strings.Contains(accOut, "IDR 550,000.00") {
		t.Errorf("expected Savings balance IDR 550,000.00 in output:\n%s", accOut)
	}
	if !strings.Contains(accOut, "(limit IDR 10,000,000.00, avail IDR 9,500,000.00)") {
		t.Errorf("expected credit limit and available credit in output:\n%s", accOut)
	}

	// Verify formatBudgets computes SpentInPeriod (15000 + 25000 = 40000 = 40%).
	budOut, err := bot.formatBudgets(ctx, wsID, now)
	if err != nil {
		t.Fatalf("formatBudgets: %v", err)
	}
	if !strings.Contains(budOut, "IDR 40,000.00 / IDR 100,000.00 (40%)") {
		t.Errorf("unexpected budgets output:\n%s", budOut)
	}

	// Verify formatRecent includes transactions.
	recentOut, err := bot.formatRecent(ctx, wsID)
	if err != nil {
		t.Fatalf("formatRecent: %v", err)
	}
	if !strings.Contains(recentOut, "coffee") || !strings.Contains(recentOut, "lunch") {
		t.Errorf("unexpected recent output:\n%s", recentOut)
	}
}

func TestTelegramLinksAndWorkspaceSwitching(t *testing.T) {
	ctx := context.Background()
	bot := openTestBot(t, config.Config{DefaultCurrency: "IDR"})

	uid, personalWS, err := accounts.EnsurePersonalWorkspaceUser(ctx, bot.db, "owner@example.com")
	if err != nil {
		t.Fatalf("ensure user: %v", err)
	}
	household, err := bot.workspacesSvc.CreateWorkspace(ctx, uid, "Household")
	if err != nil {
		t.Fatalf("create household: %v", err)
	}

	// Before any links exist and with empty allowlist, everyone is allowed (dev fallback).
	if !bot.isAuthorized(ctx, 5555) {
		t.Fatal("expected unlinked user allowed in open dev mode")
	}

	// Link Telegram ID 7777 to owner@example.com.
	if _, err := bot.workspacesSvc.UpsertTelegramLink(ctx, 7777, uid, personalWS, "Owner"); err != nil {
		t.Fatalf("upsert link: %v", err)
	}

	// Once DB links exist, linked ID is authorized and unlinked ID is denied.
	if !bot.isAuthorized(ctx, 7777) {
		t.Fatal("expected linked user 7777 authorized")
	}
	if bot.isAuthorized(ctx, 5555) {
		t.Fatal("expected unlinked user 5555 denied once links exist")
	}

	// Initial workspace resolves to Personal.
	wsID, wsName, err := bot.resolveWorkspaceForUser(ctx, 7777)
	if err != nil || wsID != personalWS || wsName != "Personal" {
		t.Fatalf("initial resolve = (%q, %q, %v), want (%q, Personal, nil)", wsID, wsName, err, personalWS)
	}

	// Switch workspace by case-insensitive name.
	switched, err := bot.switchWorkspace(ctx, 7777, "household")
	if err != nil || switched != "Household" {
		t.Fatalf("switchWorkspace = (%q, %v), want (Household, nil)", switched, err)
	}
	wsID, wsName, err = bot.resolveWorkspaceForUser(ctx, 7777)
	if err != nil || wsID != household.ID || wsName != "Household" {
		t.Fatalf("after switch resolve = (%q, %q, %v), want (%q, Household, nil)", wsID, wsName, err, household.ID)
	}

	// Reject switching to unknown workspace.
	if _, err := bot.switchWorkspace(ctx, 7777, "DoesNotExist"); err == nil {
		t.Fatal("expected error switching to unknown workspace")
	}

	// List output marks Household as active.
	out, err := bot.formatWorkspacesForUser(ctx, 7777)
	if err != nil {
		t.Fatalf("formatWorkspacesForUser: %v", err)
	}
	if !strings.Contains(out, "✅ Household") || !strings.Contains(out, "Personal") {
		t.Fatalf("unexpected workspace list output:\n%s", out)
	}
}

func TestResolveAIPerWorkspace(t *testing.T) {
	ctx := context.Background()
	bot := openTestBot(t, config.Config{DefaultCurrency: "IDR", TokenPepper: "tg-ai-test-pepper"})

	uid, wsA, err := accounts.EnsurePersonalWorkspaceUser(ctx, bot.db, "owner@example.com")
	if err != nil {
		t.Fatalf("ensure user: %v", err)
	}
	wsB, err := bot.workspacesSvc.CreateWorkspace(ctx, uid, "NoAI")
	if err != nil {
		t.Fatalf("create wsB: %v", err)
	}

	if _, err := bot.aiSettings.Update(ctx, wsA, ai.UpdateSettingsInput{
		Enabled:        true,
		BaseURL:        "http://127.0.0.1:11434/v1",
		APIKey:         "sk-ws-a",
		Model:          "qwen2.5:7b",
		TimeoutSeconds: 30,
	}); err != nil {
		t.Fatalf("update wsA ai settings: %v", err)
	}

	prov, enabled, err := bot.resolveAI(ctx, wsA)
	if err != nil || !enabled || prov == nil {
		t.Fatalf("resolveAI(wsA) = (%v, %v, %v), want enabled provider", prov, enabled, err)
	}
	prov, enabled, err = bot.resolveAI(ctx, wsB.ID)
	if err != nil || enabled || prov != nil {
		t.Fatalf("resolveAI(wsB) = (%v, %v, %v), want disabled", prov, enabled, err)
	}
}

func TestCreateTransfer(t *testing.T) {
	ctx := context.Background()
	bot := openTestBot(t, config.Config{DefaultCurrency: "IDR"})
	wsID, err := accounts.EnsurePersonalWorkspace(ctx, bot.db, "owner@example.com")
	if err != nil {
		t.Fatalf("ensure workspace: %v", err)
	}

	wallet, err := bot.accountsSvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         wsID,
		Name:                "Wallet",
		Type:                "wallet",
		Currency:            "IDR",
		OpeningBalanceMinor: 100000000,
	})
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	limit := int64(500000000)
	card, err := bot.accountsSvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         wsID,
		Name:                "Credit Card",
		Type:                "credit",
		Currency:            "IDR",
		OpeningBalanceMinor: -50000000,
		CreditLimitMinor:    &limit,
	})
	if err != nil {
		t.Fatalf("create card: %v", err)
	}
	if _, err := bot.accountsSvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         wsID,
		Name:                "USD Wallet",
		Type:                "wallet",
		Currency:            "USD",
		OpeningBalanceMinor: 10000,
	}); err != nil {
		t.Fatalf("create usd wallet: %v", err)
	}

	tr, err := bot.createTransfer(ctx, wsID, &TransferDraft{
		FromAccountName: "wallet",
		ToAccountName:   "credit card",
		AmountMinor:     25000000,
		OccurredAt:      "2027-01-01T10:00:00Z",
		Description:     "Pay card",
	})
	if err != nil {
		t.Fatalf("createTransfer: %v", err)
	}
	if tr.TransferID == "" || tr.From.Source != "telegram" || tr.To.Source != "telegram" {
		t.Fatalf("unexpected transfer: %+v", tr)
	}
	if tr.From.AmountMinor != -25000000 || tr.To.AmountMinor != 25000000 {
		t.Fatalf("unexpected leg amounts: %d, %d", tr.From.AmountMinor, tr.To.AmountMinor)
	}

	wAfter, _ := bot.accountsSvc.Get(ctx, wsID, wallet.ID)
	cAfter, _ := bot.accountsSvc.Get(ctx, wsID, card.ID)
	if wAfter.BalanceMinor != 75000000 || cAfter.BalanceMinor != -25000000 {
		t.Fatalf("balances after transfer = (%d, %d), want (75000000, -25000000)", wAfter.BalanceMinor, cAfter.BalanceMinor)
	}

	// Missing account, same account, and currency mismatch must fail.
	for _, draft := range []*TransferDraft{
		{FromAccountName: "Missing", ToAccountName: "Wallet", AmountMinor: 10000},
		{FromAccountName: "Wallet", ToAccountName: "Missing", AmountMinor: 10000},
		{FromAccountName: "Wallet", ToAccountName: "Wallet", AmountMinor: 10000},
		{FromAccountName: "Wallet", ToAccountName: "USD Wallet", AmountMinor: 10000},
	} {
		if _, err := bot.createTransfer(ctx, wsID, draft); err == nil {
			t.Errorf("expected error for transfer draft %+v", draft)
		}
	}
}
