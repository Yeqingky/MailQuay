//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/compose"
	"github.com/Yeqingky/MailQuay/internal/config"
	"github.com/Yeqingky/MailQuay/internal/crypto"
	"github.com/Yeqingky/MailQuay/internal/events"
	"github.com/Yeqingky/MailQuay/internal/mailbox"
	"github.com/Yeqingky/MailQuay/internal/mailsession"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/settings"
	"github.com/Yeqingky/MailQuay/internal/storage"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

type sinkBackend struct {
	mu          sync.Mutex
	connections int
	raw         [][]byte
	from        []string
	to          [][]string
}

func (b *sinkBackend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	b.mu.Lock()
	b.connections++
	b.mu.Unlock()
	return &sinkSession{backend: b}, nil
}

type sinkSession struct {
	backend *sinkBackend
	from    string
	to      []string
}

func (s *sinkSession) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *sinkSession) Auth(mech string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(identity, username, password string) error {
		if username != "alice" || password != "secret" {
			return smtp.ErrAuthFailed
		}
		return nil
	}), nil
}

func (s *sinkSession) Mail(from string, opts *smtp.MailOptions) error {
	s.from = from
	return nil
}

func (s *sinkSession) Rcpt(to string, opts *smtp.RcptOptions) error {
	s.to = append(s.to, to)
	return nil
}

func (s *sinkSession) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.backend.mu.Lock()
	s.backend.raw = append(s.backend.raw, raw)
	s.backend.from = append(s.backend.from, s.from)
	s.backend.to = append(s.backend.to, append([]string(nil), s.to...))
	s.backend.mu.Unlock()
	return nil
}

func (s *sinkSession) Reset()        {}
func (s *sinkSession) Logout() error { return nil }

