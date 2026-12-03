-- +goose Up
CREATE INDEX messages_account_header_normalized_idx
ON messages (account_id, lower(trim(both '<>' from message_id_header)))
WHERE message_id_header <> '';

-- +goose Down
DROP INDEX messages_account_header_normalized_idx;
