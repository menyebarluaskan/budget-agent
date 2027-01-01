package telegram

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/google/uuid"

	"budget-agent/internal/accounts"
	"budget-agent/internal/ai"
	"budget-agent/internal/audit"
	"budget-agent/internal/budgets"
	"budget-agent/internal/config"
	"budget-agent/internal/ocr"
	"budget-agent/internal/tags"
	"budget-agent/internal/transactions"
	"budget-agent/internal/workspaces"
)

const maxReceiptBytes = 10 * 1024 * 1024

type pendingDraft struct {
	Draft       ai.TransactionDraft
	Transfer    *TransferDraft
	WorkspaceID string
	Currency    string
}

type Bot struct {
	api                 *tgbotapi.BotAPI
	allowedIDs          map[int64]bool
	aiEnabled           bool
	aiProvider          ai.Provider
	aiSettings          *ai.SettingsService
	db                  *sql.DB
	accountsSvc         *accounts.Service
	tagsSvc             *tags.Service
	txSvc               *transactions.Service
	budgetsSvc          *budgets.Service
	workspacesSvc       *workspaces.Service
	receiptsDir         string
	defaultCurrency     string
	explicitWorkspaceID string
	tailscaleLogin      string

	mu     sync.Mutex
	drafts map[int64]*pendingDraft
}

func NewBot(cfg config.Config, aiProvider ai.Provider, db *sql.DB) (*Bot, error) {
	if cfg.TelegramBotToken == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}

	api, err := tgbotapi.NewBotAPI(cfg.TelegramBotToken)
	if err != nil {
		return nil, fmt.Errorf("create telegram bot: %w", err)
	}

	api.Debug = cfg.LogLevel == slog.LevelDebug
	return newBotWithDB(cfg, aiProvider, db, api), nil
}

func newBotWithDB(cfg config.Config, aiProvider ai.Provider, db *sql.DB, api *tgbotapi.BotAPI) *Bot {
	allowed := make(map[int64]bool)
	for _, idStr := range cfg.TelegramAllowedUserIDs {
		var id int64
		if _, err := fmt.Sscanf(strings.TrimSpace(idStr), "%d", &id); err == nil && id != 0 {
			allowed[id] = true
		}
	}

	defaultCurrency := cfg.DefaultCurrency
	if defaultCurrency == "" {
		defaultCurrency = "IDR"
	}

	var fallback *ai.OpenAIConfig
	if cfg.AIEnabled && cfg.AIBaseURL != "" && cfg.AIModel != "" {
		fallback = &ai.OpenAIConfig{
			BaseURL:     cfg.AIBaseURL,
			APIKey:      cfg.AIAPIKey,
			Model:       cfg.AIModel,
			VisionModel: cfg.AIVisionModel,
			Timeout:     cfg.AITimeout,
		}
	}
	var aiSettings *ai.SettingsService
	if db != nil {
		aiSettings = ai.NewSettingsService(db, cfg.TokenPepper, fallback, aiProvider)
	}

	return &Bot{
		api:                 api,
		allowedIDs:          allowed,
		aiEnabled:           cfg.AIEnabled,
		aiProvider:          aiProvider,
		aiSettings:          aiSettings,
		db:                  db,
		accountsSvc:         accounts.NewService(db),
		tagsSvc:             tags.NewService(db),
		txSvc:               transactions.NewService(db),
		budgetsSvc:          budgets.NewService(db),
		workspacesSvc:       workspaces.NewService(db),
		receiptsDir:         cfg.ReceiptsDir,
		defaultCurrency:     defaultCurrency,
		explicitWorkspaceID: cfg.TelegramWorkspaceID,
		tailscaleLogin:      cfg.TelegramTailscaleLogin,
		drafts:              make(map[int64]*pendingDraft),
	}
}

func (b *Bot) Start(ctx context.Context) error {
	slog.Info("Telegram bot started", "username", b.api.Self.UserName)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 30

	updates := b.api.GetUpdatesChan(u)

	for {
		select {
		case <-ctx.Done():
			slog.Info("Telegram bot stopping")
			return ctx.Err()
		case update, ok := <-updates:
			if !ok {
				return fmt.Errorf("updates channel closed")
			}
			if update.CallbackQuery != nil {
				if update.CallbackQuery.From == nil || !b.isAuthorized(ctx, update.CallbackQuery.From.ID) {
					if update.CallbackQuery.From != nil {
						slog.Warn("Unauthorized Telegram callback", "user_id", update.CallbackQuery.From.ID, "username", update.CallbackQuery.From.UserName)
					}
					b.answerCallback(update.CallbackQuery.ID, "Not authorized.")
					continue
				}
				go b.HandleCallback(ctx, update.CallbackQuery)
				continue
			}
			if update.Message == nil {
				continue
			}
			if update.Message.From == nil || !b.isAuthorized(ctx, update.Message.From.ID) {
				if update.Message.From != nil {
					slog.Warn("Unauthorized Telegram user", "user_id", update.Message.From.ID, "username", update.Message.From.UserName)
				}
				b.sendMessage(update.Message.Chat.ID, "❌ You are not authorized to use this bot.")
				continue
			}
			go b.handleMessage(ctx, update.Message)
		}
	}
}

func (b *Bot) isAllowed(userID int64) bool {
	if len(b.allowedIDs) == 0 {
		return true // No allowlist configured = allow all (dev mode)
	}
	return b.allowedIDs[userID]
}

func (b *Bot) isAuthorized(ctx context.Context, telegramUserID int64) bool {
	if b.workspacesSvc != nil {
		if _, err := b.workspacesSvc.GetTelegramLink(ctx, telegramUserID); err == nil {
			return true
		}
	}
	if b.allowedIDs[telegramUserID] {
		return true
	}
	if len(b.allowedIDs) == 0 {
		if b.workspacesSvc != nil {
			if has, err := b.workspacesSvc.HasAnyTelegramLinks(ctx); err == nil && has {
				return false
			}
		}
		return true
	}
	return false
}

