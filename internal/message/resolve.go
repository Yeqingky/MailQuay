package message

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

// NormalizeReferences canonicalizes Message-ID references for storage. The
// resolver and the thread indexes compare the canonical lowercase form without
// angle brackets, so every write path must store that form.
func NormalizeReferences(refs []string) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, 0, len(refs))
	for _, raw := range refs {
		if id := normalizeMessageID(raw); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// ResolveThread picks the conversation a newly stored message belongs to.
// Threads are account-scoped, so only messages of the same account can join.
// Resolution follows the References/In-Reply-To chain, then messages that
// reference the same (possibly missing) ancestor, then replies that already
// reference this message so a parent arriving after its children joins them.
// A message without any usable reference starts a new thread.
func ResolveThread(ctx context.Context, q *sqlcgen.Queries, accountID uuid.UUID,
	inReplyTo string, refs []string, subject, messageID string, at time.Time,
) (*uuid.UUID, error) {
	candidates := make([]string, 0, len(refs)+1)
	addCandidate := func(raw string) {
		id := normalizeMessageID(raw)
		if id == "" {
			return
		}
		for _, existing := range candidates {
			if existing == id {
				return
			}
		}
		candidates = append(candidates, id)
	}
	addCandidate(inReplyTo)
	for i := len(refs) - 1; i >= 0; i-- {
		addCandidate(refs[i])
	}

	if len(candidates) > 0 {
		found, err := q.FindMessagesByHeaders(ctx, sqlcgen.FindMessagesByHeadersParams{
			AccountID: accountID,
			Ids:       candidates,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("find referenced messages: %w", err)
		}
		threads := make(map[string]*uuid.UUID, len(found))
		for i := range found {
			if found[i].ThreadID == nil {
				continue
			}
			key := normalizeMessageID(found[i].MessageIDHeader)
			if key == "" {
				continue
			}
			if _, ok := threads[key]; !ok {
				threads[key] = found[i].ThreadID
			}
		}
		for _, id := range candidates {
			if threadID, ok := threads[id]; ok {
				return threadID, nil
			}
		}

		sibling, err := q.FindMessageSharingReferences(ctx, sqlcgen.FindMessageSharingReferencesParams{
			AccountID: accountID,
			Ids:       candidates,
		})
		switch {
		case err == nil && sibling.ThreadID != nil:
			return sibling.ThreadID, nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return nil, fmt.Errorf("find sibling thread: %w", err)
		}
	}

	if id := normalizeMessageID(messageID); id != "" {
		child, err := q.FindMessageReferencingHeader(ctx, sqlcgen.FindMessageReferencingHeaderParams{
			AccountID: accountID,
			MsgID:     id,
		})
		switch {
		case err == nil && child.ThreadID != nil:
			return child.ThreadID, nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return nil, fmt.Errorf("find child thread: %w", err)
		}
	}

	threadID := uuid.MustParse(platform.NewID())
	if _, err := q.UpsertThread(ctx, sqlcgen.UpsertThreadParams{
		ID:            threadID,
		AccountID:     accountID,
		SubjectNorm:   SubjectThreadKey(subject),
		LastMessageAt: at,
		MessageCount:  0,
	}); err != nil {
		return nil, fmt.Errorf("create thread: %w", err)
	}
	return &threadID, nil
}
