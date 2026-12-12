package sync

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/mailbox"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/mime"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/pop3client"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

func (s *Service) pop3Config(acct sqlcgen.Account, creds account.Credentials) pop3client.Config {
	addr := ""
	if acct.Pop3Addr != nil {
		addr = *acct.Pop3Addr
	}
	return pop3client.Config{
		Address: addr, Security: acct.Pop3Security, Username: acct.Username,
		Password: creds.Password, Timeout: 30 * time.Second,
	}
}

func (s *Service) syncPOP3(ctx context.Context, acct sqlcgen.Account, creds account.Credentials) (err error) {
	taskStarted := false
	defer func() {
		if err != nil && taskStarted {
			s.failTaskForAccount(ctx, "mailbox_sync", acct.ID, err)
		}
	}()
	inbox, err := s.mailboxes.EnsureMailbox(ctx, acct.ID, "inbox", "INBOX", "Inbox", false)
	if err != nil {
		return err
	}
	for _, spec := range []struct{ role, path, name string }{
		{"sent", "Sent", "Sent"},
		{"drafts", "Drafts", "Drafts"},
		{"trash", "Trash", "Trash"},
	} {
		if _, err := s.mailboxes.EnsureMailbox(ctx, acct.ID, spec.role, spec.path, spec.name, true); err != nil {
			return err
		}
	}
	client, err := s.dialPOP3(ctx, s.pop3Config(acct, creds))
	if err != nil {
		return fmt.Errorf("connect pop3: %w", err)
	}
	defer client.Close()
	_, _, err = client.Stat(ctx)
	if err != nil {
		return fmt.Errorf("pop3 stat: %w", err)
	}
	infos, err := client.UIDL(ctx)
	if err != nil {
		return fmt.Errorf("pop3 uidl: %w", err)
	}
	knownRows, err := s.store.ListPOP3Messages(ctx, acct.ID)
	if err != nil {
		return err
	}
	deleted, err := s.store.ListPOP3Deletions(ctx, acct.ID)
	if err != nil {
		return err
	}
	known := make(map[string]bool, len(knownRows)+len(deleted))
	for _, uidl := range deleted {
		known[uidl] = true
	}
	for _, row := range knownRows {
		if row.Pop3Uidl != nil {
			known[*row.Pop3Uidl] = true
		}
	}
	if err := s.startTask(ctx, "mailbox_sync", &acct.ID, 0, int32(len(infos)), "polling POP3"); err != nil {
		s.logger.Debug("start pop3 task", "error", err)
	} else {
		taskStarted = true
	}
	// A first POP3 poll imports the whole mailbox; coalesce those notifications
	// like the IMAP bulk path does.
	bulk := newBulkEvents(len(infos)-len(known) > bulkEventThreshold)
	defer func() {
		if bulk.pending() {
			s.hub.Publish("mailbox.updated", mailboxProgressEvent(inbox, acct))
		}
	}()
	seen := make(map[string]struct{}, len(infos))
	processed := int32(0)
	for _, info := range infos {
		seen[info.UIDL] = struct{}{}
		if known[info.UIDL] {
			processed++
			continue
		}
		if info.Oversized {
			s.logger.Warn("skip oversized pop3 message", "uidl", info.UIDL, "size", info.Size)
			processed++
			s.updateTask(ctx, "mailbox_sync", &acct.ID, processed, int32(len(infos)), "polling POP3")
			continue
		}
		if err := s.importPOP3Message(ctx, client, acct, inbox, info, bulk); err != nil {
			s.logger.Warn("import pop3 message", "uidl", info.UIDL, "error", err)
		}
		processed++
		s.updateTask(ctx, "mailbox_sync", &acct.ID, processed, int32(len(infos)), "polling POP3")
	}
	var forgotten []string
	for _, uidl := range deleted {
		if _, exists := seen[uidl]; !exists {
			forgotten = append(forgotten, uidl)
		}
	}
	if len(forgotten) > 0 {
		if err := s.store.ForgetPOP3Deletions(ctx, sqlcgen.ForgetPOP3DeletionsParams{AccountID: acct.ID, Uidls: forgotten}); err != nil {
			return err
		}
	}
	for _, row := range knownRows {
		if row.MailboxID != inbox.ID || row.Pop3Uidl == nil {
			continue
		}
		if _, remains := seen[*row.Pop3Uidl]; remains {
			continue
		}
		msg, err := s.store.GetMessage(ctx, row.ID)
		if err != nil || msg.MailboxID != inbox.ID || msg.LocalFlag || msg.PreservedAt != nil {
			continue
		}
		if err := s.messages.DeleteLocal(ctx, msg); err != nil {
			s.logger.Debug("remove vanished pop3 message", "message", row.ID, "error", err)
		}
	}
	now := time.Now().UTC()
	if err := s.store.UpdateMailboxState(ctx, sqlcgen.UpdateMailboxStateParams{
		ID: inbox.ID, Uidvalidity: nil, Uidnext: nil, Highestmodseq: nil,
		SyncState: "idle", LastSyncedAt: &now, LastError: "",
	}); err != nil {
		return err
	}
	if _, err := s.mailboxes.RefreshCounts(ctx, inbox.ID); err != nil {
		s.logger.Debug("refresh pop3 counts", "error", err)
	}
	refreshed, _ := s.store.GetMailbox(ctx, inbox.ID)
	s.hub.Publish("mailbox.updated", map[string]any{
		"mailboxId": inbox.ID.String(), "unread": refreshed.Unread, "total": refreshed.Total, "syncState": "idle",
	})
	bulk.clear()
	s.completeTask(ctx, "mailbox_sync", &acct.ID)
	return nil
}

