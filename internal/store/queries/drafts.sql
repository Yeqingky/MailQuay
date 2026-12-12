-- name: CreateDraft :one
INSERT INTO drafts (id, account_id, in_reply_to, headers,
    body_text, body_html, attachments, revision, content_hash, origin, sync_state, status,
    remote_uid, remote_uidvalidity)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING *;

-- name: GetDraft :one
SELECT * FROM drafts WHERE id = $1;

-- name: ListDrafts :many
SELECT * FROM drafts WHERE status <> 'sent'
  AND (sqlc.narg(account_id)::uuid IS NULL OR account_id = sqlc.narg(account_id)::uuid)
ORDER BY updated_at DESC, id DESC
LIMIT sqlc.arg(page_limit);

-- name: UpdateDraft :one
UPDATE drafts SET in_reply_to = $2, account_id = $9,
    remote_uid = CASE WHEN account_id=$9 THEN remote_uid END,
    remote_uidvalidity = CASE WHEN account_id=$9 THEN remote_uidvalidity END,
    headers = $3, body_text = $4, body_html = $5, attachments = $6,
    revision = revision + 1, content_hash = $7, status = 'editing', sync_state = CASE WHEN account_id=$9 AND content_hash=$7 AND sync_state='pushed' THEN 'pushed' ELSE 'local' END, last_error = '', updated_at = now()
WHERE drafts.id = $1 AND revision = $8 AND drafts.status NOT IN ('sent','copy_failed')
  AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.draft_id=drafts.id AND o.status='sending')
RETURNING *;

-- name: DeleteDraft :exec
DELETE FROM drafts WHERE id = $1;

-- name: SetDraftStatus :exec
UPDATE drafts SET status = $2, last_error = $3, updated_at = now() WHERE id = $1;

-- name: SetDraftSent :exec
UPDATE drafts SET status = 'sent', sent_message_id = $2, updated_at = now() WHERE id = $1;

-- name: SetDraftRemote :exec
UPDATE drafts SET remote_uid = $2, remote_uidvalidity = $3, sync_state = CASE WHEN revision=$5 THEN $4 ELSE sync_state END, updated_at = now() WHERE id = $1;

-- name: SetDraftSyncState :exec
UPDATE drafts SET sync_state = $2, updated_at = now() WHERE id = $1;

-- name: ListDraftsToPush :many
SELECT * FROM drafts WHERE sync_state = 'local' AND status = 'editing' AND updated_at < $1;

-- name: ReserveDraft :execrows
UPDATE drafts SET status='sending', last_error='', updated_at=now()
WHERE id=$1 AND account_id=$2 AND revision=$3 AND status IN ('editing','failed');
