//go:build integration

package integration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

func TestSearchJobSupersededWhileProcessing(t *testing.T) {
	dsn := os.Getenv("MAILQUAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MAILQUAY_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	resetSchema(t, ctx, dsn)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	messageID := uuid.New()
	enqueue := func(op string) {
		t.Helper()
		if _, err := st.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.New(), MessageID: messageID, Op: op}); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(lease time.Time) sqlcgen.SearchJob {
		t.Helper()
		jobs, err := st.ClaimSearchJobs(ctx, sqlcgen.ClaimSearchJobsParams{LeaseUntil: &lease, Limit: 1})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claimed %d jobs: %v", len(jobs), err)
		}
		return jobs[0]
	}
	enqueue("index")
	old := claim(time.Now().Add(time.Minute))
	enqueue("delete")
	if err := st.CompleteSearchJob(ctx, sqlcgen.CompleteSearchJobParams{ID: old.ID, LeaseUntil: old.LeaseUntil}); err != nil {
		t.Fatal(err)
	}
	next := claim(time.Now().Add(2 * time.Minute))
	if next.Op != "delete" {
		t.Fatalf("queued op=%s", next.Op)
	}
	if err := st.CompleteSearchJob(ctx, sqlcgen.CompleteSearchJobParams{ID: old.ID, LeaseUntil: old.LeaseUntil}); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountPendingSearchJobs(ctx); err != nil || n != 1 {
		t.Fatalf("newer lease lost: %d %v", n, err)
	}
	if err := st.CompleteSearchJob(ctx, sqlcgen.CompleteSearchJobParams{ID: next.ID, LeaseUntil: next.LeaseUntil}); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountPendingSearchJobs(ctx); err != nil || n != 0 {
		t.Fatalf("pending after completion: %d %v", n, err)
	}
}
