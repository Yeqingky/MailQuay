-- +goose Up
ALTER TABLE messages ADD COLUMN body_sha256 text NOT NULL DEFAULT '';

-- +goose Down
UPDATE messages SET body_state='missing' WHERE body_sha256<>'' AND raw_sha256='';
ALTER TABLE messages DROP COLUMN body_sha256;
