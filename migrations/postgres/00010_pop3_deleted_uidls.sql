-- +goose Up
CREATE TABLE pop3_deleted_uidls (
    account_id uuid NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    uidl text NOT NULL,
    PRIMARY KEY (account_id, uidl)
);

-- +goose Down
DROP TABLE pop3_deleted_uidls;
