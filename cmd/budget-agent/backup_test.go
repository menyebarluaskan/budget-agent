package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"budget-agent/internal/accounts"
	"budget-agent/internal/db"
)

func TestBackupDatabaseAndPrune(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "budget.db")
	dest := filepath.Join(dir, "backups")

	database, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	if err := db.Migrate(database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	if err := accounts.EnsureDefaultWorkspace(ctx, database); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	asvc := accounts.NewService(database)
	created, err := asvc.Create(ctx, accounts.CreateInput{
		WorkspaceID:         "default",
		Name:                "Main Wallet",
		Type:                "wallet",
		Currency:            "IDR",
		OpeningBalanceMinor: 250000,
	})
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	if err := os.MkdirAll(dest, 0755); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	unrelated := filepath.Join(dest, "notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep me"), 0644); err != nil {
		t.Fatalf("write unrelated: %v", err)
	}

	t0 := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	if _, pruned, err := backupDatabase(dbPath, dest, 2, t0); err != nil {
		t.Fatalf("backup 1: %v", err)
	} else if pruned != 0 {
		t.Fatalf("backup 1 pruned = %d, want 0", pruned)
	}

	if _, pruned, err := backupDatabase(dbPath, dest, 2, t0.Add(24*time.Hour)); err != nil {
		t.Fatalf("backup 2: %v", err)
	} else if pruned != 0 {
		t.Fatalf("backup 2 pruned = %d, want 0", pruned)
	}

	latest, pruned, err := backupDatabase(dbPath, dest, 2, t0.Add(48*time.Hour))
	if err != nil {
		t.Fatalf("backup 3: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("backup 3 pruned = %d, want 1", pruned)
	}

	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 3 {
		t.Fatalf("dest entries = %v, want 2 backups + notes.txt", names)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "budget-20261228T030000Z.db")); !os.IsNotExist(err) {
		t.Fatalf("oldest backup should have been pruned, err=%v", err)
	}

	// Verify restored DB integrity and data.
	bk, err := sql.Open("sqlite", latest)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer bk.Close()

	var integrity string
	if err := bk.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatalf("integrity check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("integrity = %q, want ok", integrity)
	}

	var gotName string
	if err := bk.QueryRow("SELECT name FROM accounts WHERE id = ?", created.ID).Scan(&gotName); err != nil {
		t.Fatalf("query restored account: %v", err)
	}
	if gotName != "Main Wallet" {
		t.Fatalf("restored account name = %q, want Main Wallet", gotName)
	}
}
