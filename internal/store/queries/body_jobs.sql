-- name: EnqueueBodies :exec
INSERT INTO body_jobs(message_id,account_id)
SELECT m.id,m.account_id FROM messages m JOIN accounts a ON a.id=m.account_id
WHERE m.id=ANY(sqlc.arg(ids)::uuid[]) AND (m.body_state='missing' OR m.local_flag) AND a.deleted_at IS NULL
ON CONFLICT DO NOTHING;

-- name: RequeueAccountBodies :exec
INSERT INTO body_jobs(message_id,account_id)
SELECT id,account_id FROM messages WHERE messages.account_id=$1 AND uid IS NOT NULL
 AND (body_state='missing' OR (sqlc.arg(include_attachments)::boolean AND attachments_state='missing'))
ON CONFLICT DO NOTHING;

-- name: ClaimBody :one
UPDATE body_jobs SET available_at=now()+interval '3 minutes', attempts=attempts+1
WHERE message_id=(
    SELECT j.message_id FROM accounts a
    CROSS JOIN LATERAL (
        SELECT b.message_id FROM body_jobs b JOIN messages m ON m.id=b.message_id
        WHERE b.account_id=a.id AND b.available_at<=now() AND (m.local_flag OR (a.sync_enabled AND a.download_scope <> 'headers'))
        ORDER BY b.available_at,b.message_id LIMIT 1 FOR UPDATE OF b SKIP LOCKED
    ) j
    WHERE a.deleted_at IS NULL
      AND NOT (a.id=ANY(sqlc.arg(busy)::uuid[]))
    ORDER BY a.id<=sqlc.arg(cursor_id)::uuid, a.id LIMIT 1
) RETURNING *;

-- name: FinishBody :exec
DELETE FROM body_jobs WHERE message_id=$1 AND attempts=$2;

-- name: RetryBody :exec
UPDATE body_jobs SET available_at=$3 WHERE message_id=$1 AND attempts=$2;

-- name: DeleteAccountBodyJobs :exec
DELETE FROM body_jobs WHERE account_id=$1;
