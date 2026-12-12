//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/config"
	"github.com/Yeqingky/MailQuay/internal/crypto"
	"github.com/Yeqingky/MailQuay/internal/events"
	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/Yeqingky/MailQuay/internal/mailbox"
	"github.com/Yeqingky/MailQuay/internal/mailsession"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/settings"
	"github.com/Yeqingky/MailQuay/internal/storage"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
	mailsync "github.com/Yeqingky/MailQuay/internal/sync"
)

func TestIMAPInitialSyncAndBodyFetch(t *testing.T) {
	dsn := os.Getenv("MAILQUAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MAILQUAY_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

	// In-memory IMAP server with one user and an INBOX.
	mem := imapmemserver.New()
	user := imapmemserver.NewUser("alice", "secret")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(user)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}},
		InsecureAuth: true,
	})
	go func() { _ = server.Serve(ln) }()
	defer server.Close()
	addr := ln.Addr().String()

	seed, err := imapclient.Dial(ctx, imapclient.Config{Address: addr, Security: "none", Username: "alice", Password: "secret", Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	raw1 := []byte("From: Alice <alice@example.com>\r\nTo: bob@example.com\r\nSubject: First\r\nMessage-ID: <one@example.com>\r\nDate: Mon, 20 Oct 2025 10:00:00 +0000\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nfirst body needle\r\n")
	raw2 := []byte(strings.ReplaceAll(multipartFixture, "\n", "\r\n"))
	if _, err := seed.Append(ctx, "INBOX", []string{"\\Seen"}, time.Now(), raw1); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Append(ctx, "INBOX", nil, time.Now(), raw2); err != nil {
		t.Fatal(err)
	}
	_ = seed.Close()

	// Assemble backend services.
	dataDir := t.TempDir()
	blobs, err := storage.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(key)
	cipher, err := crypto.NewFromBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SecretKey: encoded, DataDir: dataDir}
	logger := platform.NewLogger("debug", "text")
	hub := events.NewHub()
	settingsSvc := settings.NewService(st, platform.Resources{CPUs: 2, MemoryBytes: 4 << 30}, cipher, settings.Bootstrap{SyncInterval: time.Minute, POP3Interval: time.Minute, BodyPrefetchMax: 2 << 20, MaxAttachment: 25 << 20})
	accounts := account.NewService(st, cipher, logger)
	mailboxes := mailbox.NewService(st)
	messages := message.NewService(st, hub, blobs, logger)
	syncer := mailsync.NewService(st, cfg, logger, hub, blobs, accounts, mailboxes, messages, settingsSvc, nil, mailsession.NewPool(time.Minute))
	messages.SetContent(syncer)

	acct, err := accounts.Create(ctx, account.Input{
		Name: "Alice", Email: "alice@example.com", Username: "alice", AuthType: "password",
		Password: "secret", ReceiveProtocol: "imap", IMAPAddr: addr, IMAPSecurity: "none",
		SyncEnabled: true, InitialSyncRange: "all", DownloadScope: "full_no_attachments",
		SentCopyMode: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx, `ALTER TABLE messages ADD CONSTRAINT reject_first CHECK (uid <> 1)`); err != nil {
		t.Fatal(err)
	}
	_ = syncer.SyncNow(ctx, acct.ID)
	if _, err := st.Pool().Exec(ctx, `ALTER TABLE messages DROP CONSTRAINT reject_first`); err != nil {
		t.Fatal(err)
	}
	if err := syncer.SyncNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	inbox, err := st.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: acct.ID, Role: "inbox"})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListMailboxMessages(ctx, sqlcgen.ListMailboxMessagesParams{MailboxID: inbox.ID, PageLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("synced %d messages, want 2", len(rows))
	}
	var queued int
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM body_jobs WHERE account_id=$1", acct.ID).Scan(&queued); err != nil || queued != 2 {
		t.Fatalf("durable prefetch jobs=%d err=%v", queued, err)
	}
	var firstID = rows[0].ID
	for _, row := range rows {
		if row.MessageIDHeader == "<one@example.com>" {
			firstID = row.ID
		}
	}
	body, err := messages.Body(ctx, firstID, false)
	if err != nil {
		t.Fatal(err)
	}
	if body.Text == "" {
		t.Fatal("expected body text")
	}
	if !body.FetchedFromServer {
		t.Fatal("first body read should fetch from the server")
	}
	for _, row := range rows {
		if row.ID == firstID {
			continue
		}
		body, err := messages.Body(ctx, row.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.HTML, "café") || !strings.Contains(body.HTML, "cid:logo") || len(body.Attachments) != 2 {
			t.Fatalf("partial MIME: %+v", body)
		}
		stored, err := st.GetMessage(ctx, row.ID)
		if err != nil || stored.RawSha256 != "" {
			t.Fatal("partial body cached as original", err)
		}
		for _, att := range body.Attachments {
			if att.PartPath == "1.2" && att.Sha256 != "" {
				continue
			}
			if att.PartPath != "2" || att.Sha256 != "" || att.Filename != "doc.pdf" {
				t.Fatalf("unexpected part %+v", att)
			}
			pdf, err := syncer.AttachmentBytes(ctx, stored, att)
			if err != nil || !strings.HasPrefix(string(pdf), "%PDF") {
				t.Fatalf("on demand attachment: %q %v", pdf, err)
			}
			updated, err := messages.Attachment(ctx, row.ID, att.ID)
			if err != nil || updated.Size != int64(len(pdf)) || updated.Sha256 != "" {
				t.Fatalf("downloaded attachment size=%d want=%d err=%v", updated.Size, len(pdf), err)
			}

		}
		original, err := messages.Raw(ctx, row.ID)
		if err != nil || string(original) != string(raw2) {
			t.Fatalf("original MIME differs: %v", err)
		}
		if _, err := st.Pool().Exec(ctx, `UPDATE accounts SET download_scope='full_with_attachments'`); err != nil {
			t.Fatal(err)
		}
		if _, err := messages.Body(ctx, row.ID, true); err != nil {
			t.Fatal(err)
		}
		full, err := st.GetMessage(ctx, row.ID)
		if err != nil || full.BodySha256 != "" || full.RawSha256 == "" {
			t.Errorf("full cache still references partial body: %v", err)
		}
		attachments, err := messages.Attachments(ctx, row.ID)
		if err != nil || len(attachments) != 2 {
			t.Fatal("full cache missing attachments", err)
		}
		var pdfHash string
		for _, att := range attachments {
			if att.PartPath == "2" {
				pdfHash = att.Sha256
			}
		}
		if pdfHash == "" {
			t.Fatal("missing full PDF cache")
		}
		if _, err := st.Pool().Exec(ctx, `UPDATE accounts SET download_scope='full_no_attachments'`); err != nil {
			t.Fatal(err)
		}
		syncer.ReconcileScope(ctx, acct.ID)
		if err := syncer.SyncNow(ctx, acct.ID); err != nil {
			t.Fatal(err)
		}
		partial, err := messages.Body(ctx, row.ID, false)
		if err != nil || partial.FetchedFromServer || !strings.Contains(partial.HTML, "café") || len(partial.Attachments) != 2 {
			t.Fatalf("scope shrink lost cached body or metadata: %v attachments=%d", err, len(partial.Attachments))
		}
		for _, att := range partial.Attachments {
			if (att.PartPath == "1.2") != blobs.HasBlob(att.Sha256) {
				t.Fatalf("unexpected attachment cache %s", att.PartPath)
			}
		}
		refs, err := st.ListReferencedBlobs(ctx)
		if err != nil || slices.Contains(refs, full.RawSha256) || slices.Contains(refs, pdfHash) {
			t.Fatalf("obsolete MIME or PDF still referenced: %v", err)
		}

	}
	// Second sync must be idempotent.
	if err := syncer.SyncNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	count, err := st.CountMessagesInMailbox(ctx, rows[0].MailboxID)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("after second sync count = %d, want 2", count)
	}
	unread, _, err := messages.List(ctx, message.ListOptions{View: "unread", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(unread) != 1 || unread[0].MessageIDHeader != "<two@example.com>" {
		t.Fatalf("unified unread = %d messages %+v, want only <two@example.com>", len(unread), unread)
	}
	unreadInbox, _, err := messages.List(ctx, message.ListOptions{
		View: "unread", MailboxID: &inbox.ID, Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(unreadInbox) != 1 || unreadInbox[0].MessageIDHeader != "<two@example.com>" {
		t.Fatalf("mailbox unread = %d messages, want only <two@example.com>", len(unreadInbox))
	}
	// A fresh service must drain jobs even without any new IMAP envelopes.
	restarted := mailsync.NewService(st, cfg, logger, hub, blobs, accounts, mailboxes, messages, settingsSvc, nil, mailsession.NewPool(time.Minute))
	restarted.Start(ctx)
	defer restarted.Stop()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM body_jobs WHERE account_id=$1", acct.ID).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued == 0 {
			break
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for _, row := range rows {
		msg, err := st.GetMessage(ctx, row.ID)
		if err != nil || msg.BodyState != "cached" {
			t.Fatalf("prefetch after restart: %s %v", msg.BodyState, err)
		}
	}
	restarted.Stop()
	marked := true
	if _, err := messages.Update(ctx, firstID, nil, &marked); err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Body(ctx, firstID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool().Exec(ctx, `UPDATE mailboxes SET uidvalidity=uidvalidity+1 WHERE id=$1`, inbox.ID); err != nil {
		t.Fatal(err)
	}
	if err := syncer.SyncNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	preserved, err := st.GetMessage(ctx, firstID)
	if err != nil || !preserved.LocalFlag || preserved.Uid != nil || preserved.PreservedAt == nil || !blobs.HasBlob(preserved.RawSha256) {
		t.Fatalf("lost marked cache on UID reset: %v", err)
	}
	if rows, err := st.ListMailboxMessages(ctx, sqlcgen.ListMailboxMessagesParams{MailboxID: inbox.ID, PageLimit: 10}); err != nil || len(rows) != 2 {
		t.Fatalf("visible messages after UID reset=%d err=%v", len(rows), err)
	}

}

func resetSchema(t *testing.T, ctx context.Context, dsn string) {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		t.Fatal(err)
	}
}

const multipartFixture = `From: Carol <carol@example.com>
To: Bob <bob@example.com>
Date: Mon, 20 Oct 2025 11:00:00 +0000
Subject: Re: First
Message-ID: <two@example.com>
In-Reply-To: <one@example.com>
References: <one@example.com>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="mixed"

--mixed
Content-Type: multipart/related; boundary="related"

--related
Content-Type: text/html; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

<html><body>second body caf=E9<img src=3D"cid:logo" alt=3D"logo"></body></html>
--related
Content-Type: image/png
Content-ID: <logo>
Content-Transfer-Encoding: base64
Content-Disposition: inline; filename="logo.png"

iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==
--related--
--mixed
Content-Type: application/pdf; name="doc.pdf"
Content-Transfer-Encoding: base64
Content-Disposition: attachment; filename="doc.pdf"

JVBERi0xLjQKJSVFT0YK
--mixed--
`
