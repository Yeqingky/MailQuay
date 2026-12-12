//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/crypto"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

func TestClaimDueOutboxClaimsOnePerAccount(t *testing.T) {
	dsn := os.Getenv("MAILQUAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MAILQUAY_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(key)
	cipher, err := crypto.NewFromBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}
	accounts := account.NewService(st, cipher, platform.NewLogger("error", "text"))
	acct, err := accounts.Create(ctx, account.Input{
		Name: "Outbox", Email: "outbox@example.com", Username: "outbox", AuthType: "password",
		Password: "secret", ReceiveProtocol: "imap", IMAPAddr: "127.0.0.1:1", IMAPSecurity: "none",
		SMTPAddr: "127.0.0.1:25", SMTPSecurity: "none", SyncEnabled: false,
		InitialSyncRange: "all", DownloadScope: "full_no_attachments", SentCopyMode: "none",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	second, err := accounts.Create(ctx, account.Input{
		Name: "Outbox 2", Email: "outbox2@example.com", Username: "outbox2", AuthType: "password",
		Password: "secret", ReceiveProtocol: "imap", IMAPAddr: "127.0.0.1:1", IMAPSecurity: "none",
		SMTPAddr: "127.0.0.1:25", SMTPSecurity: "none", SyncEnabled: false,
		InitialSyncRange: "all", DownloadScope: "full_no_attachments", SentCopyMode: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	drafts := make([]sqlcgen.Draft, 0, 2)
	for range 2 {
		draft, err := st.CreateDraft(ctx, sqlcgen.CreateDraftParams{
			ID: uuid.MustParse(platform.NewID()), AccountID: acct.ID,
			Headers: json.RawMessage(`{}`), Attachments: json.RawMessage(`[]`),
			Revision: 1, ContentHash: platform.NewID(), Origin: "new",
			SyncState: "local", Status: "editing",
		})
		if err != nil {
			t.Fatal(err)
		}
		drafts = append(drafts, draft)
	}
	for i, draft := range drafts {
		_, err := st.CreateOutbox(ctx, sqlcgen.CreateOutboxParams{
			ID: uuid.MustParse(platform.NewID()), AccountID: acct.ID, DraftID: draft.ID,
			MessageIDHeader: "<outbox-" + string(rune('a'+i)) + "@example.com>",
			Status:          "pending", NextAttemptAt: now.Add(-time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	secondDraft, err := st.CreateDraft(ctx, sqlcgen.CreateDraftParams{
		ID: uuid.MustParse(platform.NewID()), AccountID: second.ID,
		Headers: json.RawMessage(`{}`), Attachments: json.RawMessage(`[]`),
		Revision: 1, ContentHash: platform.NewID(), Origin: "new",
		SyncState: "local", Status: "editing",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOutbox(ctx, sqlcgen.CreateOutboxParams{
		ID: uuid.MustParse(platform.NewID()), AccountID: second.ID, DraftID: secondDraft.ID,
		MessageIDHeader: "<outbox-second@example.com>",
		Status:          "pending", NextAttemptAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	lease := now.Add(5 * time.Minute)
	rows, err := st.ClaimDueOutbox(ctx, sqlcgen.ClaimDueOutboxParams{LeaseUntil: &lease, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("claimed %d rows, want one per account", len(rows))
	}
	seen := map[uuid.UUID]bool{}
	for _, row := range rows {
		if seen[row.AccountID] {
			t.Fatalf("account %s was claimed twice", row.AccountID)
		}
		seen[row.AccountID] = true
	}
	if rows[0].Status != "sending" {
		t.Fatalf("claimed row status = %q, want sending", rows[0].Status)
	}
	again, err := st.ClaimDueOutbox(ctx, sqlcgen.ClaimDueOutboxParams{LeaseUntil: &lease, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("claimed %d rows while leases were active, want 0", len(again))
	}
	// Race a specific claim for the second row against the dispatcher taking the first.
	var last uuid.UUID
	if err := st.Pool().QueryRow(ctx, `SELECT id FROM outbox WHERE draft_id=$1`, drafts[1].ID).Scan(&last); err != nil {
		t.Fatal(err)
	}
	for range 24 {
		if _, err := st.Pool().Exec(ctx, `UPDATE outbox SET status='pending',lease_until=NULL WHERE account_id=$1`, acct.ID); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			<-start
			_, err := st.ClaimSpecificOutbox(ctx, sqlcgen.ClaimSpecificOutboxParams{ID: last, LeaseUntil: &lease})
			done <- err
		}()
		close(start)
		batch, err := st.ClaimDueOutbox(ctx, sqlcgen.ClaimDueOutboxParams{LeaseUntil: &lease, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		specificErr := <-done
		if specificErr != nil && !errors.Is(specificErr, pgx.ErrNoRows) {
			t.Fatal(specificErr)
		}
		if (specificErr == nil) == (len(batch) != 0) {
			t.Fatalf("expected exactly one claim, specific=%v batch=%d", specificErr, len(batch))
		}
	}

}
