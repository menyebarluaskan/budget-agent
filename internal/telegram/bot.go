package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"budget-agent/internal/ai"
	"budget-agent/internal/config"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type Bot struct {
	api         *tgbotapi.BotAPI
	token       string
	allowedIDs  map[int64]bool
	aiEnabled   bool
	aiProvider  ai.Provider
	db          *sql.DB
	workspaceID string
	baseURL     string
}

func NewBot(cfg config.Config, aiProvider ai.Provider, db *sql.DB, workspaceID string) (*Bot, error) {
	if cfg.TelegramBotToken == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}

	api, err := tgbotapi.NewBotAPI(cfg.TelegramBotToken)
	if err != nil {
		return nil, fmt.Errorf("create telegram bot: %w", err)
	}

	api.Debug = cfg.LogLevel == slog.LevelDebug

	allowed := make(map[int64]bool)
	for _, idStr := range cfg.TelegramAllowedUserIDs {
		var id int64
		fmt.Sscanf(idStr, "%d", &id)
		if id != 0 {
			allowed[id] = true
		}
	}

	return &Bot{
		api:         api,
		token:       cfg.TelegramBotToken,
		allowedIDs:  allowed,
		aiEnabled:   cfg.AIEnabled,
		aiProvider:  aiProvider,
		db:          db,
		workspaceID: workspaceID,
		baseURL:     cfg.BaseURL,
	}, nil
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
			if update.Message == nil {
				continue
			}
			if !b.isAllowed(update.Message.From.ID) {
				slog.Warn("Unauthorized Telegram user", "user_id", update.Message.From.ID, "username", update.Message.From.UserName)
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

	// Natural language transaction parsing
	if b.aiEnabled && b.aiProvider != nil {
		b.parseAndConfirmTransaction(ctx, msg, text)
	} else {
		b.sendMessage(msg.Chat.ID, "🤖 AI parsing is not enabled. Use /help for manual entry.")
	}
}

func (b *Bot) handleCommand(ctx context.Context, msg *tgbotapi.Message, cmd string) {
	switch {
	case cmd == "/start" || cmd == "/help":
		b.sendHelp(msg.Chat.ID)
	case cmd == "/accounts":
		b.listAccounts(ctx, msg.Chat.ID)
	case cmd == "/budgets":
		b.listBudgets(ctx, msg.Chat.ID)
	default:
		b.sendMessage(msg.Chat.ID, "Unknown command. Use /help for available commands.")
	}
}

func (b *Bot) sendHelp(chatID int64) {
	text := `🤖 *Budget Agent Commands*

*Natural Language:*
Just type a transaction like:
• "coffee 15000 at Starbucks"
• "salary 5000000 to Savings"
• "groceries -25000 from Wallet tag:food"

*Commands:*
/help — Show this help
/accounts — List accounts with balances
/budgets — Show active budgets

*Receipts:*
Send a photo of a receipt — I'll extract the text and ask if you want AI parsing.

*Notes:*
• Amounts are in minor units (IDR = rupiah)
• Negative = expense, positive = income
• Tag with "tag:name" syntax`
	b.sendMarkdown(chatID, text)
}
func (b *Bot) parseAndConfirmTransaction(ctx context.Context, msg *tgbotapi.Message, text string) {
	accounts, _ := b.getAccountsForAI(ctx)
	tags, _ := b.getTagsForAI(ctx)

	draft, err := b.aiProvider.ParseTransaction(ctx, ai.ParseInput{
		Text:     text,
		Accounts: accounts,
		TagNames: tags,
		Currency: "IDR",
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

	accountName := draft.AccountName
	if accountName == "" {
		accountName = "Unknown"
	}
	amountStr := formatAmount(draft.AmountMinor)
	tagsStr := ""
	if len(draft.TagNames) > 0 {
		tagsStr = "\n🏷 Tags: " + strings.Join(draft.TagNames, ", ")
	}

	confirmText := fmt.Sprintf(`✅ *Confirm Transaction*

💰 %s %s
📝 %s
🏦 Account: %s%s
📅 %s

Reply with *yes* to confirm, *no* to cancel, or edit details.`,
		amountStr, draft.Description, draft.Notes, accountName, tagsStr, draft.OccurredAt)

	b.storeDraft(msg.From.ID, &draft)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("✅ Yes, save", fmt.Sprintf("confirm_tx:%d", msg.From.ID)),
			tgbotapi.NewInlineKeyboardButtonData("❌ Cancel", fmt.Sprintf("cancel_tx:%d", msg.From.ID)),
		),
	)

	b.sendMarkdownWithKeyboard(msg.Chat.ID, confirmText, keyboard)
}

