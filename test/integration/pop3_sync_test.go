//go:build integration

package integration

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/account"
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
	mailsync "github.com/Yeqingky/MailQuay/internal/sync"
)

type pop3Message struct {
	uidl string
	raw  string
	// listedSize overrides the size reported by LIST when non-zero.
	listedSize int64
}

type pop3Server struct {
	messages     []pop3Message
	mu           sync.Mutex
	deleted      map[int]bool
	rejectDelete int
	rejectQuit   bool
}

func (s *pop3Server) serve(t *testing.T, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.handle(t, conn)
	}
}

func (s *pop3Server) handle(t *testing.T, conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	write := func(line string) { fmt.Fprint(writer, line+"\r\n"); _ = writer.Flush() }
	write("+OK fake pop3 ready")
	s.mu.Lock()
	deleted := make(map[int]bool)
	s.mu.Unlock()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			write("-ERR empty")
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "USER", "PASS":
			write("+OK")
		case "STAT":
			total := 0
			for _, msg := range s.messages {
				total += len(msg.raw)
			}
			write(fmt.Sprintf("+OK %d %d", len(s.messages), total))
		case "UIDL":
			write("+OK")
			for i, msg := range s.messages {
				write(fmt.Sprintf("%d %s", i+1, msg.uidl))
			}
			write(".")
		case "LIST":
			write("+OK")
			for i, msg := range s.messages {
				size := int64(len(msg.raw))
				if msg.listedSize > 0 {
					size = msg.listedSize
				}
				write(fmt.Sprintf("%d %d", i+1, size))
			}
			write(".")
		case "TOP":
			if len(fields) < 2 {
				write("-ERR bad top")
				continue
			}
			var n int
			fmt.Sscanf(fields[1], "%d", &n)
			if n < 1 || n > len(s.messages) {
				write("-ERR no message")
				continue
			}
			header := strings.SplitN(s.messages[n-1].raw, "\r\n\r\n", 2)[0]
			write("+OK")
			fmt.Fprint(writer, header+"\r\n\r\n.\r\n")
			_ = writer.Flush()
		case "RETR":
			var n int
			fmt.Sscanf(fields[1], "%d", &n)
			if n < 1 || n > len(s.messages) {
				write("-ERR no message")
				continue
			}
			write("+OK")
			body := strings.ReplaceAll(s.messages[n-1].raw, "\r\n.", "\r\n..")
			fmt.Fprint(writer, body)
			if !strings.HasSuffix(body, "\r\n") {
				fmt.Fprint(writer, "\r\n")
			}
			fmt.Fprint(writer, ".\r\n")
			_ = writer.Flush()
		case "DELE":
			var n int
			fmt.Sscanf(fields[1], "%d", &n)
			s.mu.Lock()
			reject := s.rejectDelete == n
			s.mu.Unlock()
			if reject {
				write("-ERR failed DELE")
				continue
			}
			deleted[n] = true
			write("+OK")
		case "QUIT":
			s.mu.Lock()
			if s.rejectQuit {
				s.mu.Unlock()
				return
			}
			if s.deleted == nil {
				s.deleted = map[int]bool{}
			}
			for n := range deleted {
				s.deleted[n] = true
			}
			s.mu.Unlock()
			write("+OK bye")
			return
		default:
			write("-ERR unsupported")
		}
	}
}

