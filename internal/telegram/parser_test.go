package telegram

import (
	"reflect"
	"testing"
	"time"
)

func TestFormatMoney(t *testing.T) {
	cases := []struct {
		minor    int64
		currency string
		signed   bool
		want     string
	}{
		{-1500000, "IDR", true, "-IDR 15,000.00"},
		{500000000, "IDR", true, "+IDR 5,000,000.00"},
		{1500000, "IDR", false, "IDR 15,000.00"},
		{0, "IDR", true, "IDR 0.00"},
		{-1250, "USD", true, "-USD 12.50"},
		{123456, "USD", true, "+USD 1,234.56"},
		{500, "JPY", false, "JPY 500"},
	}
	for _, tc := range cases {
		if got := formatMoney(tc.minor, tc.currency, tc.signed); got != tc.want {
			t.Errorf("formatMoney(%d, %q, %v) = %q, want %q", tc.minor, tc.currency, tc.signed, got, tc.want)
		}
	}
}

func TestParseManualTransaction(t *testing.T) {
	now := time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC)
	accountNames := []string{"Wallet", "Savings", "Bank BCA"}

	cases := []struct {
		name     string
		text     string
		currency string
		wantAmt  int64
		wantDesc string
		wantAcc  string
		wantTags []string
		wantDate string
		wantErr  bool
	}{
		{
			name:     "plain expense IDR",
			text:     "coffee 15000",
			currency: "IDR",
			wantAmt:  -1500000,
			wantDesc: "coffee",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "k suffix",
			text:     "kopi 15k",
			currency: "IDR",
			wantAmt:  -1500000,
			wantDesc: "kopi",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "decimal rb suffix",
			text:     "makan 25.5rb",
			currency: "IDR",
			wantAmt:  -2550000,
			wantDesc: "makan",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "dot thousands IDR",
			text:     "nasi 15.000",
			currency: "IDR",
			wantAmt:  -1500000,
			wantDesc: "nasi",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "multi-group dot thousands IDR",
			text:     "rent 1.500.000",
			currency: "IDR",
			wantAmt:  -150000000,
			wantDesc: "rent",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "positive jt income",
			text:     "+5jt salary",
			currency: "IDR",
			wantAmt:  500000000,
			wantDesc: "salary",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "inferred income with to Account",
			text:     "salary 5000000 to Savings",
			currency: "IDR",
			wantAmt:  500000000,
			wantDesc: "salary",
			wantAcc:  "Savings",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "negative with @account and multiple #tags",
			text:     "-25000 groceries @Wallet #food #daily",
			currency: "IDR",
			wantAmt:  -2500000,
			wantDesc: "groceries",
			wantAcc:  "Wallet",
			wantTags: []string{"food", "daily"},
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "quoted multi-word account",
			text:     `lunch 35k @"Bank BCA" #food`,
			currency: "IDR",
			wantAmt:  -3500000,
			wantDesc: "lunch",
			wantAcc:  "Bank BCA",
			wantTags: []string{"food"},
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "unquoted multi-word account",
			text:     `lunch 35k @Bank BCA #food`,
			currency: "IDR",
			wantAmt:  -3500000,
			wantDesc: "lunch",
			wantAcc:  "Bank BCA",
			wantTags: []string{"food"},
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "from Account and tag prefix",
			text:     "groceries -25000 from Wallet tag:food",
			currency: "IDR",
			wantAmt:  -2500000,
			wantDesc: "groceries",
			wantAcc:  "Wallet",
			wantTags: []string{"food"},
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "USD decimal amount",
			text:     "lunch 12.50",
			currency: "USD",
			wantAmt:  -1250,
			wantDesc: "lunch",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "JPY zero-decimal amount",
			text:     "ramen 1200",
			currency: "JPY",
			wantAmt:  -1200,
			wantDesc: "ramen",
			wantDate: "2026-12-30T13:00:00Z",
		},
		{
			name:     "yesterday keyword",
			text:     "coffee 15k yesterday",
			currency: "IDR",
			wantAmt:  -1500000,
			wantDesc: "coffee",
			wantDate: "2026-12-29T12:00:00Z",
		},
		{
			name:     "kemarin keyword",
			text:     "kopi 15k kemarin",
			currency: "IDR",
			wantAmt:  -1500000,
			wantDesc: "kopi",
			wantDate: "2026-12-29T12:00:00Z",
		},
		{
			name:     "explicit date",
			text:     "coffee 15k date:2026-12-01",
			currency: "IDR",
			wantAmt:  -1500000,
			wantDesc: "coffee",
			wantDate: "2026-12-01T12:00:00Z",
		},
		{
			name:     "missing amount",
			text:     "coffee at starbucks",
			currency: "IDR",
			wantErr:  true,
		},
		{
			name:     "zero amount",
			text:     "coffee 0",
			currency: "IDR",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseManualTransaction(tc.text, tc.currency, accountNames, now)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.text, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.text, err)
			}
			if got.AmountMinor != tc.wantAmt {
				t.Errorf("AmountMinor = %d, want %d", got.AmountMinor, tc.wantAmt)
			}
			if got.Description != tc.wantDesc {
				t.Errorf("Description = %q, want %q", got.Description, tc.wantDesc)
			}
			if got.AccountName != tc.wantAcc {
				t.Errorf("AccountName = %q, want %q", got.AccountName, tc.wantAcc)
			}
			if !reflect.DeepEqual(got.TagNames, tc.wantTags) {
				t.Errorf("TagNames = %v, want %v", got.TagNames, tc.wantTags)
			}
			if got.OccurredAt != tc.wantDate {
				t.Errorf("OccurredAt = %q, want %q", got.OccurredAt, tc.wantDate)
			}
		})
	}
}