func (b *Bot) handlePhoto(ctx context.Context, msg *tgbotapi.Message) {
	photo := msg.Photo[len(msg.Photo)-1]

	fileURL, err := b.api.GetFileDirectURL(photo.FileID)
	if err != nil {
		slog.Error("Get file URL failed", "error", err)
		b.sendMessage(msg.Chat.ID, "❌ Failed to get photo")
		return
	}

	resp, err := http.Get(fileURL)
	if err != nil {
		slog.Error("Download photo failed", "error", err)
		b.sendMessage(msg.Chat.ID, "❌ Failed to download photo")
		return
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("Read photo failed", "error", err)
		b.sendMessage(msg.Chat.ID, "❌ Failed to read photo")
		return
	}

	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		b.sendMessage(msg.Chat.ID, "❌ Not an image")
		return
	}

	receiptID, ocrText, err := b.uploadReceipt(ctx, data, mime)
	if err != nil {
		slog.Error("Upload receipt failed", "error", err)
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Upload failed: %v", err))
		return
	}

	response := fmt.Sprintf(`📸 *Receipt uploaded*

🆔 Receipt ID: %s
📄 OCR Text:
%s

Send /ai %s to parse with AI, or reply with transaction details.`, receiptID, truncate(ocrText, 500), receiptID)

	b.sendMarkdown(msg.Chat.ID, response)
}

func (b *Bot) handleDocument(ctx context.Context, msg *tgbotapi.Message) {
	doc := msg.Document
	if doc == nil || !strings.HasPrefix(doc.MimeType, "image/") {
		return
	}

	fileURL, err := b.api.GetFileDirectURL(doc.FileID)
	if err != nil {
		b.sendMessage(msg.Chat.ID, "❌ Failed to get document")
		return
	}

	resp, err := http.Get(fileURL)
	if err != nil {
		b.sendMessage(msg.Chat.ID, "❌ Failed to download document")
		return
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		b.sendMessage(msg.Chat.ID, "❌ Failed to read document")
		return
	}

	receiptID, ocrText, err := b.uploadReceipt(ctx, data, doc.MimeType)
	if err != nil {
		b.sendMessage(msg.Chat.ID, fmt.Sprintf("❌ Upload failed: %v", err))
		return
	}

	response := fmt.Sprintf(`📎 *Document uploaded*

🆔 Receipt ID: %s
📄 OCR Text:
%s

Send /ai %s to parse with AI.`, receiptID, truncate(ocrText, 500), receiptID)

	b.sendMarkdown(msg.Chat.ID, response)
}

