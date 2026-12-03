package message

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

// RebuildThreads merges conversations that were stored as separate threads
// before the reference chain was complete. It groups every message of one
// account by the Message-ID keys it owns or references, picks one thread per
// group (preferring an existing one), moves the remaining rows and refreshes
// thread counters. The walk is idempotent, so a failed run is retried on the
// next start.
func (s *Service) RebuildThreads(ctx context.Context) (int, error) {
	rows, err := s.store.ListThreadRebuildMessages(ctx)
	if err != nil {
		return 0, fmt.Errorf("list thread rebuild messages: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}

	uf := newUnionFind(len(rows))
	keys := make(map[uuid.UUID]map[string]int)
	join := func(index int, key string, account uuid.UUID) {
		if key == "" {
			return
		}
		accountKeys := keys[account]
		if accountKeys == nil {
			accountKeys = make(map[string]int)
			keys[account] = accountKeys
		}
		if previous, ok := accountKeys[key]; ok {
			uf.union(index, previous)
			return
		}
		accountKeys[key] = index
	}

	for i := range rows {
		join(i, normalizeMessageID(rows[i].MessageIDHeader), rows[i].AccountID)
	}
	for i := range rows {
		join(i, normalizeMessageID(rows[i].InReplyTo), rows[i].AccountID)
		for _, ref := range rows[i].ReferencesList {
			join(i, normalizeMessageID(ref), rows[i].AccountID)
		}
	}

	groups := make(map[int][]int)
	for i := range rows {
		root := uf.find(i)
		groups[root] = append(groups[root], i)
	}

	reassigned := 0
	for _, members := range groups {
		oldest := members[0]
		latest := effectiveTime(rows[oldest])
		for _, index := range members[1:] {
			at := effectiveTime(rows[index])
			if at.Before(effectiveTime(rows[oldest])) {
				oldest = index
			}
			if at.After(latest) {
				latest = at
			}
		}

		target := rows[oldest].ThreadID
		if target == nil {
			for _, index := range members {
				if rows[index].ThreadID != nil {
					target = rows[index].ThreadID
					break
				}
			}
		}
		if target == nil {
			threadID := uuid.MustParse(platform.NewID())
			if _, err := s.store.UpsertThread(ctx, sqlcgen.UpsertThreadParams{
				ID:            threadID,
				AccountID:     rows[oldest].AccountID,
				SubjectNorm:   SubjectThreadKey(rows[oldest].Subject),
				LastMessageAt: latest,
				MessageCount:  0,
			}); err != nil {
				return reassigned, fmt.Errorf("create rebuilt thread: %w", err)
			}
			target = &threadID
		}

		ids := make([]uuid.UUID, 0, len(members))
		for _, index := range members {
			if rows[index].ThreadID == nil || *rows[index].ThreadID != *target {
				ids = append(ids, rows[index].ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		if err := s.store.SetMessagesThread(ctx, sqlcgen.SetMessagesThreadParams{
			ThreadID: target,
			Ids:      ids,
		}); err != nil {
			return reassigned, fmt.Errorf("move messages to thread: %w", err)
		}
		reassigned += len(ids)
	}

	if err := s.store.RefreshThreadStats(ctx); err != nil {
		return reassigned, fmt.Errorf("refresh thread stats: %w", err)
	}
	if err := s.store.DeleteEmptyThreads(ctx); err != nil {
		return reassigned, fmt.Errorf("delete empty threads: %w", err)
	}
	return reassigned, nil
}

func effectiveTime(row sqlcgen.ListThreadRebuildMessagesRow) time.Time {
	if row.SentAt != nil {
		return *row.SentAt
	}
	return row.ReceivedAt
}

type unionFind struct {
	parent []int
	size   []int
}

func newUnionFind(n int) *unionFind {
	parent := make([]int, n)
	size := make([]int, n)
	for i := range parent {
		parent[i] = i
		size[i] = 1
	}
	return &unionFind{parent: parent, size: size}
}

func (u *unionFind) find(x int) int {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *unionFind) union(a, b int) {
	ra := u.find(a)
	rb := u.find(b)
	if ra == rb {
		return
	}
	if u.size[ra] < u.size[rb] {
		ra, rb = rb, ra
	}
	u.parent[rb] = ra
	u.size[ra] += u.size[rb]
}
