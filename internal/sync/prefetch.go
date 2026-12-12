package sync

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

// Wakeups may coalesce. PostgreSQL owns the work, including after restart.
func (s *Service) wakeBodies() {
	select {
	case s.bodyWake <- struct{}{}:
	default:
	}
}

func (s *Service) bodyWorker(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	finished := make(chan uuid.UUID)
	running := map[uuid.UUID]int{}
	active := 0
	var cursor uuid.UUID
	for ctx.Err() == nil {
		limit := s.settings.CurrentSnapshot().Effective.FetchConcurrency
		s.fetchLim.setLimit(limit)
		for active < limit && ctx.Err() == nil {
			busy := make([]uuid.UUID, 0, len(running))
			for id, n := range running {
				if n >= 2 {
					busy = append(busy, id)
				}
			}
			s.mu.Lock()
			for id, blocked := range s.authBlocked {
				if blocked {
					busy = append(busy, id)
				}
			}
			for id, blocked := range s.autoBlocked {
				if blocked {
					busy = append(busy, id)
				}
			}
			s.mu.Unlock()
			job, err := s.store.ClaimBody(ctx, sqlcgen.ClaimBodyParams{Busy: busy, CursorID: cursor})
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
					s.logger.Warn("claim prefetch", "error", err)
				}
				break
			}
			cursor = job.AccountID
			running[cursor]++
			active++
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.runBodyJob(ctx, job)
				select {
				case finished <- job.AccountID:
				case <-ctx.Done():
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case id := <-finished:
			running[id]--
			active--
		case <-ticker.C:
		case <-s.bodyWake:
		}
	}
}

func (s *Service) runBodyJob(parent context.Context, job sqlcgen.BodyJob) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	err := s.prefetch(ctx, job)
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer stop()
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		err = s.store.FinishBody(saveCtx, sqlcgen.FinishBodyParams{MessageID: job.MessageID, Attempts: job.Attempts})
	} else {
		if errors.Is(err, imapclient.ErrAuthentication) {
			s.updateRetryState(saveCtx, job.AccountID, syncRequest{accountID: job.AccountID}, err)
		}
		delay := platform.Backoff(int(job.Attempts), 10*time.Second, 15*time.Minute)
		if parent.Err() != nil {
			delay = 0
		}
		s.logger.Debug("retry body prefetch", "message", job.MessageID, "error", err)
		err = s.store.RetryBody(saveCtx, sqlcgen.RetryBodyParams{MessageID: job.MessageID, Attempts: job.Attempts, AvailableAt: time.Now().UTC().Add(delay)})
	}
	if err != nil {
		s.logger.Warn("record prefetch result", "error", err)
	}
}

func (s *Service) prefetch(ctx context.Context, job sqlcgen.BodyJob) error {
	msg, err := s.store.GetMessage(ctx, job.MessageID)
	if err != nil {
		return err
	}
	acct, err := s.store.GetAccount(ctx, job.AccountID)
	if err != nil {
		return err
	}
	if !s.shouldPrefetch(acct, msg) || acct.DeletedAt != nil {
		return nil
	}
	if !s.fetchLim.acquire(ctx) {
		return ctx.Err()
	}
	defer s.fetchLim.release()
	_, err = s.Body(ctx, msg, acct.DownloadScope == "full_with_attachments" && msg.AttachmentsState != "cached")
	if err != nil {
		return err
	}
	cached, err := s.store.GetMessage(ctx, msg.ID)
	if err != nil {
		return err
	}
	if cached.BodyState != "cached" {
		return errors.New("body cache write incomplete")
	}
	return nil
}
