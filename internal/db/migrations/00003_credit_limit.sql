-- +goose Up
-- +goose StatementBegin
ALTER TABLE accounts ADD COLUMN credit_limit_minor INTEGER;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE accounts DROP COLUMN credit_limit_minor;
-- +goose StatementEnd