func (b *Bot) resolveWorkspaceForUser(ctx context.Context, telegramUserID int64) (string, string, error) {
	if b.workspacesSvc != nil && telegramUserID != 0 {
		link, err := b.workspacesSvc.GetTelegramLink(ctx, telegramUserID)
		if err == nil {
			if link.ActiveWorkspaceID != "" {
				if ok, merr := b.workspacesSvc.HasMembership(ctx, link.UserID, link.ActiveWorkspaceID); merr == nil && ok {
					return link.ActiveWorkspaceID, link.ActiveWorkspaceName, nil
				}
			}
			if len(link.Workspaces) > 0 {
				first := link.Workspaces[0]
				_ = b.workspacesSvc.SetTelegramActiveWorkspace(ctx, telegramUserID, first.ID)
				return first.ID, first.Name, nil
			}
		}
	}
	wsID, err := b.resolveWorkspaceID(ctx)
	if err != nil {
		return "", "", err
	}
	name := ""
	if b.workspacesSvc != nil {
		name, _ = b.workspacesSvc.WorkspaceName(ctx, wsID)
	}
	return wsID, name, nil
}

func (b *Bot) resolveWorkspaceID(ctx context.Context) (string, error) {
	if b.explicitWorkspaceID != "" {
		return b.explicitWorkspaceID, nil
	}
	if b.tailscaleLogin != "" {
		wsID, err := accounts.EnsurePersonalWorkspace(ctx, b.db, b.tailscaleLogin)
		if err != nil {
			return "", err
		}
		if wsID != "" {
			return wsID, nil
		}
	}
	if b.db != nil {
		var wsID string
		err := b.db.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE id <> 'default' ORDER BY created_at ASC LIMIT 1`).Scan(&wsID)
		if err == nil && wsID != "" {
			return wsID, nil
		}
		if err != nil && err != sql.ErrNoRows {
			return "", err
		}
	}
	return "default", nil
}

func (b *Bot) handleMessage(ctx context.Context, msg *tgbotapi.Message) {
	if msg.Text != "" {
		b.handleText(ctx, msg)
	}
	if len(msg.Photo) > 0 {
		b.handlePhoto(ctx, msg)
	}
	if msg.Document != nil {
		b.handleDocument(ctx, msg)
	}
}

func (b *Bot) resolveAI(ctx context.Context, workspaceID string) (ai.Provider, bool, error) {
	if b.aiSettings != nil {
		return b.aiSettings.Resolve(ctx, workspaceID)
	}
	if b.aiEnabled && b.aiProvider != nil {
		return b.aiProvider, true, nil
	}
	return nil, false, nil
}

func (b *Bot) handleText(ctx context.Context, msg *tgbotapi.Message) {
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return
	}

	// Commands
	if strings.HasPrefix(text, "/") {
		b.handleCommand(ctx, msg, text)
		return
	}

	// Pending draft text confirmations (yes/no).
	if pending := b.getDraft(msg.From.ID); pending != nil {
		switch strings.ToLower(text) {
		case "yes", "y", "confirm":
			if pending.Transfer != nil {
				tr, err := b.createTransfer(ctx, pending.WorkspaceID, pending.Transfer)
				if err != nil {
					b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to save transfer: %v", err))
					return
				}
				b.clearDraft(msg.From.ID)
				b.sendMessage(msg.Chat.ID, fmt.Sprintf("✅ Transfer saved! (ID: %s)", tr.TransferID))
				return
			}
			tx, err := b.createTransaction(ctx, pending.WorkspaceID, &pending.Draft)
			if err != nil {
				b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to save transaction: %v", err))
				return
			}
			b.clearDraft(msg.From.ID)
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("✅ Transaction saved! (ID: %s)", tx.ID))
			return
		case "no", "n", "cancel":
			b.clearDraft(msg.From.ID)
			b.sendMessage(msg.Chat.ID, "❌ Cancelled.")
			return
		}
	}

	// Explicit transfer intent without slash command (e.g. "transfer 500k from Wallet to Savings").
	if IsTransferIntent(text) {
		parts := strings.SplitN(text, " ", 2)
		rest := ""
		if len(parts) == 2 {
			rest = strings.TrimSpace(parts[1])
		}
		b.parseTransferAndConfirm(ctx, msg, rest)
		return
	}

	// Natural language parsing when AI is enabled for the user's active workspace,
	// otherwise deterministic manual parser.
	wsID, wsName, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
	if err == nil {
		if provider, aiEnabled, aerr := b.resolveAI(ctx, wsID); aerr == nil && aiEnabled && provider != nil {
			b.parseAndConfirmTransaction(ctx, msg, text, wsID, wsName, provider)
			return
		}
	}
	b.parseManualAndConfirm(ctx, msg, text)
}

func normalizeCommand(text string) (string, string) {
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return "", ""
	}
	cmd := parts[0]
	if idx := strings.Index(cmd, "@"); idx != -1 {
		cmd = cmd[:idx]
	}
	cmd = strings.ToLower(cmd)
	args := strings.TrimSpace(strings.TrimPrefix(text, parts[0]))
	return cmd, args
}

func (b *Bot) handleCommand(ctx context.Context, msg *tgbotapi.Message, text string) {
	cmd, args := normalizeCommand(text)
	switch cmd {
	case "/start", "/help":
		b.sendHelp(msg.Chat.ID)
	case "/add":
		if args == "" {
			b.sendMessage(msg.Chat.ID, "Usage: /add coffee 15k @Wallet #food")
			return
		}
		b.parseManualAndConfirm(ctx, msg, args)
	case "/transfer", "/tf":
		if args == "" {
			b.sendMessage(msg.Chat.ID, "Usage: /transfer 500k from Wallet to Savings\nExamples:\n• /tf 1.5jt dari Bank BCA ke Credit Card\n• /tf @Wallet -> @Savings 250k")
			return
		}
		b.parseTransferAndConfirm(ctx, msg, args)
	case "/accounts":
		wsID, _, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
			return
		}
		out, err := b.formatAccounts(ctx, wsID)
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to fetch accounts: %v", err))
			return
		}
		b.sendMarkdown(msg.Chat.ID, out)
	case "/budgets":
		wsID, _, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
			return
		}
		out, err := b.formatBudgets(ctx, wsID, time.Now().UTC())
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to fetch budgets: %v", err))
			return
		}
		b.sendMarkdown(msg.Chat.ID, out)
	case "/recent":
		wsID, _, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
			return
		}
		out, err := b.formatRecent(ctx, wsID)
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to fetch recent transactions: %v", err))
			return
		}
		b.sendMarkdown(msg.Chat.ID, out)
	case "/workspace", "/ws":
		b.handleWorkspaceCommand(ctx, msg, args)
	case "/ai":
		b.handleAIReceiptCommand(ctx, msg, args)
	default:
		b.sendMessage(msg.Chat.ID, "Unknown command. Use /help for available commands.")
	}
}

func (b *Bot) handleWorkspaceCommand(ctx context.Context, msg *tgbotapi.Message, args string) {
	target := strings.TrimSpace(args)
	if target == "" {
		out, err := b.formatWorkspacesForUser(ctx, msg.From.ID)
		if err != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to list workspaces: %v", err))
			return
		}
		b.sendMarkdown(msg.Chat.ID, out)
		return
	}
	name, err := b.switchWorkspace(ctx, msg.From.ID, target)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ %v", err))
		return
	}
	b.clearDraft(msg.From.ID)
	b.sendMarkdown(msg.Chat.ID, fmt.Sprintf("✅ Switched active workspace to *%s*.", escapeMarkdown(name)))
}

func (b *Bot) formatWorkspacesForUser(ctx context.Context, telegramUserID int64) (string, error) {
	link, err := b.workspacesSvc.GetTelegramLink(ctx, telegramUserID)
	if err != nil {
		_, wsName, rerr := b.resolveWorkspaceForUser(ctx, telegramUserID)
		if rerr != nil {
			return "", rerr
		}
		if wsName == "" {
			wsName = "default"
		}
		return fmt.Sprintf("🗂 *Active workspace:* %s\n\nAsk an admin to link your Telegram ID (`%d`) in Settings to switch between workspaces.",
			escapeMarkdown(wsName), telegramUserID), nil
	}
	if len(link.Workspaces) == 0 {
		return "No workspaces found for your account.", nil
	}
	var lines []string
	for _, w := range link.Workspaces {
		marker := "•"
		if w.ID == link.ActiveWorkspaceID {
			marker = "✅"
		}
		lines = append(lines, fmt.Sprintf("%s %s (%s)", marker, escapeMarkdown(w.Name), escapeMarkdown(w.Role)))
	}
	return "🗂 *Workspaces*\n" + strings.Join(lines, "\n") + "\n\nSend `/workspace <name>` to switch.", nil
}

func (b *Bot) switchWorkspace(ctx context.Context, telegramUserID int64, targetName string) (string, error) {
	link, err := b.workspacesSvc.GetTelegramLink(ctx, telegramUserID)
	if err != nil {
		return "", fmt.Errorf("your Telegram ID (%d) is not linked to a Tailscale user yet — ask an admin to map it in Settings", telegramUserID)
	}
	for _, w := range link.Workspaces {
		if strings.EqualFold(w.Name, targetName) {
			if err := b.workspacesSvc.SetTelegramActiveWorkspace(ctx, telegramUserID, w.ID); err != nil {
				return "", err
			}
			return w.Name, nil
		}
	}
	return "", fmt.Errorf("workspace not found: %s (send /workspace to see your workspaces)", targetName)
}

func (b *Bot) sendHelp(chatID int64) {
	text := `🤖 *Budget Agent Commands*

*Quick Entry (works without AI):*
Just send a message or use /add:
• ` + "`coffee 15k`" + `
• ` + "`-25000 groceries @Wallet #food #daily`" + `
• ` + "`+5jt salary @Savings #income`" + `
• ` + "`salary 5000000 to Savings`" + `
• ` + "`makan 25.5rb yesterday`" + `
• ` + "`coffee 15k date:2026-12-01`" + `

*Commands:*
/add <text> — Parse and confirm a transaction
/transfer <text> (or /tf) — Move money between accounts
/accounts — List accounts with balances
/budgets — Show active budgets
/recent — Show the last 5 transactions
/workspace [name] — List or switch your active workspace
/ai <receipt\_id> — Parse an uploaded receipt with AI
/help — Show this help

*Transfer examples:*
• ` + "`/transfer 500k from Wallet to Savings`" + `
• ` + "`/tf 1.5jt dari Bank BCA ke Credit Card bayar tagihan`" + `
• ` + "`transfer @Wallet -> @Savings 250k`" + `

*Receipts:*
Send a photo of a receipt — I'll store it and run local OCR if available.

*Tips:*
• Use ` + "`-`" + ` for expenses, ` + "`+`" + ` for income (default is expense unless an income word like ` + "`salary`" + `/` + "`gaji`" + ` is used)
• Shorthand supported: ` + "`k`" + `/` + "`rb`" + ` (×1,000), ` + "`m`" + `/` + "`jt`" + ` (×1,000,000)
• Accounts: ` + "`@Wallet`" + ` or ` + "`@\"My Bank\"`" + ` (defaults to first active account)
• Tags: ` + "`#food`" + ` or ` + "`tag:food`" + ` (auto-created if missing)`
	b.sendMarkdown(chatID, text)
}

func (b *Bot) parseManualAndConfirm(ctx context.Context, msg *tgbotapi.Message, text string) {
	wsID, wsName, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
		return
	}

	accs, err := b.accountsSvc.List(ctx, wsID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to load accounts: %v", err))
		return
	}

	var accountNames []string
	defaultCurrency := b.defaultCurrency
	for _, a := range accs {
		if a.Archived {
			continue
		}
		accountNames = append(accountNames, a.Name)
	}

	draft, err := ParseManualTransaction(text, defaultCurrency, accountNames, time.Now().UTC())
	if err != nil {
		b.sendMessage(msg.Chat.ID, "Could not parse transaction. Try: coffee 15k, -25000 lunch @Wallet #food, or +5jt salary. Use /help for examples.")
		return
	}

	// Determine display currency from matched or default active account.
	displayCurrency := b.resolveCurrency(accs, draft.AccountName)
	b.sendConfirmation(msg.Chat.ID, msg.From.ID, wsID, wsName, displayCurrency, draft)
}

