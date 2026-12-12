-- +goose Up
CREATE TABLE body_jobs (
    message_id uuid PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
    account_id uuid NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    available_at timestamptz NOT NULL DEFAULT now(),
    attempts integer NOT NULL DEFAULT 0
);
CREATE INDEX body_jobs_due ON body_jobs(account_id,available_at,message_id);
INSERT INTO body_jobs(message_id,account_id)
SELECT m.id,m.account_id FROM messages m JOIN accounts a ON a.id=m.account_id
WHERE m.uid IS NOT NULL AND m.body_state='missing' AND a.download_scope <> 'headers';

-- +goose Down
DROP TABLE body_jobs;