func (b *Bot) uploadReceipt(ctx context.Context, data []byte, mime string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", b.baseURL+"/api/v1/receipts", strings.NewReader(string(data)))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", mime)
	req.Header.Set("X-Workspace-Id", b.workspaceID)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("upload failed: %s", string(body))
	}

	var result struct {
		ReceiptID string `json:"receipt_id"`
		OCRText   string `json:"ocr_text"`
		OCRStatus string `json:"ocr_status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", err
	}

	return result.ReceiptID, result.OCRText, nil
}

func (b *Bot) HandleCallback(ctx context.Context, callback *tgbotapi.CallbackQuery) {
	data := callback.Data
	chatID := callback.Message.Chat.ID
	userID := callback.From.ID

	if strings.HasPrefix(data, "confirm_tx:") {
		draft := b.getDraft(userID)
		if draft == nil {
			b.answerCallback(callback.ID, "Draft expired")
			return
		}

		txID, err := b.createTransaction(ctx, draft)
		if err != nil {
			b.answerCallback(callback.ID, "Failed: "+err.Error())
			return
		}

		b.clearDraft(userID)
		b.editMessage(chatID, callback.Message.MessageID, fmt.Sprintf("✅ Transaction saved! (ID: %s)", txID))
		b.answerCallback(callback.ID, "Saved!")
		return
	}

	if strings.HasPrefix(data, "cancel_tx:") {
		b.clearDraft(userID)
		b.editMessage(chatID, callback.Message.MessageID, "❌ Cancelled")
		b.answerCallback(callback.ID, "Cancelled")
		return
	}

	b.answerCallback(callback.ID, "Unknown action")
}

func (b *Bot) createTransaction(ctx context.Context, draft *ai.TransactionDraft) (string, error) {
	accountID, err := b.resolveAccountID(ctx, draft.AccountName)
	if err != nil {
		return "", fmt.Errorf("resolve account: %w", err)
	}

	tagIDs, err := b.resolveTagIDs(ctx, draft.TagNames)
	if err != nil {
		return "", fmt.Errorf("resolve tags: %w", err)
	}

	payload := map[string]interface{}{
		"account_id":   accountID,
		"amount_minor": draft.AmountMinor,
		"occurred_at":  draft.OccurredAt,
		"description":  draft.Description,
		"notes":        draft.Notes,
		"source":       "telegram",
		"tag_ids":      tagIDs,
	}

	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, "POST", b.baseURL+"/api/v1/transactions", strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Id", b.workspaceID)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("%s", string(b))
	}

	var result struct {
		ID string `json:"id"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	return result.ID, nil
}

func (b *Bot) resolveAccountID(ctx context.Context, name string) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", b.baseURL+"/api/v1/accounts", nil)
	req.Header.Set("X-Workspace-Id", b.workspaceID)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result struct {
		Accounts []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
	}
	json.NewDecoder(resp.Body).Decode(&result)
	for _, a := range result.Accounts {
		if strings.EqualFold(a.Name, name) {
			return a.ID, nil
		}
	}
	return "", fmt.Errorf("account not found: %s", name)
}