func (b *Bot) parseTransferAndConfirm(ctx context.Context, msg *tgbotapi.Message, text string) {
	wsID, wsName, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
		return
	}
	accs, err := b.accountsSvc.List(ctx, wsID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to load accounts: %v", err))
		return
	}
	var active []accounts.Account
	var accountNames []string
	for _, a := range accs {
		if !a.Archived {
			active = append(active, a)
			accountNames = append(accountNames, a.Name)
		}
	}
	if len(active) < 2 {
		b.sendMessage(msg.Chat.ID, "❌ You need at least two active accounts to create a transfer.")
		return
	}

	now := time.Now().UTC()
	draft, err := ParseManualTransfer(text, b.defaultCurrency, accountNames, now)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ %v\nTry: /transfer 500k from Wallet to Savings", err))
		return
	}

	fromAcc, ok := findActiveAccount(active, draft.FromAccountName)
	if !ok {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Source account not found: %s", draft.FromAccountName))
		return
	}
	toAcc, ok := findActiveAccount(active, draft.ToAccountName)
	if !ok {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Destination account not found: %s", draft.ToAccountName))
		return
	}
	if fromAcc.ID == toAcc.ID {
		b.sendMessage(msg.Chat.ID, "❌ Source and destination accounts must differ.")
		return
	}
	if fromAcc.Currency != toAcc.Currency {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Accounts must use the same currency (%s vs %s).", fromAcc.Currency, toAcc.Currency))
		return
	}

	// Re-parse using source account currency when it differs from workspace default.
	if fromAcc.Currency != "" && !strings.EqualFold(fromAcc.Currency, b.defaultCurrency) {
		if reparsed, rerr := ParseManualTransfer(text, fromAcc.Currency, accountNames, now); rerr == nil {
			draft = reparsed
		}
	}
	draft.FromAccountName = fromAcc.Name
	draft.ToAccountName = toAcc.Name

	b.sendTransferConfirmation(msg.Chat.ID, msg.From.ID, wsID, wsName, fromAcc.Currency, draft)
}

