package workspaces

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TelegramLink maps a Telegram numeric user ID to an app user and active workspace.
type TelegramLink struct {
	TelegramUserID      int64       `json:"telegram_user_id"`
	UserID              string      `json:"user_id"`
	TailscaleLogin      string      `json:"tailscale_login"`
	ActiveWorkspaceID   string      `json:"active_workspace_id"`
	ActiveWorkspaceName string      `json:"active_workspace_name"`
	Label               string      `json:"label"`
	CreatedAt           string      `json:"created_at"`
	UpdatedAt           string      `json:"updated_at"`
	Workspaces          []Workspace `json:"workspaces"`
}

// HasAnyTelegramLinks reports whether at least one Telegram user mapping exists.
func (s *Service) HasAnyTelegramLinks(ctx context.Context) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM telegram_links`).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ListTelegramLinks returns all Telegram-to-Tailscale user mappings with each user's workspaces.
func (s *Service) ListTelegramLinks(ctx context.Context) ([]TelegramLink, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT tl.telegram_user_id, tl.user_id, COALESCE(u.tailscale_login, u.display_name, ''),
		       COALESCE(tl.active_workspace_id, ''), COALESCE(w.name, ''),
		       tl.label, tl.created_at, tl.updated_at
		FROM telegram_links tl
		JOIN users u ON u.id = tl.user_id
		LEFT JOIN workspaces w ON w.id = tl.active_workspace_id
		ORDER BY tl.created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []TelegramLink{}
	for rows.Next() {
		var l TelegramLink
		if err := rows.Scan(
			&l.TelegramUserID, &l.UserID, &l.TailscaleLogin,
			&l.ActiveWorkspaceID, &l.ActiveWorkspaceName,
			&l.Label, &l.CreatedAt, &l.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	for i := range out {
		ws, err := s.ListByUser(ctx, out[i].UserID)
		if err != nil {
			return nil, err
		}
		out[i].Workspaces = ws
	}
	return out, nil
}

// GetTelegramLink returns the mapping for a Telegram user ID.
func (s *Service) GetTelegramLink(ctx context.Context, telegramUserID int64) (TelegramLink, error) {
	var l TelegramLink
	err := s.db.QueryRowContext(ctx, `
		SELECT tl.telegram_user_id, tl.user_id, COALESCE(u.tailscale_login, u.display_name, ''),
		       COALESCE(tl.active_workspace_id, ''), COALESCE(w.name, ''),
		       tl.label, tl.created_at, tl.updated_at
		FROM telegram_links tl
		JOIN users u ON u.id = tl.user_id
		LEFT JOIN workspaces w ON w.id = tl.active_workspace_id
		WHERE tl.telegram_user_id = ?`, telegramUserID).Scan(
		&l.TelegramUserID, &l.UserID, &l.TailscaleLogin,
		&l.ActiveWorkspaceID, &l.ActiveWorkspaceName,
		&l.Label, &l.CreatedAt, &l.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return TelegramLink{}, ErrNotFound
	}
	if err != nil {
		return TelegramLink{}, err
	}
	ws, err := s.ListByUser(ctx, l.UserID)
	if err != nil {
		return TelegramLink{}, err
	}
	l.Workspaces = ws
	return l, nil
}

// UpsertTelegramLink creates or updates a Telegram user mapping.
func (s *Service) UpsertTelegramLink(ctx context.Context, telegramUserID int64, userID, activeWorkspaceID, label string) (TelegramLink, error) {
	if telegramUserID == 0 {
		return TelegramLink{}, fmt.Errorf("telegram_user_id is required")
	}
	if strings.TrimSpace(userID) == "" {
		return TelegramLink{}, fmt.Errorf("user_id is required")
	}
	wsID := strings.TrimSpace(activeWorkspaceID)
	if wsID != "" {
		ok, err := s.HasMembership(ctx, userID, wsID)
		if err != nil {
			return TelegramLink{}, err
		}
		if !ok {
			return TelegramLink{}, ErrForbidden
		}
	} else {
		wsList, err := s.ListByUser(ctx, userID)
		if err != nil {
			return TelegramLink{}, err
		}
		if len(wsList) > 0 {
			wsID = wsList[0].ID
		}
	}

	var activeArg any
	if wsID != "" {
		activeArg = wsID
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_links (telegram_user_id, user_id, active_workspace_id, label, created_at, updated_at)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(telegram_user_id) DO UPDATE SET
			user_id = excluded.user_id,
			active_workspace_id = excluded.active_workspace_id,
			label = excluded.label,
			updated_at = excluded.updated_at`,
		telegramUserID, userID, activeArg, strings.TrimSpace(label), now, now)
	if err != nil {
		return TelegramLink{}, err
	}
	return s.GetTelegramLink(ctx, telegramUserID)
}

// SetTelegramActiveWorkspace updates the active workspace for a linked Telegram user.
func (s *Service) SetTelegramActiveWorkspace(ctx context.Context, telegramUserID int64, workspaceID string) error {
	link, err := s.GetTelegramLink(ctx, telegramUserID)
	if err != nil {
		return err
	}
	ok, err := s.HasMembership(ctx, link.UserID, workspaceID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = s.db.ExecContext(ctx, `
		UPDATE telegram_links SET active_workspace_id = ?, updated_at = ? WHERE telegram_user_id = ?`,
		workspaceID, now, telegramUserID)
	return err
}

// DeleteTelegramLink removes a Telegram user mapping.
func (s *Service) DeleteTelegramLink(ctx context.Context, telegramUserID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM telegram_links WHERE telegram_user_id = ?`, telegramUserID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
