package store

import (
	"context"

	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

// A targeted claim can choose a different row from the dispatcher for the
// same account. Take the transaction lock in a separate statement so the
// claim observes the previous commit under READ COMMITTED. SMTP runs after
// commit and remains parallel across accounts.
func (s *Store) ClaimDueOutbox(ctx context.Context, params sqlcgen.ClaimDueOutboxParams) ([]sqlcgen.Outbox, error) {
	var rows []sqlcgen.Outbox
	err := s.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockOutboxClaims(ctx); err != nil {
			return err
		}
		var err error
		rows, err = q.ClaimDueOutbox(ctx, params)
		return err
	})
	return rows, err
}

func (s *Store) ClaimSpecificOutbox(ctx context.Context, params sqlcgen.ClaimSpecificOutboxParams) (sqlcgen.Outbox, error) {
	var row sqlcgen.Outbox
	err := s.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockOutboxClaims(ctx); err != nil {
			return err
		}
		var err error
		row, err = q.ClaimSpecificOutbox(ctx, params)
		return err
	})
	return row, err
}