func findActiveAccount(active []accounts.Account, name string) (accounts.Account, bool) {
	for _, a := range active {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return accounts.Account{}, false
}

func (b *Bot) sendTransferConfirmation(chatID, userID int64, wsID, wsName, currency string, draft TransferDraft) {
	occurredAt := draft.OccurredAt
	if occurredAt == "" {
		occurredAt = time.Now().UTC().Format(time.RFC3339)
		draft.OccurredAt = occurredAt
	}

	amountStr := formatMoney(draft.AmountMinor, currency, false)
	var details strings.Builder
	fmt.Fprintf(&details, "✅ *Confirm Transfer*\n\n")
	fmt.Fprintf(&details, "💰 %s\n", escapeMarkdown(amountStr))
	fmt.Fprintf(&details, "📤 From: %s\n", escapeMarkdown(draft.FromAccountName))
	fmt.Fprintf(&details, "📥 To: %s\n", escapeMarkdown(draft.ToAccountName))
	fmt.Fprintf(&details, "📝 %s\n", escapeMarkdown(draft.Description))
	if wsName != "" {
		fmt.Fprintf(&details, "🗂 Workspace: %s\n", escapeMarkdown(wsName))
	}
	fmt.Fprintf(&details, "📅 %s\n\n", escapeMarkdown(formatShortDate(occurredAt)))
	details.WriteString("Tap below or reply *yes* to save, *no* to cancel.")

	copyDraft := draft
	b.storeDraft(userID, &pendingDraft{
		Transfer:    &copyDraft,
		WorkspaceID: wsID,
		Currency:    currency,
	})

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("✅ Yes, transfer", fmt.Sprintf("confirm_tf:%d", userID)),
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", fmt.Sprintf("cancel_tf:%d", userID)),
		),
	)
	b.sendMarkdownWithKeyboard(chatID, details.String(), keyboard)
}

func (b *Bot) parseAndConfirmTransaction(ctx context.Context, msg *tgbotapi.Message, text, wsID, wsName string, provider ai.Provider) {
	accs, err := b.accountsSvc.List(ctx, wsID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to load accounts: %v", err))
		return
	}
	var accountNames []string
	for _, a := range accs {
		if !a.Archived {
			accountNames = append(accountNames, a.Name)
		}
	}

	tagList, _ := b.tagsSvc.List(ctx, wsID)
	tagNames := make([]string, len(tagList))
	for i, t := range tagList {
		tagNames[i] = t.Name
	}

	draft, err := provider.ParseTransaction(ctx, ai.ParseInput{
		Text:     text,
		Accounts: accountNames,
		TagNames: tagNames,
		Currency: b.defaultCurrency,
	})
	if err != nil {
		slog.Error("AI parse failed", "error", err)
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to parse: %v", err))
		return
	}

	if draft.Confidence < 0.5 {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("🤔 Low confidence (%.0f%%). Please clarify:\n\"%s\"", draft.Confidence*100, text))
		return
	}

	displayCurrency := b.resolveCurrency(accs, draft.AccountName)
	b.sendConfirmation(msg.Chat.ID, msg.From.ID, wsID, wsName, displayCurrency, draft)
}

func (b *Bot) resolveCurrency(accs []accounts.Account, accountName string) string {
	for _, a := range accs {
		if a.Archived {
			continue
		}
		if accountName != "" && strings.EqualFold(a.Name, accountName) {
			return a.Currency
		}
	}
	for _, a := range accs {
		if !a.Archived && a.Currency != "" {
			return a.Currency
		}
	}
	return b.defaultCurrency
}

