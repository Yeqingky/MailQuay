-- name: CreateOutbox :one
INSERT INTO outbox (id, account_id, draft_id, message_id_header,
    status, scheduled_at, next_attempt_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetOutbox :one
SELECT * FROM outbox WHERE id = $1;

-- name: ListOutbox :many
SELECT * FROM outbox WHERE status IN ('scheduled', 'pending', 'sending', 'failed', 'copy_failed')
ORDER BY COALESCE(scheduled_at, created_at), created_at;

-- ClaimDueOutbox claims at most one due message per account so each account
-- keeps a single in-flight SMTP send and does not hold leases while queued.
-- name: ClaimDueOutbox :many
UPDATE outbox SET status = 'sending', lease_until = $1, attempts = attempts + 1, updated_at = now()
WHERE id IN (
    SELECT o.id FROM outbox o
    WHERE (o.status = 'pending' OR (o.status = 'scheduled' AND o.scheduled_at <= now()) OR
           (o.status = 'sending' AND o.lease_until < now()))
      AND o.next_attempt_at <= now()
      AND NOT EXISTS (
          SELECT 1 FROM outbox active
          WHERE active.account_id = o.account_id
            AND active.status = 'sending' AND active.lease_until >= now()
      )
      AND o.id = (
          SELECT first.id FROM outbox first
          WHERE first.account_id = o.account_id
            AND (first.status = 'pending' OR (first.status = 'scheduled' AND first.scheduled_at <= now()) OR
                 (first.status = 'sending' AND first.lease_until < now()))
            AND first.next_attempt_at <= now()
          ORDER BY COALESCE(first.scheduled_at, first.next_attempt_at), first.created_at, first.id
          LIMIT 1
      )
    ORDER BY COALESCE(o.scheduled_at, o.next_attempt_at)
    FOR UPDATE SKIP LOCKED
    LIMIT $2
)
RETURNING *;

-- name: ClaimSpecificOutbox :one
UPDATE outbox o SET status='sending', lease_until=$2, attempts=attempts+1, updated_at=now()
WHERE o.id=$1 AND o.next_attempt_at <= now()
  AND (o.status='pending' OR (o.status='scheduled' AND o.scheduled_at<=now()))
  AND NOT EXISTS (SELECT 1 FROM outbox active WHERE active.account_id=o.account_id AND active.status='sending')
RETURNING o.*;

-- name: AdvanceSubmission :execrows
UPDATE outbox SET submission=$3, lease_until=now()+interval '6 minutes', updated_at=now()
WHERE id=$1 AND status='sending' AND attempts=$2 AND lease_until >= now();

-- name: FinishOutbox :execrows
UPDATE outbox SET status=$3, last_error=$4, lease_until=NULL, updated_at=now(),
    sent_at=CASE WHEN $3='sent' THEN now() ELSE sent_at END
WHERE id=$1 AND attempts=$2 AND status='sending';

-- name: ScheduleOutboxRetry :execrows
UPDATE outbox SET status='pending', submission='ready', lease_until=NULL, next_attempt_at=$2, last_error=$3, updated_at=now()
WHERE id=$1 AND status='sending' AND attempts=$4;

-- name: RetryOutbox :execrows
UPDATE outbox SET status = 'pending', submission='ready', next_attempt_at = $2, last_error = $3, updated_at = now()
WHERE id = $1 AND status = 'failed';

-- name: LockDraftDeliveries :many
SELECT status FROM outbox WHERE draft_id=$1 ORDER BY id FOR UPDATE;

-- name: CancelOutbox :execrows
UPDATE outbox SET status = 'cancelled', updated_at = now() WHERE id = $1 AND submission <> 'accepted' AND status IN ('scheduled', 'pending', 'failed');

-- name: RescheduleOutbox :one
UPDATE outbox SET scheduled_at = $2, status = 'scheduled', next_attempt_at = $2, updated_at = now()
WHERE id = $1 AND submission <> 'accepted' AND status IN ('scheduled', 'pending', 'failed')
RETURNING *;

-- name: DeleteOutboxByDraft :exec
WITH removed AS (
    DELETE FROM outbox WHERE draft_id = $1 AND status IN ('scheduled','pending','failed','cancelled') RETURNING id
)
UPDATE tasks SET status='cancelled',completed_at=now(),updated_at=now()
WHERE type='outbox_send' AND id IN (SELECT id FROM removed);

-- name: LockOutboxClaims :exec
SELECT pg_advisory_xact_lock(hashtext('mailquay.outbox.claim'));

-- name: RetryDeliveryTask :execrows
UPDATE outbox SET status='pending', next_attempt_at=now(), last_error='', updated_at=now(),
    submission=CASE WHEN status='copy_failed' THEN 'accepted' ELSE 'ready' END
WHERE id=$1 AND account_id=$2 AND (status='failed' OR (status='copy_failed' AND submission='accepted'));

-- name: HasLocalSentCopy :one
SELECT EXISTS(SELECT 1 FROM messages m JOIN mailboxes mb ON mb.id=m.mailbox_id
    WHERE m.account_id=$1 AND mb.role='sent' AND m.message_id_header=$2);
