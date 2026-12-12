-- +goose Up
UPDATE settings SET value='"pull"', updated_at=now() WHERE key='draft_sync_mode' AND value='"mirror"';
DELETE FROM settings WHERE key='draft_push_delay_seconds';
UPDATE drafts SET sync_state='local' WHERE sync_state='pushed';
ALTER TABLE drafts DROP CONSTRAINT drafts_sync_state_check;
ALTER TABLE drafts ADD CONSTRAINT drafts_sync_state_check CHECK (sync_state IN ('local','pulled','conflict'));

-- +goose Down
ALTER TABLE drafts DROP CONSTRAINT drafts_sync_state_check;
ALTER TABLE drafts ADD CONSTRAINT drafts_sync_state_check CHECK (sync_state IN ('local','pulled','pushed','conflict'));
