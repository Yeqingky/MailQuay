-- +goose Up
ALTER TABLE outbox ADD COLUMN submission text NOT NULL DEFAULT 'ready'
    CHECK (submission IN ('ready', 'uncertain', 'accepted'));
UPDATE outbox SET submission = 'uncertain' WHERE status = 'sending';
UPDATE outbox SET submission = 'accepted' WHERE status IN ('sent','copy_failed');

-- +goose Down
UPDATE outbox SET status = CASE WHEN submission = 'accepted' THEN 'copy_failed' ELSE 'failed' END,
    lease_until = NULL WHERE status = 'sending' AND submission <> 'ready';
ALTER TABLE outbox DROP COLUMN submission;
