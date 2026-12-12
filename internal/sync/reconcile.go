package sync

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

func (s *Service) runScopeReconcile(ctx context.Context, acct sqlcgen.Account) {
	task, err := s.store.GetActiveTask(ctx, sqlcgen.GetActiveTaskParams{Type: "scope_reconcile", AccountID: &acct.ID})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.logger.Warn("load reconcile task", "account", acct.ID, "error", err)
		}
		return
	}
	// A task can survive a restart, when the in-memory task map is empty.
	s.mu.Lock()
	s.taskIDs[s.taskKey(task.Type, &acct.ID)] = task.ID
	s.mu.Unlock()
	if err := s.reconcileCache(ctx, acct); err != nil {
		s.logger.Warn("reconcile cache", "account", acct.ID, "error", err)
		if ctx.Err() == nil {
			s.failTaskForAccount(ctx, task.Type, acct.ID, errors.New("could not reconcile cached messages"))
		}
		return
	}
	s.completeTask(ctx, task.Type, &acct.ID)
}

func (s *Service) reconcileCache(ctx context.Context, acct sqlcgen.Account) error {
	err := s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if acct.ReceiveProtocol == "imap" {
			if err := q.ResetMailboxCheckpoints(ctx, acct.ID); err != nil {
				return err
			}
		}
		if acct.InitialSyncCutoffAt != nil {
			ids, err := q.DeleteOutOfRangeMessages(ctx, sqlcgen.DeleteOutOfRangeMessagesParams{AccountID: acct.ID, ReceivedAt: *acct.InitialSyncCutoffAt})
			if err != nil {
				return err
			}
			if err := queueScopeIndex(ctx, q, ids, "delete"); err != nil {
				return err
			}
		}
		if acct.DownloadScope != "headers" {
			return nil
		}
		ids, err := q.ClearMessageBodyCache(ctx, acct.ID)
		if err != nil {
			return err
		}
		if err := q.ClearAttachmentPayloads(ctx, ids); err != nil {
			return err
		}
		return queueScopeIndex(ctx, q, ids, "index")
	})
	if err != nil || acct.DownloadScope == "headers" {
		return err
	}
	if acct.DownloadScope == "full_no_attachments" {
		ids, err := s.store.ListBodiesToTrim(ctx, acct.ID)
		if err != nil {
			return err
		}
		for i, id := range ids {
			if err := s.trimCachedBody(ctx, acct, id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if (i+1)%100 == 0 || i+1 == len(ids) {
				s.updateTask(ctx, "scope_reconcile", &acct.ID, int32(i+1), int32(len(ids)), "trimming cached attachments")
			}
		}
	}
	if err := s.store.RequeueAccountBodies(ctx, sqlcgen.RequeueAccountBodiesParams{AccountID: acct.ID, IncludeAttachments: acct.DownloadScope == "full_with_attachments"}); err != nil {
		return err
	}
	s.wakeBodies()
	return nil
}

func queueScopeIndex(ctx context.Context, q *sqlcgen.Queries, ids []uuid.UUID, op string) error {
	for _, id := range ids {
		if _, err := q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.MustParse(platform.NewID()), MessageID: id, Op: op}); err != nil {
			return err
		}
	}
	return nil
}