func (b *Bot) sendConfirmation(chatID, userID int64, wsID, wsName, currency string, draft ai.TransactionDraft) {
	accountName := draft.AccountName
	if accountName == "" {
		accountName = "(default account)"
	}
	occurredAt := draft.OccurredAt
	if occurredAt == "" {
		occurredAt = time.Now().UTC().Format(time.RFC3339)
		draft.OccurredAt = occurredAt
	}

	amountStr := formatMoney(draft.AmountMinor, currency, true)
	var details strings.Builder
	fmt.Fprintf(&details, "✅ *Confirm Transaction*\n\n")
	fmt.Fprintf(&details, "💰 %s\n", escapeMarkdown(amountStr))
	fmt.Fprintf(&details, "📝 %s\n", escapeMarkdown(draft.Description))
	if draft.Notes != "" {
		fmt.Fprintf(&details, "🗒 %s\n", escapeMarkdown(draft.Notes))
	}
	if wsName != "" {
		fmt.Fprintf(&details, "🗂 Workspace: %s\n", escapeMarkdown(wsName))
	}
	fmt.Fprintf(&details, "🏦 Account: %s\n", escapeMarkdown(accountName))
	if len(draft.TagNames) > 0 {
		escapedTags := make([]string, len(draft.TagNames))
		for i, t := range draft.TagNames {
			escapedTags[i] = escapeMarkdown(t)
		}
		fmt.Fprintf(&details, "🏷 Tags: %s\n", strings.Join(escapedTags, ", "))
	}
	fmt.Fprintf(&details, "📅 %s\n\n", escapeMarkdown(formatShortDate(occurredAt)))
	details.WriteString("Tap below or reply *yes* to save, *no* to cancel.")

	b.storeDraft(userID, &pendingDraft{
		Draft:       draft,
		WorkspaceID: wsID,
		Currency:    currency,
	})

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("✅ Yes, save", fmt.Sprintf("confirm_tx:%d", userID)),
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", fmt.Sprintf("cancel_tx:%d", userID)),
		),
	)

	b.sendMarkdownWithKeyboard(chatID, details.String(), keyboard)
}

func (b *Bot) handleAIReceiptCommand(ctx context.Context, msg *tgbotapi.Message, args string) {
	receiptID := strings.TrimSpace(args)
	if receiptID == "" {
		b.sendMessage(msg.Chat.ID, "Usage: /ai <receipt_id>")
		return
	}

	wsID, wsName, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
		return
	}

	provider, aiEnabled, err := b.resolveAI(ctx, wsID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to load AI settings: %v", err))
		return
	}
	if !aiEnabled || provider == nil {
		b.sendMessage(msg.Chat.ID, "🤖 AI processing is disabled for this workspace. Configure a provider in Settings → AI Assistant, or log transactions manually with /add or text like: coffee 15k")
		return
	}

	var storedPath, mime, ocrText string
	err = b.db.QueryRowContext(ctx, `
		SELECT stored_path, mime_type, ocr_text FROM receipts WHERE id = ? AND workspace_id = ?`,
		receiptID, wsID).Scan(&storedPath, &mime, &ocrText)
	if err != nil {
		b.sendMessage(msg.Chat.ID, "❌ Receipt not found.")
		return
	}

	var receiptDraft ai.ReceiptDraft
	var derr error
	if (mime == "image/jpeg" || mime == "image/png" || mime == "image/webp") && storedPath != "" {
		data, rerr := os.ReadFile(storedPath)
		if rerr != nil {
			b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to read receipt file: %v", rerr))
			return
		}
		receiptDraft, derr = provider.ExtractReceipt(ctx, data, mime)
	} else if ocrText != "" {
		receiptDraft, derr = provider.ParseReceiptText(ctx, ocrText)
	} else {
		b.sendMessage(msg.Chat.ID, "❌ No image or OCR text available for AI processing.")
		return
	}

	status := "done"
	ocrJSON := ""
	if derr != nil {
		status = "failed"
		_, _ = b.db.ExecContext(ctx, `UPDATE receipts SET ocr_status=?, ocr_json=? WHERE id=?`, status, ocrJSON, receiptID)
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ AI receipt parsing failed: %v", derr))
		return
	}
	if raw, err := json.Marshal(receiptDraft); err == nil {
		ocrJSON = string(raw)
	}
	_, _ = b.db.ExecContext(ctx, `UPDATE receipts SET ocr_status=?, ocr_json=? WHERE id=?`, status, ocrJSON, receiptID)
	_ = audit.Log(ctx, b.db, audit.Entry{
		WorkspaceID: wsID,
		Actor:       "telegram",
		Action:      "receipt.ai_processed",
		EntityType:  "receipt",
		EntityID:    receiptID,
	})

	amount := receiptDraft.TotalMinor
	if amount > 0 {
		amount = -amount
	}
	desc := receiptDraft.Merchant
	if desc == "" {
		desc = "Receipt"
	}
	occurredAt := receiptDraft.OccurredAt
	if occurredAt == "" {
		occurredAt = time.Now().UTC().Format(time.RFC3339)
	}

	draft := ai.TransactionDraft{
		AmountMinor: amount,
		OccurredAt:  occurredAt,
		Description: desc,
		Notes:       strings.Join(receiptDraft.LineItems, "\n"),
		TagNames:    receiptDraft.TagNames,
		Confidence:  1.0,
	}
	accs, _ := b.accountsSvc.List(ctx, wsID)
	b.sendConfirmation(msg.Chat.ID, msg.From.ID, wsID, wsName, b.resolveCurrency(accs, ""), draft)
}

func (b *Bot) handlePhoto(ctx context.Context, msg *tgbotapi.Message) {
	photo := msg.Photo[len(msg.Photo)-1]

	data, mime, err := b.downloadTelegramFile(ctx, photo.FileID)
	if err != nil {
		slog.Error("Download photo failed", "error", err)
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ %v", err))
		return
	}
	if !strings.HasPrefix(mime, "image/") {
		b.sendMessage(msg.Chat.ID, "❌ Not an image")
		return
	}

	wsID, _, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
		return
	}

	receiptID, ocrText, err := b.storeReceipt(ctx, wsID, data, mime)
	if err != nil {
		slog.Error("Store receipt failed", "error", err)
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Upload failed: %v", err))
		return
	}

	var response string
	if ocrText != "" {
		response = fmt.Sprintf("📸 *Receipt uploaded*\n\n🆔 Receipt ID: `%s`\n📄 OCR Text:\n%s\n\nSend `/ai %s` to parse with AI, or send transaction details manually.",
			receiptID, escapeMarkdown(truncate(ocrText, 500)), receiptID)
	} else {
		response = fmt.Sprintf("📸 *Receipt uploaded*\n\n🆔 Receipt ID: `%s`\nLocal OCR is unavailable on this server.\n\nSend `/ai %s` when AI is enabled, or reply with transaction details (e.g. `coffee 15k`).",
			receiptID, receiptID)
	}
	b.sendMarkdown(msg.Chat.ID, response)
}