func TestParseManualTransfer(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	accountNames := []string{"Wallet", "Savings", "Bank BCA", "Credit Card"}

	if !IsTransferIntent("transfer 500k from Wallet to Savings") || !IsTransferIntent("TF @Wallet -> @Savings 100k") {
		t.Fatal("expected IsTransferIntent to match transfer/tf prefixes")
	}
	if IsTransferIntent("coffee 15k") {
		t.Fatal("expected IsTransferIntent to be false for normal expense")
	}

	cases := []struct {
		name     string
		text     string
		currency string
		wantFrom string
		wantTo   string
		wantAmt  int64
		wantDesc string
		wantDate string
		wantErr  bool
	}{
		{
			name:     "from to English",
			text:     "500k from Wallet to Savings",
			currency: "IDR",
			wantFrom: "Wallet",
			wantTo:   "Savings",
			wantAmt:  50000000,
			wantDesc: "Transfer",
			wantDate: "2027-01-01T10:00:00Z",
		},
		{
			name:     "dari ke Indonesian multi-word with description",
			text:     "1.5jt dari Bank BCA ke Credit Card bayar tagihan",
			currency: "IDR",
			wantFrom: "Bank BCA",
			wantTo:   "Credit Card",
			wantAmt:  150000000,
			wantDesc: "bayar tagihan",
			wantDate: "2027-01-01T10:00:00Z",
		},
		{
			name:     "arrow with @ accounts",
			text:     "@Wallet -> @Savings 250k",
			currency: "IDR",
			wantFrom: "Wallet",
			wantTo:   "Savings",
			wantAmt:  25000000,
			wantDesc: "Transfer",
			wantDate: "2027-01-01T10:00:00Z",
		},
		{
			name:     "quoted multi-word accounts with arrow and date",
			text:     `@"Bank BCA" -> @"Credit Card" 500.000 date:2026-12-25`,
			currency: "IDR",
			wantFrom: "Bank BCA",
			wantTo:   "Credit Card",
			wantAmt:  50000000,
			wantDesc: "Transfer",
			wantDate: "2026-12-25T12:00:00Z",
		},
		{
			name:     "two @ mentions with yesterday",
			text:     "500rb @Wallet @Savings yesterday",
			currency: "IDR",
			wantFrom: "Wallet",
			wantTo:   "Savings",
			wantAmt:  50000000,
			wantDesc: "Transfer",
			wantDate: "2026-12-31T12:00:00Z",
		},
		{
			name:     "known accounts without @ or from",
			text:     "Bank BCA to Wallet 100k",
			currency: "IDR",
			wantFrom: "Bank BCA",
			wantTo:   "Wallet",
			wantAmt:  10000000,
			wantDesc: "Transfer",
			wantDate: "2027-01-01T10:00:00Z",
		},
		{
			name:     "same account rejected",
			text:     "100k from Wallet to Wallet",
			currency: "IDR",
			wantErr:  true,
		},
		{
			name:     "missing destination rejected",
			text:     "100k from Wallet",
			currency: "IDR",
			wantErr:  true,
		},
		{
			name:     "missing amount rejected",
			text:     "from Wallet to Savings",
			currency: "IDR",
			wantErr:  true,
		},
		{
			name:     "zero amount rejected",
			text:     "0 from Wallet to Savings",
			currency: "IDR",
			wantErr:  true,
		},
		{
			name:     "negative amount rejected",
			text:     "-50k from Wallet to Savings",
			currency: "IDR",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseManualTransfer(tc.text, tc.currency, accountNames, now)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.text, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.text, err)
			}
			if got.FromAccountName != tc.wantFrom || got.ToAccountName != tc.wantTo {
				t.Errorf("accounts = (%q -> %q), want (%q -> %q)", got.FromAccountName, got.ToAccountName, tc.wantFrom, tc.wantTo)
			}
			if got.AmountMinor != tc.wantAmt {
				t.Errorf("AmountMinor = %d, want %d", got.AmountMinor, tc.wantAmt)
			}
			if got.Description != tc.wantDesc {
				t.Errorf("Description = %q, want %q", got.Description, tc.wantDesc)
			}
			if got.OccurredAt != tc.wantDate {
				t.Errorf("OccurredAt = %q, want %q", got.OccurredAt, tc.wantDate)
			}
		})
	}
}