func (b *Bot) resolveTagIDs(ctx context.Context, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", b.baseURL+"/api/v1/tags", nil)
	req.Header.Set("X-Workspace-Id", b.workspaceID)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result struct {
		Tags []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
	}
	json.NewDecoder(resp.Body).Decode(&result)

	nameToID := make(map[string]string)
	for _, t := range result.Tags {
		nameToID[strings.ToLower(t.Name)] = t.ID
	}

	var ids []string
	for _, n := range names {
		if id, ok := nameToID[strings.ToLower(n)]; ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (b *Bot) getAccountsForAI(ctx context.Context) ([]string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", b.baseURL+"/api/v1/accounts", nil)
	req.Header.Set("X-Workspace-Id", b.workspaceID)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result struct {
		Accounts []struct{ Name string }
	}
	json.NewDecoder(resp.Body).Decode(&result)
	names := make([]string, len(result.Accounts))
	for i, a := range result.Accounts {
		names[i] = a.Name
	}
	return names, nil
}

func (b *Bot) getTagsForAI(ctx context.Context) ([]string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", b.baseURL+"/api/v1/tags", nil)
	req.Header.Set("X-Workspace-Id", b.workspaceID)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result struct {
		Tags []struct{ Name string }
	}
	json.NewDecoder(resp.Body).Decode(&result)
	names := make([]string, len(result.Tags))
	for i, t := range result.Tags {
		names[i] = t.Name
	}
	return names, nil
}

func (b *Bot) listAccounts(ctx context.Context, chatID int64) {
	req, _ := http.NewRequestWithContext(ctx, "GET", b.baseURL+"/api/v1/accounts", nil)
	req.Header.Set("X-Workspace-Id", b.workspaceID)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		b.sendMessage(chatID, "❌ Failed to fetch accounts")
		return
	}
	defer resp.Body.Close()

	var result struct {
		Accounts []struct {
			Name         string `json:"name"`
			Type         string `json:"type"`
			Currency     string `json:"currency"`
			BalanceMinor int64  `json:"balance_minor"`
			Archived     bool   `json:"archived"`
		}
	}
	json.NewDecoder(resp.Body).Decode(&result)

	if len(result.Accounts) == 0 {
		b.sendMessage(chatID, "No accounts found.")
		return
	}

	var lines []string
	for _, a := range result.Accounts {
		if a.Archived {
			continue
		}
		lines = append(lines, fmt.Sprintf("• %s (%s): %s %s", a.Name, a.Type, a.Currency, formatAmount(a.BalanceMinor)))
	}
	b.sendMarkdown(chatID, "🏦 *Accounts*\n"+strings.Join(lines, "\n"))
}

func (b *Bot) listBudgets(ctx context.Context, chatID int64) {
	req, _ := http.NewRequestWithContext(ctx, "GET", b.baseURL+"/api/v1/budgets", nil)
	req.Header.Set("X-Workspace-Id", b.workspaceID)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		b.sendMessage(chatID, "❌ Failed to fetch budgets")
		return
	}
	defer resp.Body.Close()

	var result struct {
		Budgets []struct {
			Name           string `json:"name"`
			AmountMinor    int64  `json:"amount_minor"`
			Period         string `json:"period"`
			SpentMinor     int64
			RemainingMinor int64
		}
	}
	json.NewDecoder(resp.Body).Decode(&result)

	if len(result.Budgets) == 0 {
		b.sendMessage(chatID, "No budgets found.")
		return
	}

	var lines []string
	for _, bud := range result.Budgets {
		pct := float64(bud.SpentMinor) / float64(bud.AmountMinor) * 100
		lines = append(lines, fmt.Sprintf("• %s: %s / %s (%.0f%%)", bud.Name, formatAmount(bud.SpentMinor), formatAmount(bud.AmountMinor), pct))
	}
	b.sendMarkdown(chatID, "📊 *Budgets*\n"+strings.Join(lines, "\n"))
}

func (b *Bot) sendMessage(chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	b.api.Send(msg)
}

func (b *Bot) sendMarkdown(chatID int64, text string) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	b.api.Send(msg)
}

func (b *Bot) sendMarkdownWithKeyboard(chatID int64, text string, keyboard tgbotapi.InlineKeyboardMarkup) {
	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	msg.ReplyMarkup = keyboard
	b.api.Send(msg)
}

func (b *Bot) editMessage(chatID int64, messageID int, text string) {
	msg := tgbotapi.NewEditMessageText(chatID, messageID, text)
	msg.ParseMode = "Markdown"
	b.api.Send(msg)
}

func (b *Bot) answerCallback(callbackID, text string) {
	cb := tgbotapi.NewCallback(callbackID, text)
	b.api.Request(cb)
}

func formatAmount(minor int64) string {
	major := float64(minor) / 100
	if minor >= 0 {
		return fmt.Sprintf("+%.2f", major)
	}
	return fmt.Sprintf("%.2f", major)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

var userDrafts = make(map[int64]*ai.TransactionDraft)

func (b *Bot) storeDraft(userID int64, draft *ai.TransactionDraft) {
	userDrafts[userID] = draft
}

func (b *Bot) getDraft(userID int64) *ai.TransactionDraft {
	return userDrafts[userID]
}

func (b *Bot) clearDraft(userID int64) {
	delete(userDrafts, userID)
}