func (b *Bot) handleDocument(ctx context.Context, msg *tgbotapi.Message) {
	doc := msg.Document
	if doc == nil || !strings.HasPrefix(doc.MimeType, "image/") {
		return
	}

	data, mime, err := b.downloadTelegramFile(ctx, doc.FileID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ %v", err))
		return
	}
	if !strings.HasPrefix(mime, "image/") {
		mime = doc.MimeType
	}

	wsID, _, err := b.resolveWorkspaceForUser(ctx, msg.From.ID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Failed to resolve workspace: %v", err))
		return
	}

	receiptID, ocrText, err := b.storeReceipt(ctx, wsID, data, mime)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Upload failed: %v", err))
		return
	}

	var response string
	if ocrText != "" {
		response = fmt.Sprintf("📎 *Document uploaded*\n\n🆔 Receipt ID: `%s`\n📄 OCR Text:\n%s\n\nSend `/ai %s` to parse with AI.",
			receiptID, escapeMarkdown(truncate(ocrText, 500)), receiptID)
	} else {
		response = fmt.Sprintf("📎 *Document uploaded*\n\n🆔 Receipt ID: `%s`\nLocal OCR is unavailable on this server.\n\nSend `/ai %s` when AI is enabled.",
			receiptID, receiptID)
	}
	b.sendMarkdown(msg.Chat.ID, response)
}

func (b *Bot) downloadTelegramFile(ctx context.Context, fileID string) ([]byte, string, error) {
	fileURL, err := b.api.GetFileDirectURL(fileID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get file URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build download request")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("failed to download file")
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("failed to read file")
	}
	if len(data) == 0 {
		return nil, "", fmt.Errorf("empty file")
	}
	if len(data) > maxReceiptBytes {
		return nil, "", fmt.Errorf("file exceeds 10 MiB limit")
	}

	mime := http.DetectContentType(data)
	return data, mime, nil
}

func (b *Bot) storeReceipt(ctx context.Context, wsID string, data []byte, mime string) (string, string, error) {
	if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" && mime != "image/heic" && mime != "image/heif" {
		return "", "", fmt.Errorf("unsupported image type: %s", mime)
	}

	h := sha256.Sum256(data)
	sha := hex.EncodeToString(h[:])

	storedPath := ""
	if b.receiptsDir != "" {
		if err := os.MkdirAll(b.receiptsDir, 0755); err != nil {
			return "", "", fmt.Errorf("create receipts dir: %w", err)
		}
		storedPath = filepath.Join(b.receiptsDir, sha)
		if _, err := os.Stat(storedPath); os.IsNotExist(err) {
			if err := os.WriteFile(storedPath, data, 0644); err != nil {
				return "", "", fmt.Errorf("store file: %w", err)
			}
		}
	}

	id := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := b.db.ExecContext(ctx, `
		INSERT INTO receipts (id, workspace_id, stored_path, mime_type, byte_size, sha256, ocr_status, created_at)
		VALUES (?,?,?,?,?,?,?,?)`,
		id, wsID, storedPath, mime, len(data), sha, "pending", now)
	if err != nil {
		return "", "", err
	}

	rawText := ""
	if ocr.Available() && storedPath != "" {
		rawText = ocr.ExtractText(storedPath)
	}

	status := "pending"
	_, aiEnabled, _ := b.resolveAI(ctx, wsID)
	if aiEnabled && (mime == "image/jpeg" || mime == "image/png" || mime == "image/webp") {
		status = "pending_ai"
	} else if rawText != "" {
		status = "done"
	}
	_, _ = b.db.ExecContext(ctx, `UPDATE receipts SET ocr_status=?, ocr_text=?, ocr_json=? WHERE id=?`, status, rawText, "", id)
	_ = audit.Log(ctx, b.db, audit.Entry{
		WorkspaceID: wsID,
		Actor:       "telegram",
		Action:      "receipt.uploaded",
		EntityType:  "receipt",
		EntityID:    id,
	})
	return id, rawText, nil
}

func (b *Bot) HandleCallback(ctx context.Context, callback *tgbotapi.CallbackQuery) {
	if callback == nil || callback.From == nil || callback.Message == nil {
		return
	}
	data := callback.Data
	chatID := callback.Message.Chat.ID
	userID := callback.From.ID

	if strings.HasPrefix(data, "confirm_tx:") {
		pending := b.getDraft(userID)
		if pending == nil {
			b.answerCallback(callback.ID, "Draft expired")
			return
		}

		tx, err := b.createTransaction(ctx, pending.WorkspaceID, &pending.Draft)
		if err != nil {
			b.answerCallback(callback.ID, "Failed: "+err.Error())
			b.sendMessage(chatID, fmt.Sprintf("❌ Failed to save transaction: %v", err))
			return
		}

		b.clearDraft(userID)
		b.editMessage(chatID, callback.Message.MessageID, fmt.Sprintf("✅ Transaction saved!\n%s — %s\nID: `%s`",
			escapeMarkdown(formatMoney(tx.AmountMinor, pending.Currency, true)),
			escapeMarkdown(tx.Description),
			tx.ID))
		b.answerCallback(callback.ID, "Saved!")
		return
	}

	if strings.HasPrefix(data, "confirm_tf:") {
		pending := b.getDraft(userID)
		if pending == nil || pending.Transfer == nil {
			b.answerCallback(callback.ID, "Draft expired")
			return
		}

		tr, err := b.createTransfer(ctx, pending.WorkspaceID, pending.Transfer)
		if err != nil {
			b.answerCallback(callback.ID, "Failed: "+err.Error())
			b.sendMessage(chatID, fmt.Sprintf("❌ Failed to save transfer: %v", err))
			return
		}

		b.clearDraft(userID)
		b.editMessage(chatID, callback.Message.MessageID, fmt.Sprintf("✅ Transfer saved!\n%s: %s → %s\n%s\nID: `%s`",
			escapeMarkdown(formatMoney(tr.To.AmountMinor, pending.Currency, false)),
			escapeMarkdown(pending.Transfer.FromAccountName),
			escapeMarkdown(pending.Transfer.ToAccountName),
			escapeMarkdown(tr.To.Description),
			tr.TransferID))
		b.answerCallback(callback.ID, "Saved!")
		return
	}

	if strings.HasPrefix(data, "cancel_tx:") || strings.HasPrefix(data, "cancel_tf:") {
		b.clearDraft(userID)
		b.editMessage(chatID, callback.Message.MessageID, "❌ Cancelled")
		b.answerCallback(callback.ID, "Cancelled")
		return
	}

	b.answerCallback(callback.ID, "Unknown action")
}