func (s *Service) importPOP3Message(ctx context.Context, client *pop3client.Client, acct sqlcgen.Account, mb sqlcgen.Mailbox, info pop3client.MessageInfo, bulk *bulkEvents) error {
	var raw []byte
	var err error
	if acct.DownloadScope == "headers" {
		raw, err = client.Top(ctx, info.Number, 0)
		if err != nil {
			raw, err = client.Retr(ctx, info.Number)
		}
	} else {
		raw, err = client.Retr(ctx, info.Number)
	}
	if err != nil {
		return fmt.Errorf("fetch pop3 message: %w", err)
	}
	parsed, err := mime.Parse(raw, mime.Options{
		MaxAttachmentBytes: s.settings.MaxAttachmentBytes(),
		KeepAttachmentData: acct.DownloadScope == "full_with_attachments",
		KeepInlineImages:   acct.DownloadScope != "headers",
	})
	if err != nil {
		parsed = &mime.Parsed{Subject: "(unparsed message)"}
	}
	if acct.InitialSyncCutoffAt != nil && !parsed.SentAt.IsZero() && parsed.SentAt.Before(*acct.InitialSyncCutoffAt) {
		return nil
	}
	if acct.DownloadScope == "headers" {
		parsed.Text, parsed.HTML = "", ""
		parsed.Attachments = nil
	}
	rawSHA, bodySHA := "", ""
	bodyState, attachmentState := "missing", "missing"
	dedupe := "u:" + mb.ID.String() + ":uidl:" + info.UIDL
	id := uuid.MustParse(platform.NewID())
	var attachments []sqlcgen.InsertAttachmentParams
	if acct.DownloadScope != "headers" {
		dedupe = message.DedupeKey("", parsed.MessageID, fmt.Sprintf("%x", sha256.Sum256(raw)), mb.ID.String(), nil)
		cache := raw
		partial := false
		if acct.DownloadScope == "full_no_attachments" {
			if omit := omittedParts(parsed); len(omit) > 0 {
				partial = true
				cache, err = mime.WithoutAttachments(raw, omit)
				if err != nil {
					return err
				}
			}
		} else {
			attachmentState = "cached"
		}
		sha, err := s.storage.PutBlob(cache)
		if err != nil {
			return err
		}
		if partial {
			bodySHA = sha
		} else {
			rawSHA = sha
		}
		bodyState = "cached"
		if parsed.Text != "" {
			_ = s.storage.PutText(sha, []byte(parsed.Text))
		}
		attachments, err = s.prepareAttachments(id, parsed, nil)
		if err != nil {
			return err
		}
	}
	fromJSON, _ := json.Marshal(addressMapMime(parsed.From))
	toJSON, _ := json.Marshal(addressListMime(parsed.To))
	ccJSON, _ := json.Marshal(addressListMime(parsed.Cc))
	bccJSON, _ := json.Marshal(addressListMime(parsed.Bcc))
	var sentAt *time.Time
	if !parsed.SentAt.IsZero() {
		t := parsed.SentAt.UTC()
		sentAt = &t
	}
	uidl := info.UIDL
	received := time.Now().UTC()
	if !parsed.SentAt.IsZero() {
		received = parsed.SentAt.UTC()
	}
	var inserted sqlcgen.Message
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		threadID, err := message.ResolveThread(ctx, q, acct.ID, parsed.InReplyTo, parsed.References, parsed.Subject, parsed.MessageID, received)
		if err != nil {
			return err
		}
		row, err := q.UpsertPOP3Message(ctx, sqlcgen.UpsertPOP3MessageParams{
			ID: id, AccountID: acct.ID, MailboxID: mb.ID, Pop3Uidl: &uidl,
			MessageIDHeader: parsed.MessageID, DedupeKey: dedupe, InReplyTo: message.NormalizeMessageID(parsed.InReplyTo),
			ReferencesList: message.NormalizeReferences(parsed.References), Subject: parsed.Subject, FromAddr: fromJSON,
			ToAddrs: toJSON, CcAddrs: ccJSON, BccAddrs: bccJSON, SentAt: sentAt,
			ReceivedAt: received, Size: int64(len(raw)), Flags: []string{}, Snippet: snippet(parsed),
			HasAttachments: len(parsed.Attachments) > 0, RawSha256: rawSHA,
			BodyState: bodyState, AttachmentsState: attachmentState, BodySha256: bodySHA,
		})
		if err != nil {
			return err
		}
		if row.ID != id {
			return nil
		}
		inserted = row
		for _, att := range attachments {
			if _, err := q.InsertAttachment(ctx, att); err != nil {
				return err
			}
		}
		if threadID != nil {
			if err := q.UpdateMessageThread(ctx, sqlcgen.UpdateMessageThreadParams{ID: row.ID, ThreadID: threadID}); err != nil {
				return err
			}
			inserted.ThreadID = threadID
			if err := q.IncrementThread(ctx, sqlcgen.IncrementThreadParams{ID: *threadID, LastMessageAt: received}); err != nil {
				return err
			}
		}
		if parsed.Text != "" {
			_ = q.UpdateMessageSnippet(ctx, sqlcgen.UpdateMessageSnippetParams{ID: row.ID, Snippet: snippet(parsed)})
		}
		_, err = q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{
			ID: uuid.MustParse(platform.NewID()), MessageID: row.ID, Op: "index",
		})
		return err
	})
	if err != nil {
		return err
	}
	if inserted.ID == uuid.Nil {
		return nil
	}
	if bulk == nil {
		s.hub.Publish("message.new", messageEventPayload(inserted, acct, mb))
	} else if bulk.due() {
		s.hub.Publish("mailbox.updated", mailboxProgressEvent(mb, acct))
	}
	return nil
}

func snippet(parsed *mime.Parsed) string {
	text := parsed.Text
	if text == "" {
		text = parsed.Subject
	}
	runes := []rune(text)
	for i, r := range runes {
		if r == '\n' || r == '\r' || r == '\t' {
			runes[i] = ' '
		}
	}
	if len(runes) > 180 {
		runes = runes[:180]
	}
	return string(runes)
}

func addressMapMime(addr mime.Address) map[string]string {
	out := map[string]string{"email": addr.Email}
	if addr.Name != "" {
		out["name"] = addr.Name
	}
	return out
}

func addressListMime(addrs []mime.Address) []map[string]string {
	out := make([]map[string]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, addressMapMime(a))
	}
	return out
}

var _ = mailbox.SystemRole
