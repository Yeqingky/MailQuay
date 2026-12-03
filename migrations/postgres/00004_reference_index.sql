-- +goose Up
-- Canonicalize stored references so the resolver can use indexed equality
-- lookups instead of scanning and unnesting every message of the account.
UPDATE messages
SET in_reply_to = lower(trim(both '<>' from in_reply_to)),
    references_list = CASE
        WHEN references_list IS NULL THEN NULL
        ELSE COALESCE(
            (
                SELECT array_agg(lower(trim(both '<>' from ref)) ORDER BY ordinal)
                FILTER (WHERE ref IS NOT NULL)
                FROM unnest(references_list) WITH ORDINALITY AS t(ref, ordinal)
            ),
            '{}'::text[]
        )
    END
WHERE in_reply_to <> '' OR references_list IS NOT NULL;

CREATE INDEX messages_references_gin
ON messages USING gin (references_list);

CREATE INDEX messages_account_inreplyto_idx
ON messages (account_id, in_reply_to)
WHERE in_reply_to <> '';

-- +goose Down
DROP INDEX messages_account_inreplyto_idx;
DROP INDEX messages_references_gin;