func (b *Bot) createTransfer(ctx context.Context, wsID string, draft *TransferDraft) (transactions.Transfer, error) {
	if draft == nil {
		return transactions.Transfer{}, fmt.Errorf("missing transfer draft")
	}
	accs, err := b.accountsSvc.List(ctx, wsID)
	if err != nil {
		return transactions.Transfer{}, fmt.Errorf("list accounts: %w", err)
	}
	var active []accounts.Account
	for _, a := range accs {
		if !a.Archived {
			active = append(active, a)
		}
	}
	fromAcc, ok := findActiveAccount(active, draft.FromAccountName)
	if !ok {
		return transactions.Transfer{}, fmt.Errorf("source account not found: %s", draft.FromAccountName)
	}
	toAcc, ok := findActiveAccount(active, draft.ToAccountName)
	if !ok {
		return transactions.Transfer{}, fmt.Errorf("destination account not found: %s", draft.ToAccountName)
	}
	occurredAt := draft.OccurredAt
	if occurredAt == "" {
		occurredAt = time.Now().UTC().Format(time.RFC3339)
	}
	tr, err := b.txSvc.CreateTransfer(ctx, transactions.TransferInput{
		WorkspaceID:   wsID,
		FromAccountID: fromAcc.ID,
		ToAccountID:   toAcc.ID,
		AmountMinor:   draft.AmountMinor,
		OccurredAt:    occurredAt,
		Description:   draft.Description,
		Notes:         draft.Notes,
		Source:        "telegram",
	})
	if err != nil {
		return transactions.Transfer{}, err
	}
	_ = audit.Log(ctx, b.db, audit.Entry{
		WorkspaceID: wsID,
		Actor:       "telegram",
		Action:      "transfer.created",
		EntityType:  "transfer",
		EntityID:    tr.TransferID,
	})
	return tr, nil
}

func (b *Bot) createTransaction(ctx context.Context, wsID string, draft *ai.TransactionDraft) (transactions.Transaction, error) {
	accs, err := b.accountsSvc.List(ctx, wsID)
	if err != nil {
		return transactions.Transaction{}, fmt.Errorf("list accounts: %w", err)
	}

	var active []accounts.Account
	for _, a := range accs {
		if !a.Archived {
			active = append(active, a)
		}
	}
	if len(active) == 0 {
		return transactions.Transaction{}, fmt.Errorf("no accounts found — please create an account in the web UI first")
	}

	var selected accounts.Account
	if draft.AccountName == "" {
		selected = active[0]
	} else {
		found := false
		for _, a := range active {
			if strings.EqualFold(a.Name, draft.AccountName) {
				selected = a
				found = true
				break
			}
		}
		if !found {
			return transactions.Transaction{}, fmt.Errorf("account not found: %s", draft.AccountName)
		}
	}

	tagIDs, err := b.resolveOrCreateTagIDs(ctx, wsID, draft.TagNames)
	if err != nil {
		return transactions.Transaction{}, fmt.Errorf("resolve tags: %w", err)
	}

	occurredAt := draft.OccurredAt
	if occurredAt == "" {
		occurredAt = time.Now().UTC().Format(time.RFC3339)
	}

	tx, err := b.txSvc.Create(ctx, transactions.CreateInput{
		WorkspaceID: wsID,
		AccountID:   selected.ID,
		AmountMinor: draft.AmountMinor,
		OccurredAt:  occurredAt,
		Description: draft.Description,
		Notes:       draft.Notes,
		Source:      "telegram",
		TagIDs:      tagIDs,
	})
	if err != nil {
		return transactions.Transaction{}, err
	}

	_ = audit.Log(ctx, b.db, audit.Entry{
		WorkspaceID: wsID,
		Actor:       "telegram",
		Action:      "transaction.created",
		EntityType:  "transaction",
		EntityID:    tx.ID,
	})
	return tx, nil
}

