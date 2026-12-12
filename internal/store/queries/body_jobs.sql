-- name: EnqueueBodies :exec
INSERT INTO body_jobs(message_id,account_id)
SELECT m.id,m.account_id FROM messages m JOIN accounts a ON a.id=m.account_id
WHERE m.id=ANY(sqlc.arg(ids)::uuid[]) AND (m.body_state='missing' OR m.local_flag) AND a.deleted_at IS NULL
ON CONFLICT DO NOTHING;

-- name: RequeueAccountBodies :exec
INSERT INTO body_jobs(message_id,account_id)
SELECT m.id,m.account_id FROM messages m JOIN mailboxes mb ON m.mailbox_id=mb.id
WHERE m.account_id=$1 AND NOT mb.local_only AND m.preserved_at IS NULL AND (m.uid IS NOT NULL OR m.pop3_uidl IS NOT NULL)
 AND (body_state='missing' OR (sqlc.arg(include_attachments)::boolean AND attachments_state='missing'))
ON CONFLICT (message_id) DO UPDATE SET available_at=now(), attempts=body_jobs.attempts+1;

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

-- name: FinishBody :execrows
WITH finished AS (
    DELETE FROM body_jobs WHERE message_id=$1 AND attempts=$2 RETURNING message_id
)
UPDATE tasks SET status='completed',done=total,error='',completed_at=now(),updated_at=now()
WHERE type='mark_cache' AND id IN (SELECT message_id FROM finished) AND status='failed';

-- name: RetryBody :exec
UPDATE body_jobs SET available_at=$3 WHERE message_id=$1 AND attempts=$2;

-- name: DeleteAccountBodyJobs :exec
DELETE FROM body_jobs WHERE account_id=$1;

-- name: QueueMarkedBody :exec
INSERT INTO body_jobs(message_id,account_id)
SELECT id,account_id FROM messages WHERE id=$1 AND local_flag
ON CONFLICT (message_id) DO UPDATE SET available_at=now(), attempts=body_jobs.attempts+1;

-- name: RetryMarkedBody :execrows
UPDATE body_jobs b SET available_at=now(), attempts=b.attempts+1
FROM messages m JOIN accounts a ON m.account_id=a.id
WHERE b.message_id=$1 AND m.id=b.message_id AND m.local_flag AND a.deleted_at IS NULL;

-- name: FailMarkedBody :one
INSERT INTO tasks(id,type,account_id,status,done,total,unit,message,error,started_at,completed_at)
SELECT m.id,'mark_cache',m.account_id,'failed',0,1,'messages','caching marked mail','Failed to cache marked mail',now(),now()
FROM messages m JOIN body_jobs b ON m.id=b.message_id
WHERE m.id=$1 AND m.local_flag AND b.attempts=$2
ON CONFLICT(id) DO UPDATE SET status='failed',done=0,error=excluded.error,updated_at=now(),completed_at=now()
WHERE tasks.type='mark_cache'
RETURNING *;
