-- +goose Up
-- Recheck historical gaps once before trusting the new checkpoint.
UPDATE mailboxes SET uidnext=NULL WHERE uidnext IS NOT NULL;

-- +goose Down
-- The next successful SELECT rebuilds this derived value on either version.
SELECT 1;
