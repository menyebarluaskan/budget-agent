package telegram

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"budget-agent/internal/ai"
)

var zeroDecimalCurrencies = map[string]bool{
	"JPY": true,
	"KRW": true,
	"VND": true,
	"CLP": true,
	"PYG": true,
	"UGX": true,
	"RWF": true,
	"XOF": true,
	"XAF": true,
}

var (
	reQuotedAccount = regexp.MustCompile(`@"([^"]+)"`)
	reAccount       = regexp.MustCompile(`@([^\s#@]+)`)
	reTagHash       = regexp.MustCompile(`#([\p{L}\p{N}_-]+)`)
	reTagPrefix     = regexp.MustCompile(`(?i)\btag:([\p{L}\p{N}_-]+)`)
	reDateISO       = regexp.MustCompile(`(?i)\bdate:(\d{4}-\d{2}-\d{2})\b`)
	reYesterday     = regexp.MustCompile(`(?i)\b(yesterday|kemarin)\b`)
	reAmountToken   = regexp.MustCompile(`(?i)^([+-])?(?:rp\.?|idr|\$)?(\d+(?:[.,]\d+)*)(k|rb|ribu|m|jt|juta)?$`)
	reSpaces        = regexp.MustCompile(`\s+`)
)

var incomeKeywords = map[string]bool{
	"salary":    true,
	"gaji":      true,
	"income":    true,
	"bonus":     true,
	"refund":    true,
	"pemasukan": true,
	"terima":    true,
}

// currencyFractionDigits returns the decimal places for an ISO currency code.
func currencyFractionDigits(currency string) int {
	if zeroDecimalCurrencies[strings.ToUpper(strings.TrimSpace(currency))] {
		return 0
	}
	return 2
}

// formatMoney formats integer minor units with thousand commas and proper decimal places.
func formatMoney(minor int64, currency string, signed bool) string {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if cur == "" {
		cur = "IDR"
	}
	digits := currencyFractionDigits(cur)

	neg := minor < 0
	abs := minor
	if neg {
		if minor == math.MinInt64 {
			abs = math.MaxInt64
		} else {
			abs = -minor
		}
	}

	sign := ""
	if neg {
		sign = "-"
	} else if signed && minor > 0 {
		sign = "+"
	}

	if digits == 0 {
		return fmt.Sprintf("%s%s %s", sign, cur, formatWithCommas(abs))
	}

	scale := int64(1)
	for i := 0; i < digits; i++ {
		scale *= 10
	}
	whole := abs / scale
	frac := abs % scale
	return fmt.Sprintf("%s%s %s.%0*d", sign, cur, formatWithCommas(whole), digits, frac)
}

func formatWithCommas(n int64) string {
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		b.WriteString(s[i : i+3])
		if i+3 < len(s) {
			b.WriteByte(',')
		}
	}
	return b.String()
}