func (b *Bot) resolveOrCreateTagIDs(ctx context.Context, wsID string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}

	existing, err := b.tagsSvc.List(ctx, wsID)
	if err != nil {
		return nil, err
	}

	nameToID := make(map[string]string, len(existing))
	for _, t := range existing {
		nameToID[strings.ToLower(t.Name)] = t.ID
	}

	seen := make(map[string]bool)
	var ids []string
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		id, ok := nameToID[key]
		if !ok {
			created, cerr := b.tagsSvc.Create(ctx, tags.CreateInput{
				WorkspaceID: wsID,
				Name:        name,
			})
			if cerr != nil {
				return nil, cerr
			}
			id = created.ID
			nameToID[key] = id
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (b *Bot) formatAccounts(ctx context.Context, wsID string) (string, error) {
	accs, err := b.accountsSvc.List(ctx, wsID)
	if err != nil {
		return "", err
	}

	var lines []string
	for _, a := range accs {
		if a.Archived {
			continue
		}
		line := fmt.Sprintf("• %s (%s): %s",
			escapeMarkdown(a.Name),
			escapeMarkdown(a.Type),
			escapeMarkdown(formatMoney(a.BalanceMinor, a.Currency, false)))
		if a.Type == "credit" && a.CreditLimitMinor != nil && *a.CreditLimitMinor > 0 {
			avail := *a.CreditLimitMinor + a.BalanceMinor
			line += fmt.Sprintf(" (limit %s, avail %s)",
				escapeMarkdown(formatMoney(*a.CreditLimitMinor, a.Currency, false)),
				escapeMarkdown(formatMoney(avail, a.Currency, false)))
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "No active accounts found.", nil
	}
	return "🏦 *Accounts*\n" + strings.Join(lines, "\n"), nil
}

func (b *Bot) formatBudgets(ctx context.Context, wsID string, now time.Time) (string, error) {
	budgetList, err := b.budgetsSvc.List(ctx, wsID)
	if err != nil {
		return "", err
	}
	if len(budgetList) == 0 {
		return "No budgets found.", nil
	}

	txList, err := b.txSvc.List(ctx, wsID, transactions.Filter{})
	if err != nil {
		return "", err
	}
	accs, _ := b.accountsSvc.List(ctx, wsID)
	accCurrency := make(map[string]string, len(accs))
	for _, a := range accs {
		accCurrency[a.ID] = a.Currency
	}

	var lines []string
	for _, bud := range budgetList {
		periods := budgets.PeriodsUpTo(bud, now)
		if len(periods) == 0 {
			continue
		}
		spent := budgets.SpentInPeriod(bud, periods[len(periods)-1], txList)
		cur := b.defaultCurrency
		if bud.AccountID != nil {
			if c, ok := accCurrency[*bud.AccountID]; ok && c != "" {
				cur = c
			}
		}
		pct := float64(0)
		if bud.AmountMinor > 0 {
			pct = float64(spent) / float64(bud.AmountMinor) * 100
		}
		lines = append(lines, fmt.Sprintf("• %s (%s): %s / %s (%.0f%%)",
			escapeMarkdown(bud.Name),
			escapeMarkdown(bud.Period),
			escapeMarkdown(formatMoney(spent, cur, false)),
			escapeMarkdown(formatMoney(bud.AmountMinor, cur, false)),
			pct))
	}
	if len(lines) == 0 {
		return "No active budgets found.", nil
	}
	return "📊 *Budgets*\n" + strings.Join(lines, "\n"), nil
}

func (b *Bot) formatRecent(ctx context.Context, wsID string) (string, error) {
	txList, err := b.txSvc.List(ctx, wsID, transactions.Filter{
		Sort:  "-occurred_at",
		Limit: 5,
	})
	if err != nil {
		return "", err
	}
	if len(txList) == 0 {
		return "No transactions found.", nil
	}

	accs, _ := b.accountsSvc.List(ctx, wsID)
	accName := make(map[string]string, len(accs))
	accCurrency := make(map[string]string, len(accs))
	for _, a := range accs {
		accName[a.ID] = a.Name
		accCurrency[a.ID] = a.Currency
	}

	var lines []string
	for _, tx := range txList {
		cur := accCurrency[tx.AccountID]
		if cur == "" {
			cur = b.defaultCurrency
		}
		name := accName[tx.AccountID]
		if name == "" {
			name = "Account"
		}
		desc := tx.Description
		if desc == "" {
			desc = "(no description)"
		}
		lines = append(lines, fmt.Sprintf("• %s | %s | %s (%s)",
			escapeMarkdown(formatShortDate(tx.OccurredAt)),
			escapeMarkdown(formatMoney(tx.AmountMinor, cur, true)),
			escapeMarkdown(desc),
			escapeMarkdown(name)))
	}
	return "🧾 *Recent Transactions*\n" + strings.Join(lines, "\n"), nil
}

func (b *Bot) sendMessage(chatID int64, text string) {
	if b.api == nil {
		return
	}
	msg := tgbotapi.NewMessage(chatID, text)
	if _, err := b.api.Send(msg); err != nil {
		slog.Warn("Failed to send Telegram message", "error", err)
	}
}

func (b *Bot) sendMarkdown(chatID int64, text string) {
	if b.api == nil {
		return
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	if _, err := b.api.Send(msg); err != nil {
		slog.Warn("Failed to send Telegram markdown message", "error", err)
	}
}

func (b *Bot) sendMarkdownWithKeyboard(chatID int64, text string, keyboard tgbotapi.InlineKeyboardMarkup) {
	if b.api == nil {
		return
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	msg.ReplyMarkup = keyboard
	if _, err := b.api.Send(msg); err != nil {
		slog.Warn("Failed to send Telegram keyboard message", "error", err)
	}
}

func (b *Bot) editMessage(chatID int64, messageID int, text string) {
	if b.api == nil {
		return
	}
	msg := tgbotapi.NewEditMessageText(chatID, messageID, text)
	msg.ParseMode = "Markdown"
	if _, err := b.api.Send(msg); err != nil {
		slog.Warn("Failed to edit Telegram message", "error", err)
	}
}

func (b *Bot) answerCallback(callbackID, text string) {
	if b.api == nil {
		return
	}
	cb := tgbotapi.NewCallback(callbackID, text)
	if _, err := b.api.Request(cb); err != nil {
		slog.Warn("Failed to answer Telegram callback", "error", err)
	}
}

var markdownReplacer = strings.NewReplacer(
	"_", `\_`,
	"*", `\*`,
	"`", "\\`",
	"[", `\[`,
)

func escapeMarkdown(s string) string {
	return markdownReplacer.Replace(s)
}

func formatShortDate(occurredAt string) string {
	if t, err := time.Parse(time.RFC3339, occurredAt); err == nil {
		return t.Format("2006-01-02")
	}
	if len(occurredAt) >= 10 {
		return occurredAt[:10]
	}
	return occurredAt
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func (b *Bot) storeDraft(userID int64, draft *pendingDraft) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drafts[userID] = draft
}

func (b *Bot) getDraft(userID int64) *pendingDraft {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.drafts[userID]
}

func (b *Bot) clearDraft(userID int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.drafts, userID)
}
