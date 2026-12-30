-- +goose Up
-- +goose StatementBegin
CREATE TABLE telegram_links (
    telegram_user_id INTEGER PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    active_workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL,
    label TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_telegram_links_user ON telegram_links(user_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_telegram_links_user;
DROP TABLE IF EXISTS telegram_links;
-- +goose StatementEnd
