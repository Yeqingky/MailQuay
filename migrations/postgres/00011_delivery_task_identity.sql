-- +goose Up
DROP INDEX tasks_active_key;
CREATE UNIQUE INDEX tasks_active_key ON tasks(type,account_id)
    WHERE status IN ('pending','running') AND type <> 'outbox_send';

-- +goose Down
DROP INDEX tasks_active_key;
-- Older clients can show only one active send per account. Keep the most
-- recent task visible. Delivery state remains in the outbox.
WITH ranked AS (
    SELECT id, row_number() OVER (PARTITION BY account_id ORDER BY updated_at DESC, id DESC) AS position
    FROM tasks WHERE type='outbox_send' AND status IN ('pending','running')
)
UPDATE tasks SET status='cancelled', completed_at=now(), updated_at=now()
WHERE id IN (SELECT id FROM ranked WHERE position>1);
CREATE UNIQUE INDEX tasks_active_key ON tasks(type,account_id) WHERE status IN ('pending','running');