// ParseManualTransaction deterministically parses a short transaction message
// without an LLM. Examples:
//   - "coffee 15k"
//   - "-25000 groceries @Wallet #food #daily"
//   - "+5jt salary @Savings #income"
//   - "salary 5000000 to Savings"
//   - "groceries -25000 from Wallet tag:food"
//   - "coffee 15k yesterday"
//   - "coffee 15k date:2026-12-01"
func ParseManualTransaction(text, defaultCurrency string, accountNames []string, now time.Time) (ai.TransactionDraft, error) {
	working := strings.TrimSpace(text)
	if working == "" {
		return ai.TransactionDraft{}, fmt.Errorf("empty transaction text")
	}

	if defaultCurrency == "" {
		defaultCurrency = "IDR"
	}
	digits := currencyFractionDigits(defaultCurrency)

	// 1. Extract tags (#tag and tag:name).
	var tagNames []string
	seenTags := make(map[string]bool)
	addTag := func(raw string) {
		name := strings.TrimSpace(raw)
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if !seenTags[key] {
			seenTags[key] = true
			tagNames = append(tagNames, name)
		}
	}

	working = reTagHash.ReplaceAllStringFunc(working, func(m string) string {
		if sub := reTagHash.FindStringSubmatch(m); len(sub) == 2 {
			addTag(sub[1])
		}
		return " "
	})
	working = reTagPrefix.ReplaceAllStringFunc(working, func(m string) string {
		if sub := reTagPrefix.FindStringSubmatch(m); len(sub) == 2 {
			addTag(sub[1])
		}
		return " "
	})

	// 2. Extract date (date:YYYY-MM-DD or yesterday/kemarin).
	occurredAt := now.UTC().Format(time.RFC3339)
	if loc := reDateISO.FindStringSubmatchIndex(working); loc != nil {
		dateStr := working[loc[2]:loc[3]]
		if _, err := time.Parse("2006-01-02", dateStr); err != nil {
			return ai.TransactionDraft{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD", dateStr)
		}
		occurredAt = dateStr + "T12:00:00Z"
		working = working[:loc[0]] + " " + working[loc[1]:]
	} else if loc := reYesterday.FindStringIndex(working); loc != nil {
		y := now.UTC().AddDate(0, 0, -1).Format("2006-01-02")
		occurredAt = y + "T12:00:00Z"
		working = working[:loc[0]] + " " + working[loc[1]:]
	}

	// 3. Extract account (@"Account Name", @Known Account Name, @Account, or from/to <known account>).
	var accountName string
	sortedAccounts := make([]string, len(accountNames))
	copy(sortedAccounts, accountNames)
	sort.Slice(sortedAccounts, func(i, j int) bool {
		return len(sortedAccounts[i]) > len(sortedAccounts[j])
	})
	if loc := reQuotedAccount.FindStringSubmatchIndex(working); loc != nil {
		accountName = strings.TrimSpace(working[loc[2]:loc[3]])
		working = working[:loc[0]] + " " + working[loc[1]:]
	} else {
		for _, name := range sortedAccounts {
			trimmed := strings.TrimSpace(name)
			if trimmed == "" {
				continue
			}
			pat := regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(trimmed) + `(?:\s|$)`)
			if loc := pat.FindStringIndex(working); loc != nil {
				accountName = trimmed
				working = working[:loc[0]] + " " + working[loc[1]:]
				break
			}
		}
		if accountName == "" {
			if loc := reAccount.FindStringSubmatchIndex(working); loc != nil {
				accountName = strings.TrimSpace(working[loc[2]:loc[3]])
				working = working[:loc[0]] + " " + working[loc[1]:]
			} else if len(sortedAccounts) > 0 {
				for _, name := range sortedAccounts {
					trimmed := strings.TrimSpace(name)
					if trimmed == "" {
						continue
					}
					pat := regexp.MustCompile(`(?i)(?:^|\s)(?:from|to)\s+` + regexp.QuoteMeta(trimmed) + `(?:\s|$)`)
					if loc := pat.FindStringIndex(working); loc != nil {
						accountName = trimmed
						working = working[:loc[0]] + " " + working[loc[1]:]
						break
					}
				}
			}
		}
	}

	// 4. Tokenize remaining text and extract the first valid amount token.
	working = reSpaces.ReplaceAllString(strings.TrimSpace(working), " ")
	tokens := strings.Fields(working)

	foundAmount := false
	explicitSign := 0
	var amountMinor int64
	var descTokens []string

	for _, tok := range tokens {
		if !foundAmount {
			clean := strings.TrimRight(tok, ";,")
			if minor, sign, ok := parseAmountToken(clean, digits); ok {
				foundAmount = true
				amountMinor = minor
				explicitSign = sign
				continue
			}
		}
		descTokens = append(descTokens, tok)
	}

	if !foundAmount {
		return ai.TransactionDraft{}, fmt.Errorf("no valid amount found")
	}
	if amountMinor == 0 {
		return ai.TransactionDraft{}, fmt.Errorf("amount must not be zero")
	}

	// 5. Sign inference.
	if explicitSign < 0 {
		amountMinor = -absInt64(amountMinor)
	} else if explicitSign > 0 {
		amountMinor = absInt64(amountMinor)
	} else {
		isIncome := false
		for _, tok := range descTokens {
			clean := strings.ToLower(strings.Trim(tok, ".,!?;:()\"'"))
			if incomeKeywords[clean] {
				isIncome = true
				break
			}
		}
		if isIncome {
			amountMinor = absInt64(amountMinor)
		} else {
			amountMinor = -absInt64(amountMinor)
		}
	}

	desc := strings.Join(descTokens, " ")
	if desc == "" {
		if amountMinor > 0 {
			desc = "Income"
		} else {
			desc = "Expense"
		}
	}

	return ai.TransactionDraft{
		AccountName: accountName,
		AmountMinor: amountMinor,
		OccurredAt:  occurredAt,
		Description: desc,
		TagNames:    tagNames,
		Confidence:  1.0,
	}, nil
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func parseAmountToken(tok string, digits int) (int64, int, bool) {
	m := reAmountToken.FindStringSubmatch(tok)
	if m == nil {
		return 0, 0, false
	}

	sign := 0
	if m[1] == "-" {
		sign = -1
	} else if m[1] == "+" {
		sign = 1
	}

	numStr := m[2]
	suffix := strings.ToLower(m[3])

	scale := int64(1)
	for i := 0; i < digits; i++ {
		scale *= 10
	}

	var mult int64 = 1
	switch suffix {
	case "k", "rb", "ribu":
		mult = 1_000
	case "m", "jt", "juta":
		mult = 1_000_000
	}

	totalScale := scale * mult

	if mult > 1 {
		// With suffix multipliers (e.g. 15.5k, 15,5k, 1.5jt), treat dot or comma as decimal separator.
		normalized := strings.ReplaceAll(numStr, ",", ".")
		if strings.Count(normalized, ".") > 1 {
			return 0, 0, false
		}
		minor, ok := parseScaledDecimal(normalized, totalScale)
		return minor, sign, ok
	}

	if digits == 0 {
		// Zero-decimal currency: treat dots/commas as thousands separators when matching grouping.
		clean, ok := stripThousands(numStr)
		if !ok {
			return 0, 0, false
		}
		v, err := strconv.ParseInt(clean, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		return v, sign, true
	}

	// Decimal currency (e.g. IDR, USD): support dot-thousands (15.000, 1.500.000),
	// comma-thousands with decimal (1,234.50), decimal (12.50), or whole (15000).
	if strings.Contains(numStr, ".") && !strings.Contains(numStr, ",") {
		parts := strings.Split(numStr, ".")
		allThree := len(parts[0]) > 0
		for _, p := range parts[1:] {
			if len(p) != 3 {
				allThree = false
				break
			}
		}
		if allThree {
			v, err := strconv.ParseInt(strings.Join(parts, ""), 10, 64)
			if err != nil {
				return 0, 0, false
			}
			if v > math.MaxInt64/scale {
				return 0, 0, false
			}
			return v * scale, sign, true
		}
	}
	normalized := strings.ReplaceAll(numStr, ",", "")
	if strings.Count(normalized, ".") > 1 {
		return 0, 0, false
	}
	minor, ok := parseScaledDecimal(normalized, scale)
	return minor, sign, ok
}

func stripThousands(s string) (string, bool) {
	if !strings.ContainsAny(s, ".,") {
		return s, true
	}
	// Accept grouped thousands with dot or comma (e.g. 15.000, 1,500,000).
	if strings.Contains(s, ".") && !strings.Contains(s, ",") {
		parts := strings.Split(s, ".")
		if len(parts[0]) == 0 {
			return "", false
		}
		for _, p := range parts[1:] {
			if len(p) != 3 {
				return "", false
			}
		}
		return strings.Join(parts, ""), true
	}
	if strings.Contains(s, ",") && !strings.Contains(s, ".") {
		parts := strings.Split(s, ",")
		if len(parts[0]) == 0 {
			return "", false
		}
		for _, p := range parts[1:] {
			if len(p) != 3 {
				return "", false
			}
		}
		return strings.Join(parts, ""), true
	}
	return "", false
}

func parseScaledDecimal(s string, scale int64) (int64, bool) {
	parts := strings.SplitN(s, ".", 2)
	wholeStr := parts[0]
	if wholeStr == "" {
		return 0, false
	}
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil {
		return 0, false
	}
	if whole > math.MaxInt64/scale {
		return 0, false
	}
	result := whole * scale

	if len(parts) == 2 && parts[1] != "" {
		fracStr := parts[1]
		div := int64(1)
		for i := 0; i < len(fracStr); i++ {
			if fracStr[i] < '0' || fracStr[i] > '9' {
				return 0, false
			}
			div *= 10
		}
		frac, err := strconv.ParseInt(fracStr, 10, 64)
		if err != nil {
			return 0, false
		}
		// Reject precision finer than the scale represents.
		if (frac*scale)%div != 0 {
			return 0, false
		}
		add := (frac * scale) / div
		if result > math.MaxInt64-add {
			return 0, false
		}
		result += add
	}
	return result, true
}

// TransferDraft is the parsed representation of an account-to-account transfer.
type TransferDraft struct {
	FromAccountName string
	ToAccountName   string
	AmountMinor     int64
	OccurredAt      string
	Description     string
	Notes           string
}

// IsTransferIntent reports whether a plain text message explicitly starts a transfer.
func IsTransferIntent(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.HasPrefix(lower, "transfer ") || strings.HasPrefix(lower, "tf ")
}

// ParseManualTransfer deterministically parses an account-to-account transfer.
// Examples:
//   - "500k from Wallet to Savings"
//   - "1.5jt dari Bank BCA ke Credit Card bayar tagihan"
//   - "@Wallet -> @Savings 250k"
//   - `@"Bank BCA" -> @"Credit Card" 500k date:2026-12-01`
//   - "500k @Wallet @Savings"
func ParseManualTransfer(text, defaultCurrency string, accountNames []string, now time.Time) (TransferDraft, error) {
	working := strings.TrimSpace(text)
	if working == "" {
		return TransferDraft{}, fmt.Errorf("empty transfer text")
	}

	if defaultCurrency == "" {
		defaultCurrency = "IDR"
	}
	digits := currencyFractionDigits(defaultCurrency)

	// 1. Extract optional date (date:YYYY-MM-DD or yesterday/kemarin).
	occurredAt := now.UTC().Format(time.RFC3339)
	if loc := reDateISO.FindStringSubmatchIndex(working); loc != nil {
		dateStr := working[loc[2]:loc[3]]
		if _, err := time.Parse("2006-01-02", dateStr); err != nil {
			return TransferDraft{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD", dateStr)
		}
		occurredAt = dateStr + "T12:00:00Z"
		working = working[:loc[0]] + " " + working[loc[1]:]
	} else if loc := reYesterday.FindStringIndex(working); loc != nil {
		y := now.UTC().AddDate(0, 0, -1).Format("2006-01-02")
		occurredAt = y + "T12:00:00Z"
		working = working[:loc[0]] + " " + working[loc[1]:]
	}

	working = reSpaces.ReplaceAllString(strings.TrimSpace(working), " ")

	sortedAccounts := make([]string, 0, len(accountNames))
	for _, a := range accountNames {
		if t := strings.TrimSpace(a); t != "" {
			sortedAccounts = append(sortedAccounts, t)
		}
	}
	sort.Slice(sortedAccounts, func(i, j int) bool {
		return len(sortedAccounts[i]) > len(sortedAccounts[j])
	})

	fromAcc, toAcc, remaining, ok := extractTransferAccounts(working, sortedAccounts)
	if !ok || fromAcc == "" || toAcc == "" {
		return TransferDraft{}, fmt.Errorf("specify both source and destination accounts (e.g. 500k from Wallet to Savings)")
	}
	if strings.EqualFold(fromAcc, toAcc) {
		return TransferDraft{}, fmt.Errorf("source and destination accounts must differ")
	}

	// 2. Extract the first valid positive amount token.
	remaining = reSpaces.ReplaceAllString(strings.TrimSpace(remaining), " ")
	tokens := strings.Fields(remaining)

	foundAmount := false
	var amountMinor int64
	var descTokens []string
	for _, tok := range tokens {
		if !foundAmount {
			clean := strings.TrimRight(tok, ";,")
			if minor, sign, aok := parseAmountToken(clean, digits); aok {
				if sign < 0 {
					return TransferDraft{}, fmt.Errorf("transfer amount must be positive")
				}
				foundAmount = true
				amountMinor = minor
				continue
			}
		}
		descTokens = append(descTokens, tok)
	}
	if !foundAmount {
		return TransferDraft{}, fmt.Errorf("no valid amount found")
	}
	if amountMinor <= 0 {
		return TransferDraft{}, fmt.Errorf("transfer amount must be greater than zero")
	}

	desc := strings.Join(descTokens, " ")
	if desc == "" {
		desc = "Transfer"
	}

	return TransferDraft{
		FromAccountName: fromAcc,
		ToAccountName:   toAcc,
		AmountMinor:     amountMinor,
		OccurredAt:      occurredAt,
		Description:     desc,
	}, nil
}

// matchAccountAt tries to match an account specification at the start of s.
// Returns (accountName, rest, ok).
func matchAccountAt(s string, sortedAccounts []string, requireAt bool) (string, string, bool) {
	s = strings.TrimLeft(s, " ")
	if s == "" {
		return "", "", false
	}
	// @"Account Name"
	if strings.HasPrefix(s, `@"`) {
		if end := strings.IndexByte(s[2:], '"'); end != -1 {
			name := strings.TrimSpace(s[2 : 2+end])
			if name != "" {
				return name, s[2+end+1:], true
			}
		}
	}
	// "Account Name"
	if !requireAt && strings.HasPrefix(s, `"`) {
		if end := strings.IndexByte(s[1:], '"'); end != -1 {
			name := strings.TrimSpace(s[1 : 1+end])
			if name != "" {
				return name, s[1+end+1:], true
			}
		}
	}
	// @Known Account Name (longest first)
	if strings.HasPrefix(s, "@") {
		after := s[1:]
		for _, known := range sortedAccounts {
			if len(after) >= len(known) && strings.EqualFold(after[:len(known)], known) {
				if len(after) == len(known) || after[len(known)] == ' ' || strings.HasPrefix(after[len(known):], "->") || strings.HasPrefix(after[len(known):], "→") {
					return known, after[len(known):], true
				}
			}
		}
		// @single-word
		if loc := reAccount.FindStringSubmatchIndex(s); loc != nil && loc[0] == 0 {
			name := strings.TrimSpace(s[loc[2]:loc[3]])
			if name != "" {
				return name, s[loc[1]:], true
			}
		}
		return "", "", false
	}
	if requireAt {
		return "", "", false
	}
	// Known Account Name without @ (longest first)
	for _, known := range sortedAccounts {
		if len(s) >= len(known) && strings.EqualFold(s[:len(known)], known) {
			if len(s) == len(known) || s[len(known)] == ' ' || strings.HasPrefix(s[len(known):], "->") || strings.HasPrefix(s[len(known):], "→") {
				return known, s[len(known):], true
			}
		}
	}
	// Single non-whitespace token (excluding separators and pure arrows)
	end := strings.IndexByte(s, ' ')
	tok := s
	rest := ""
	if end != -1 {
		tok = s[:end]
		rest = s[end:]
	}
	lower := strings.ToLower(tok)
	if tok == "" || tok == "->" || tok == "→" || lower == "to" || lower == "ke" || lower == "from" || lower == "dari" {
		return "", "", false
	}
	return tok, rest, true
}

func consumeTransferSep(s string) (string, bool) {
	trimmed := strings.TrimLeft(s, " ")
	for _, sym := range []string{"->", "→"} {
		if strings.HasPrefix(trimmed, sym) {
			return trimmed[len(sym):], true
		}
	}
	lower := strings.ToLower(trimmed)
	for _, kw := range []string{"to ", "ke "} {
		if strings.HasPrefix(lower, kw) {
			return trimmed[len(kw):], true
		}
	}
	return "", false
}

func extractTransferAccounts(text string, sortedAccounts []string) (string, string, string, bool) {
	// Strategy 1: explicit "from|dari <A> (to|ke|->|→) <B>"
	for i := 0; i < len(text); i++ {
		if i > 0 && text[i-1] != ' ' {
			continue
		}
		lower := strings.ToLower(text[i:])
		prefixLen := 0
		if strings.HasPrefix(lower, "from ") {
			prefixLen = 5
		} else if strings.HasPrefix(lower, "dari ") {
			prefixLen = 5
		}
		if prefixLen == 0 {
			continue
		}
		fromAcc, afterFrom, ok := matchAccountAt(text[i+prefixLen:], sortedAccounts, false)
		if !ok {
			continue
		}
		afterSep, sepOK := consumeTransferSep(afterFrom)
		if !sepOK {
			continue
		}
		toAcc, afterTo, ok2 := matchAccountAt(afterSep, sortedAccounts, false)
		if !ok2 {
			continue
		}
		remaining := text[:i] + " " + afterTo
		return fromAcc, toAcc, remaining, true
	}

	// Strategy 2: explicit arrow "<A> (->|→) <B>"
	for _, arrow := range []string{"->", "→"} {
		idx := strings.Index(text, arrow)
		if idx == -1 {
			continue
		}
		left := strings.TrimRight(text[:idx], " ")
		right := strings.TrimLeft(text[idx+len(arrow):], " ")
		toAcc, afterTo, ok2 := matchAccountAt(right, sortedAccounts, false)
		if !ok2 {
			continue
		}
		fromAcc, beforeFrom, ok1 := matchAccountSuffix(left, sortedAccounts)
		if !ok1 {
			continue
		}
		remaining := beforeFrom + " " + afterTo
		return fromAcc, toAcc, remaining, true
	}

	// Strategy 3: two @ mentions in sequence (optionally separated by to/ke)
	firstAt := strings.IndexByte(text, '@')
	if firstAt != -1 {
		fromAcc, afterFrom, ok1 := matchAccountAt(text[firstAt:], sortedAccounts, true)
		if ok1 {
			search := afterFrom
			if afterSep, sepOK := consumeTransferSep(afterFrom); sepOK {
				search = afterSep
			}
			nextTrim := strings.TrimLeft(search, " ")
			if strings.HasPrefix(nextTrim, "@") {
				toAcc, afterTo, ok2 := matchAccountAt(nextTrim, sortedAccounts, true)
				if ok2 {
					remaining := text[:firstAt] + " " + afterTo
					return fromAcc, toAcc, remaining, true
				}
			}
		}
	}

	// Strategy 4: "<KnownA> (to|ke) <KnownB>"
	for _, known := range sortedAccounts {
		for i := 0; i < len(text); i++ {
			if i > 0 && text[i-1] != ' ' {
				continue
			}
			if len(text[i:]) < len(known) || !strings.EqualFold(text[i:i+len(known)], known) {
				continue
			}
			afterKnown := text[i+len(known):]
			if afterKnown != "" && afterKnown[0] != ' ' {
				continue
			}
			afterSep, sepOK := consumeTransferSep(afterKnown)
			if !sepOK {
				continue
			}
			trimmedRight := strings.TrimLeft(afterSep, " ")
			for _, knownTo := range sortedAccounts {
				if strings.EqualFold(knownTo, known) {
					continue
				}
				if len(trimmedRight) >= len(knownTo) && strings.EqualFold(trimmedRight[:len(knownTo)], knownTo) {
					endRest := trimmedRight[len(knownTo):]
					if endRest == "" || endRest[0] == ' ' {
						remaining := text[:i] + " " + endRest
						return known, knownTo, remaining, true
					}
				}
			}
		}
	}

	return "", "", "", false
}

func matchAccountSuffix(left string, sortedAccounts []string) (string, string, bool) {
	left = strings.TrimRight(left, " ")
	if left == "" {
		return "", "", false
	}
	// Trailing @"Account Name" or "Account Name"
	if strings.HasSuffix(left, `"`) {
		if start := strings.LastIndexByte(left[:len(left)-1], '"'); start != -1 {
			name := strings.TrimSpace(left[start+1 : len(left)-1])
			cut := start
			if cut > 0 && left[cut-1] == '@' {
				cut--
			}
			if name != "" && (cut == 0 || left[cut-1] == ' ') {
				return name, left[:cut], true
			}
		}
	}
	// Trailing known account (with or without @), longest first.
	for _, known := range sortedAccounts {
		if len(left) >= len(known) && strings.EqualFold(left[len(left)-len(known):], known) {
			cut := len(left) - len(known)
			if cut > 0 && left[cut-1] == '@' {
				cut--
			}
			if cut == 0 || left[cut-1] == ' ' {
				return known, left[:cut], true
			}
		}
	}
	// Single trailing word (with optional @).
	start := strings.LastIndexByte(left, ' ')
	tok := left
	before := ""
	if start != -1 {
		tok = left[start+1:]
		before = left[:start]
	}
	tok = strings.TrimPrefix(tok, "@")
	if tok == "" {
		return "", "", false
	}
	return tok, before, true
}