func TestPOP3InitialSync(t *testing.T) {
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

	fake := &pop3Server{messages: []pop3Message{
		{uidl: "uidl-one", raw: "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: POP first\r\nMessage-ID: <pop1@example.com>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\npop3 body one\r\n"},
		{uidl: "uidl-two", raw: strings.ReplaceAll(multipartFixture, "\n", "\r\n")},
		// A single oversized message must not fail the whole account sync.
		{uidl: "uidl-huge", raw: "From: dave@example.com\r\nSubject: POP huge\r\n\r\nhuge\r\n", listedSize: 300 << 20},
	}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go fake.serve(t, ln)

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
	mailboxes := mailbox.NewService(st)
	messages := message.NewService(st, hub, blobs, logger)
	syncer := mailsync.NewService(st, cfg, logger, hub, blobs, accounts, mailboxes, messages, settingsSvc, nil, mailsession.NewPool(time.Minute))
	messages.SetContent(syncer)

	acct, err := accounts.Create(ctx, account.Input{
		Name: "POP", Email: "pop@example.com", Username: "pop", AuthType: "password",
		Password: "secret", ReceiveProtocol: "pop3", POP3Addr: ln.Addr().String(), POP3Security: "none",
		SyncEnabled: true, InitialSyncRange: "all", DownloadScope: "full_no_attachments",
		SentCopyMode: "none", POP3LeaveOnServer: true,
	})
	if err != nil {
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
		t.Fatalf("POP3 synced %d messages", len(rows))
	}
	for _, row := range rows {
		if row.BodyState != "cached" {
			t.Errorf("message %s body state = %s", row.MessageIDHeader, row.BodyState)
		}
		if *row.Pop3Uidl == "uidl-two" {
			body, err := messages.Body(ctx, row.ID, false)
			if err != nil || len(body.Attachments) != 2 {
				t.Fatalf("POP3 attachments=%d err=%v", len(body.Attachments), err)
			}
			for _, att := range body.Attachments {
				if (att.ContentID == "logo") != blobs.HasBlob(att.Sha256) {
					t.Fatalf("wrong cache for %s", att.Filename)
				}
				data, err := syncer.AttachmentBytes(ctx, row, att)
				if err != nil || int64(len(data)) != att.Size || att.Size == 0 {
					t.Fatalf("POP3 part %s size=%d err=%v", att.PartPath, len(data), err)
				}
			}
		}
	}
	if err := syncer.SyncNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	count, _ := st.CountMessagesInMailbox(ctx, inbox.ID)
	if count != 2 {
		t.Fatalf("after second POP3 sync count = %d", count)
	}

	if _, err := st.Pool().Exec(ctx, `DELETE FROM search_jobs; UPDATE accounts SET download_scope='headers', sync_enabled=false`); err != nil {
		t.Fatal(err)
	}
	syncer.ReconcileScope(ctx, acct.ID)
	if err := syncer.SyncNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	var cleared, reindexed, parts int
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FILTER(WHERE body_state='missing' AND snippet='' AND raw_sha256='' AND body_sha256=''),(SELECT count(*) FROM search_jobs),(SELECT count(*) FROM attachments WHERE sha256='') FROM messages`).Scan(&cleared, &reindexed, &parts); err != nil || cleared != 2 || reindexed != 2 || parts != 2 {
		t.Fatalf("headers cleared=%d index jobs=%d metadata=%d err=%v", cleared, reindexed, parts, err)
	}
	if _, err := st.Pool().Exec(ctx, `UPDATE accounts SET download_scope='full_with_attachments',sync_enabled=true`); err != nil {
		t.Fatal(err)
	}
	syncer.ReconcileScope(ctx, acct.ID)
	if err := syncer.SyncNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	var refill int
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FROM body_jobs`).Scan(&refill); err != nil || refill != 2 {
		t.Fatalf("POP3 requeued=%d err=%v", refill, err)
	}
	// The server retains a local-only deletion across subsequent polls.
	for _, stage := range []string{"trash", "permanent"} {
		if err := messages.Delete(ctx, rows[0].ID); err != nil {
			t.Fatal(err)
		}
		if err := syncer.SyncNow(ctx, acct.ID); err != nil {
			t.Fatal(err)
		}
		if n, err := st.CountMessagesInMailbox(ctx, inbox.ID); err != nil || n != 1 {
			t.Fatalf("inbox after %s delete and poll=%d err=%v", stage, n, err)
		}
	}
	if _, err := st.Pool().Exec(ctx, `UPDATE accounts SET pop3_delete_on_server=true`); err != nil {
		t.Fatal(err)
	}
	for _, uidl := range []string{"uidl-one", "uidl-two", "gone"} {
		if _, err := st.EnqueuePendingOp(ctx, sqlcgen.EnqueuePendingOpParams{ID: uuid.New(), AccountID: acct.ID, Kind: "pop3_delete", Payload: []byte(fmt.Sprintf(`{"uidl":%q}`, uidl))}); err != nil {
			t.Fatal(err)
		}
	}
	fake.mu.Lock()
	fake.rejectDelete = 2
	fake.mu.Unlock()
	if err := syncer.ProcessOpsNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FROM pending_ops WHERE payload->>'uidl'='uidl-two' AND attempts=1 AND status='pending'`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("failed DELE retries=%d err=%v", pending, err)
	}
	fake.mu.Lock()
	committed := fake.deleted[1] && !fake.deleted[2]
	fake.rejectDelete = 0
	fake.rejectQuit = true
	fake.mu.Unlock()
	if !committed {
		t.Fatal("successful DELE missing at QUIT")
	}
	if _, err := st.Pool().Exec(ctx, `UPDATE pending_ops SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ProcessOpsNow(ctx, acct.ID); err == nil {
		t.Fatal("expected interrupted QUIT")
	}
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FROM pending_ops`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending after disconnect=%d err=%v", pending, err)
	}
	fake.mu.Lock()
	fake.rejectQuit = false
	fake.mu.Unlock()
	if _, err := st.Pool().Exec(ctx, `UPDATE pending_ops SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ProcessOpsNow(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool().QueryRow(ctx, `SELECT count(*) FROM pending_ops`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after retry=%d err=%v", pending, err)
	}
}