func TestOutboxSendsSMTPAndMarksDraft(t *testing.T) {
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

	sink := &sinkBackend{}
	smtpServer := smtp.NewServer(sink)
	smtpServer.Domain = "localhost"
	smtpServer.AllowInsecureAuth = true
	smtpServer.ReadTimeout = 10 * time.Second
	smtpServer.WriteTimeout = 10 * time.Second
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = smtpServer.Serve(ln) }()
	defer smtpServer.Close()

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(key)
	cipher, err := crypto.NewFromBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SecretKey: encoded, DataDir: t.TempDir()}
	logger := platform.NewLogger("error", "text")
	blobs, err := storage.New(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub()
	settingsSvc := settings.NewService(st, platform.Resources{CPUs: 2, MemoryBytes: 4 << 30}, cipher, settings.Bootstrap{SyncInterval: time.Minute, POP3Interval: time.Minute, BodyPrefetchMax: 2 << 20, MaxAttachment: 25 << 20})
	accounts := account.NewService(st, cipher, logger)
	_ = mailbox.NewService(st)
	messages := message.NewService(st, hub, blobs, logger)
	composer := compose.NewService(st, accounts, settingsSvc, messages, blobs, hub, logger, nil, mailsession.NewPool(time.Minute))

	acct, err := accounts.Create(ctx, account.Input{
		Name: "Alice", Email: "alice@example.com", Username: "alice", AuthType: "password",
		Password: "secret", ReceiveProtocol: "imap", IMAPAddr: "127.0.0.1:1", IMAPSecurity: "none",
		SMTPAddr: ln.Addr().String(), SMTPSecurity: "none", SyncEnabled: true,
		InitialSyncRange: "all", DownloadScope: "full_no_attachments", SentCopyMode: "none",
		DefaultSendName: "Alice Sender", DefaultReplyTo: "replies@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	uploaded, err := composer.Upload(ctx, "note.txt", "text/plain", []byte("attachment payload"))
	if err != nil {
		t.Fatal(err)
	}
	draft, err := composer.Create(ctx, compose.DraftInput{
		AccountID: acct.ID, ReplyTo: "reply@example.com",
		To: []string{"bob@example.com"}, Cc: []string{"carol@example.com"},
		Subject: "Integration subject", BodyText: "hello from test", BodyHTML: "<p>hello from test</p>",
		AttachmentIDs: []uuid.UUID{uploaded.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := composer.Send(ctx, compose.SendInput{DraftID: draft.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := composer.SendNow(ctx, out.ID); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetOutbox(ctx, out.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := composer.SendNow(ctx, out.ID); err == nil {
		t.Fatal("sent record was submitted twice")
	}
	if updated.Status != "sent" {
		t.Fatalf("outbox status = %q (%s)", updated.Status, updated.LastError)
	}
	sentDraft, err := st.GetDraft(ctx, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sentDraft.Status != "sent" {
		t.Fatalf("draft status = %q", sentDraft.Status)
	}
	t.Run("independent delayed retries disappear when cancelled", func(t *testing.T) {
		for range 2 {
			d, err := composer.Create(ctx, compose.DraftInput{AccountID: acct.ID, To: []string{"bob@example.invalid"}, Subject: "retry"})
			if err != nil {
				t.Fatal(err)
			}
			queued, err := composer.Send(ctx, compose.SendInput{DraftID: d.ID})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.RecordDeliveryTask(ctx, sqlcgen.RecordDeliveryTaskParams{ID: queued.ID, AccountID: &acct.ID, Status: "running", Message: "sending mail"}); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := composer.Cancel(ctx, queued.ID); err != nil {
					t.Error(err)
				}
				task, err := st.GetTask(ctx, queued.ID)
				if err != nil || task.Status != "cancelled" {
					t.Errorf("task after cancellation=%s err=%v", task.Status, err)
				}
			}()
		}
	})
	t.Run("cancel cannot reopen a delivered draft", func(t *testing.T) {
		if err := composer.Cancel(ctx, out.ID); err == nil {
			t.Error("cancel accepted a delivered message")
		}
		got, err := composer.Get(ctx, draft.ID)
		if err != nil || got.Status != "sent" {
			t.Fatalf("delivered draft = %s, %v", got.Status, err)
		}
	})
	t.Run("concurrent edit and enqueue never send changed content", func(t *testing.T) {
		input := compose.DraftInput{AccountID: acct.ID, To: []string{"bob@example.com"}, BodyText: "original"}
		d, err := composer.Create(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		revision := int(d.Revision)
		input.BodyText = "new version"
		input.Revision = d.Revision
		result := make(chan error, 1)
		go func() {
			_, err := composer.Send(ctx, compose.SendInput{DraftID: d.ID, Revision: &revision})
			result <- err
		}()
		if _, err := composer.Update(ctx, d.ID, input); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil && !errors.Is(err, compose.ErrRevisionConflict) {
			t.Fatal(err)
		}
		var count int
		if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM outbox WHERE draft_id=$1", d.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("stale delivery count = %d, %v", count, err)
		}
	})
	t.Run("claimed delivery protects the draft", func(t *testing.T) {
		input := compose.DraftInput{AccountID: acct.ID, To: []string{"bob@example.com"}, BodyText: "original"}
		d, err := composer.Create(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		item, err := composer.Send(ctx, compose.SendInput{DraftID: d.ID})
		if err != nil {
			t.Fatal(err)
		}
		lease := time.Now().Add(time.Minute)
		claimed, err := st.ClaimDueOutbox(ctx, sqlcgen.ClaimDueOutboxParams{LeaseUntil: &lease, Limit: 1})
		if err != nil || len(claimed) != 1 || claimed[0].ID != item.ID {
			t.Fatalf("claim: %v", err)
		}
		if err := composer.Cancel(ctx, item.ID); err == nil {
			t.Error("cancel succeeded after claim")
		}
		input.BodyText = "edited"
		if _, err := composer.Update(ctx, d.ID, input); err == nil {
			t.Error("edit succeeded after claim")
		}
		if err := composer.Delete(ctx, d.ID); err == nil {
			t.Error("delete succeeded after claim")
		}
		got, err := composer.Get(ctx, d.ID)
		if err != nil || got.Status != "sending" || got.BodyText != "original" {
			t.Fatalf("claimed draft = %s, %v", got.Status, err)
		}
		if _, err := st.Pool().Exec(ctx, "DELETE FROM drafts WHERE id=$1", d.ID); err != nil {
			t.Fatal(err)
		}
	})
	second, err := composer.Create(ctx, compose.DraftInput{
		AccountID: acct.ID, To: []string{"bob@example.com"},
		Subject: "Second subject", BodyText: "second body",
	})
	if err != nil {
		t.Fatal(err)
	}
	secondOut, err := composer.Send(ctx, compose.SendInput{DraftID: second.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := composer.SendNow(ctx, secondOut.ID); err != nil {
		t.Fatal(err)
	}

	// Simulate process loss either side of the final SMTP acknowledgement.
	for id, phase := range map[uuid.UUID]string{out.ID: "uncertain", secondOut.ID: "accepted"} {
		if _, err := st.Pool().Exec(ctx, `UPDATE outbox SET status='sending',lease_until=now()-interval '1 second',submission=$2 WHERE id=$1`, id, phase); err != nil {
			t.Fatal(err)
		}
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); composer.Run(runCtx) }()
	defer func() { stop(); <-done }()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		one, err := st.GetOutbox(ctx, out.ID)
		if err != nil {
			t.Fatal(err)
		}
		two, err := st.GetOutbox(ctx, secondOut.ID)
		if err != nil {
			t.Fatal(err)
		}
		if one.Status == "failed" && two.Status == "sent" && two.Attempts == 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(one.Status, two.Status)
		case <-poll.C:
		}
	}
	stop()
	<-done
	func() {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		if sink.connections != 1 {
			t.Fatalf("SMTP connections = %d, want 1 reused connection", sink.connections)
		}
		if len(sink.raw) != 2 {
			t.Fatalf("captured %d messages", len(sink.raw))
		}
		raw := string(sink.raw[0])
		for _, want := range []string{
			"Subject: Integration subject", "hello from test", "bob@example.com", "note.txt",
			"YXR0YWNobWVudCBwYXlsb2Fk", "\"Alice Sender\" <alice@example.com>", "Reply-To: reply@example.com",
		} {
			if !strings.Contains(raw, want) {
				t.Errorf("raw message missing %q", want)
			}
		}
		if len(sink.to[0]) != 2 {
			t.Errorf("recipients = %v", sink.to[0])
		}
	}()
	t.Run("sent copy", func(t *testing.T) {
		mem := imapmemserver.New()
		user := imapmemserver.NewUser("alice", "secret")
		if err := user.Create("Sent", nil); err != nil {
			t.Fatal(err)
		}
		mem.AddUser(user)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := imapserver.New(&imapserver.Options{InsecureAuth: true, NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		}, Caps: imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}}})
		go func() { _ = server.Serve(listener) }()
		defer server.Close()
		addr := listener.Addr().String()
		client, err := imapclient.Dial(ctx, imapclient.Config{Address: addr, Security: "none", Username: "alice", Password: "secret", Timeout: time.Second * 5})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		copyAcct, err := accounts.Create(ctx, account.Input{Name: "Copy", Email: "copy@example.com", Username: "alice", Password: "secret", AuthType: "password", ReceiveProtocol: "imap", IMAPAddr: addr, IMAPSecurity: "none", SMTPAddr: ln.Addr().String(), SMTPSecurity: "none", SyncEnabled: true, InitialSyncRange: "all", DownloadScope: "headers", SentCopyMode: "auto"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mailbox.NewService(st).EnsureMailbox(ctx, copyAcct.ID, "sent", "Sent", "Sent", false); err != nil {
			t.Fatal(err)
		}
		switchDraft, err := composer.Create(ctx, compose.DraftInput{AccountID: acct.ID, Subject: "first"})
		if err != nil {
			t.Fatal(err)
		}
		switched, err := composer.Update(ctx, switchDraft.ID, compose.DraftInput{AccountID: copyAcct.ID, Revision: switchDraft.Revision, Subject: "second", ReplyTo: "copy@example.com"})
		if err != nil || switched.AccountID != copyAcct.ID {
			t.Fatalf("change sender after autosave: %v", err)
		}
		for i := 1; i <= 2; i++ {
			d, err := composer.Create(ctx, compose.DraftInput{AccountID: copyAcct.ID, To: []string{"bob@example.com"}, Subject: "copy", BodyText: "copy"})
			if err != nil {
				t.Fatal(err)
			}
			item, err := composer.Send(ctx, compose.SendInput{DraftID: d.ID})
			if err != nil {
				t.Fatal(err)
			}
			if i == 2 {
				if _, err := client.Append(ctx, "Sent", nil, time.Now(), []byte("Message-ID: "+item.MessageIDHeader+"\r\nSubject: copy\r\n\r\ncopy")); err != nil {
					t.Fatal(err)
				}
			}
			if err := composer.SendNow(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
			result, err := st.GetOutbox(ctx, item.ID)
			if err != nil || result.Status != "sent" {
				t.Fatalf("sent copy: %v %s", err, result.LastError)
			}
			if _, err := client.Select(ctx, "Sent"); err != nil {
				t.Fatal(err)
			}
			uids, err := client.UIDSearchAll(ctx)
			if err != nil || len(uids) != i {
				t.Fatalf("got %d copies, want %d (%v)", len(uids), i, err)
			}
		}
		// SMTP accepts the message while the Sent folder is unavailable.
		if _, err := st.Pool().Exec(ctx, `UPDATE mailboxes SET role='custom' WHERE account_id=$1 AND role='sent'`, copyAcct.ID); err != nil {
			t.Fatal(err)
		}
		d, err := composer.Create(ctx, compose.DraftInput{AccountID: copyAcct.ID, To: []string{"recipient@example.invalid"}, Subject: "restore"})
		if err != nil {
			t.Fatal(err)
		}
		item, err := composer.Send(ctx, compose.SendInput{DraftID: d.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := composer.SendNow(ctx, item.ID); err != nil {
			t.Fatal(err)
		}
		failed, err := st.GetOutbox(ctx, item.ID)
		if err != nil || failed.Status != "copy_failed" || failed.Submission != "accepted" {
			t.Fatalf("copy status=%s err=%v", failed.Status, err)
		}
		task, err := st.GetTask(ctx, item.ID)
		if err != nil || task.Status != "failed" {
			t.Fatalf("copy task=%s err=%v", task.Status, err)
		}
		if _, err := st.Pool().Exec(ctx, `UPDATE mailboxes SET role='sent' WHERE account_id=$1 AND path='Sent'`, copyAcct.ID); err != nil {
			t.Fatal(err)
		}
		if err := composer.RetryDeliveryTask(ctx, task.ID, copyAcct.ID); err != nil {
			t.Fatal(err)
		}
		if err := composer.SendNow(ctx, item.ID); err != nil {
			t.Fatal(err)
		}
		restored, err := st.GetOutbox(ctx, item.ID)
		if err != nil || restored.Status != "sent" {
			t.Fatalf("restored=%s err=%v", restored.Status, err)
		}
		if _, err := client.Select(ctx, "Sent"); err != nil {
			t.Fatal(err)
		}
		if found, err := client.HasMessageID(ctx, item.MessageIDHeader); err != nil || !found {
			t.Fatalf("restored copy missing: %v", err)
		}
		sink.mu.Lock()
		received := len(sink.raw)
		sink.mu.Unlock()
		if received != 5 {
			t.Fatalf("SMTP received %d messages, expected 5", received)
		}
		sendWithMode := func(mode string) string {
			t.Helper()
			if _, err := st.Pool().Exec(ctx, `UPDATE accounts SET sent_copy_mode=$1 WHERE id=$2`, mode, copyAcct.ID); err != nil {
				t.Fatal(err)
			}
			draft, err := composer.Create(ctx, compose.DraftInput{AccountID: copyAcct.ID, To: []string{"recipient@example.invalid"}, Subject: mode})
			if err != nil {
				t.Fatal(err)
			}
			item, err := composer.Send(ctx, compose.SendInput{DraftID: draft.ID})
			if err != nil {
				t.Fatal(err)
			}
			if err := composer.SendNow(ctx, item.ID); err != nil {
				t.Fatal(err)
			}
			row, err := st.GetOutbox(ctx, item.ID)
			if err != nil || row.Status != "sent" {
				t.Fatalf("mode %s: %s %v", mode, row.Status, err)
			}
			return item.MessageIDHeader
		}
		checkSent := func(count int, header string, want bool) {
			t.Helper()
			if _, err := client.Select(ctx, "Sent"); err != nil {
				t.Fatal(err)
			}
			uids, err := client.UIDSearchAll(ctx)
			if err != nil || len(uids) != count {
				t.Fatalf("sent count=%d want=%d err=%v", len(uids), count, err)
			}
			if found, err := client.HasMessageID(ctx, header); err != nil || found != want {
				t.Fatalf("sent lookup=%v want=%v err=%v", found, want, err)
			}
		}
		// Provider auto-filing disabled. Only explicit APPEND should create a copy.
		checkSent(4, sendWithMode("append"), true)
		delayed := sendWithMode("none")
		checkSent(4, delayed, false)
		// Finish a separate auto-mode delivery to pass the two-second lookup window.
		checkSent(5, sendWithMode("auto"), true)
		if _, err := client.Append(ctx, "Sent", nil, time.Now(), []byte("Message-ID: "+delayed+"\r\n\r\nlate")); err != nil {
			t.Fatal(err)
		}
		checkSent(6, delayed, true)
		original := sendWithMode("none")
		const rewritten = "<rewritten@example.invalid>"
		if _, err := client.Append(ctx, "Sent", nil, time.Now(), []byte("Message-ID: "+rewritten+"\r\n\r\nrewritten")); err != nil {
			t.Fatal(err)
		}
		checkSent(7, original, false)
		checkSent(7, rewritten, true)

	})
}
