package message

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/events"
	"github.com/Yeqingky/MailQuay/internal/mime"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/storage"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

var (
	// ErrNotFound is returned for missing messages.
	ErrNotFound = errors.New("message not found")
	// ErrNoDeleteTarget is returned when an IMAP account has neither a Trash
	// nor a Junk folder, so deleting would destroy the message instead of
	// moving it. The account settings must point the Trash role at a folder.
	ErrNoDeleteTarget = errors.New("no trash folder is configured for this account")
	// ErrContentUnavailable means the body could not be fetched.
	ErrContentUnavailable = errors.New("message content unavailable")
	// ErrInvalidQuery marks list parameters rejected for being incomplete or
	// malformed. Only errors carrying it are safe to show to the client.
	ErrInvalidQuery = errors.New("invalid query")
	// ErrInvalidTarget marks move targets that belong to another account.
	ErrInvalidTarget = errors.New("invalid target mailbox")
	ErrPreserved     = errors.New("confirm deletion of the preserved local copy")
)

// Body is the presentation form of a message body.
type Body struct {
	HTML                string
	Text                string
	RemoteImagesBlocked bool
	FetchedFromServer   bool
	Attachments         []sqlcgen.Attachment
}

// Content is implemented by the sync service.
type Content interface {
	Body(ctx context.Context, msg sqlcgen.Message, force bool) (Body, error)
	Raw(ctx context.Context, msg sqlcgen.Message) ([]byte, error)
}

// ArchiveIndexer indexes an archive document.
type ArchiveIndexer func(ctx context.Context, entry sqlcgen.LocalArchive) error

// ListOptions filters message listing.
type ListOptions struct {
	View      string
	AccountID *uuid.UUID
	MailboxID *uuid.UUID
	Cursor    string
	Limit     int
}

// Service implements message state changes shared by HTTP and sync.
type Service struct {
	store     *store.Store
	hub       *events.Hub
	content   Content
	archives  *storage.Store
	logger    *slog.Logger
	OnArchive ArchiveIndexer
	// AttachmentLimit returns the current upload/attachment cap.
	AttachmentLimit func() int64
}

// NewService builds the message service.
func NewService(st *store.Store, hub *events.Hub, archives *storage.Store, logger *slog.Logger) *Service {
	return &Service{store: st, hub: hub, archives: archives, logger: logger}
}

// SetContent wires the sync-backed content provider.
func (s *Service) SetContent(content Content) { s.content = content }

// List returns a cursor page.
func (s *Service) List(ctx context.Context, opts ListOptions) ([]sqlcgen.Message, string, error) {
	if opts.Limit <= 0 || opts.Limit > 200 {
		opts.Limit = 50
	}
	received, id, err := DecodeCursor(opts.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalidQuery, err)
	}
	var cursorReceived *time.Time
	var cursorID *uuid.UUID
	if !received.IsZero() {
		cursorReceived = &received
		cursorID = &id
	}
	limit := int32(opts.Limit + 1)
	var items []sqlcgen.Message
	switch opts.View {
	case "mailbox":
		if opts.MailboxID == nil {
			return nil, "", fmt.Errorf("%w: mailboxId is required for the mailbox view", ErrInvalidQuery)
		}
		rows, err := s.store.ListMailboxMessages(ctx, sqlcgen.ListMailboxMessagesParams{
			MailboxID: *opts.MailboxID, CursorReceived: cursorReceived, CursorID: cursorID, PageLimit: limit,
		})
		if err != nil {
			return nil, "", fmt.Errorf("list mailbox messages: %w", err)
		}
		items = rows
	case "unread":
		if opts.MailboxID != nil {
			rows, err := s.store.ListMailboxUnreadMessages(ctx, sqlcgen.ListMailboxUnreadMessagesParams{
				MailboxID: *opts.MailboxID, CursorReceived: cursorReceived, CursorID: cursorID, PageLimit: limit,
			})
			if err != nil {
				return nil, "", fmt.Errorf("list mailbox unread messages: %w", err)
			}
			items = rows
			break
		}
		fallthrough
	case "all", "marked":
		marked := opts.View == "marked"
		params := sqlcgen.ListUnifiedMessagesParams{
			CursorReceived: cursorReceived, CursorID: cursorID, PageLimit: limit, AccountID: opts.AccountID,
		}
		if opts.View == "unread" {
			v := true
			params.Unread = &v
		}
		if marked {
			v := true
			params.Marked = &v
			include := true
			params.IncludePreserved = &include
		}
		rows, err := s.store.ListUnifiedMessages(ctx, params)
		if err != nil {
			return nil, "", fmt.Errorf("list unified messages: %w", err)
		}
		for _, row := range rows {
			items = append(items, messageFromUnified(row))
		}
	case "sent", "trash":
		rows, err := s.store.ListMessagesByRole(ctx, sqlcgen.ListMessagesByRoleParams{
			Role: opts.View, AccountID: opts.AccountID, CursorReceived: cursorReceived,
			CursorID: cursorID, PageLimit: limit,
		})
		if err != nil {
			return nil, "", fmt.Errorf("list %s messages: %w", opts.View, err)
		}
		for _, row := range rows {
			items = append(items, messageFromRoleRow(row))
		}
	default:
		return nil, "", fmt.Errorf("%w: unknown view %q", ErrInvalidQuery, opts.View)
	}
	next := ""
	if len(items) > opts.Limit {
		items = items[:opts.Limit]
		last := items[len(items)-1]
		next = EncodeCursor(last.ReceivedAt, last.ID)
	}
	return items, next, nil
}

// Get loads a message by ID.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (sqlcgen.Message, error) {
	msg, err := s.store.GetMessage(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.Message{}, ErrNotFound
		}
		return sqlcgen.Message{}, fmt.Errorf("load message: %w", err)
	}
	return msg, nil
}

// Body returns the body and attachment metadata, fetching on demand.
func (s *Service) Body(ctx context.Context, id uuid.UUID, force bool) (Body, error) {
	msg, err := s.Get(ctx, id)
	if err != nil {
		return Body{}, err
	}
	if s.content == nil {
		return Body{}, ErrContentUnavailable
	}
	return s.content.Body(ctx, msg, force)
}

// Raw returns the original MIME bytes.
func (s *Service) Raw(ctx context.Context, id uuid.UUID) ([]byte, error) {
	msg, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if s.content == nil {
		return nil, ErrContentUnavailable
	}
	return s.content.Raw(ctx, msg)
}

// Attachments lists attachment metadata for a message.
func (s *Service) Attachments(ctx context.Context, id uuid.UUID) ([]sqlcgen.Attachment, error) {
	return s.store.ListAttachments(ctx, id)
}

// Attachment loads a single attachment.
func (s *Service) Attachment(ctx context.Context, messageID, attachmentID uuid.UUID) (sqlcgen.Attachment, error) {
	att, err := s.store.GetAttachment(ctx, sqlcgen.GetAttachmentParams{MessageID: messageID, ID: attachmentID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.Attachment{}, ErrNotFound
		}
		return sqlcgen.Attachment{}, fmt.Errorf("load attachment: %w", err)
	}
	return att, nil
}

// Update changes read and marked state across all copies with the same dedupe key.
func (s *Service) Update(ctx context.Context, id uuid.UUID, unread, marked *bool) (sqlcgen.Message, error) {
	msg, err := s.Get(ctx, id)
	if err != nil {
		return sqlcgen.Message{}, err
	}
	if unread == nil && marked == nil {
		return msg, nil
	}
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		acct, err := q.GetAccount(ctx, msg.AccountID)
		if err != nil {
			return err
		}
		copies, err := q.GetMessagesByDedupe(ctx, sqlcgen.GetMessagesByDedupeParams{AccountID: msg.AccountID, DedupeKey: msg.DedupeKey})
		if err != nil {
			return err
		}
		for _, row := range copies {
			if unread != nil {
				if err := updateReadState(ctx, q, acct, row, !*unread); err != nil {
					return err
				}
			}
			if marked != nil {
				if !*marked && row.PreservedAt != nil {
					if row.ID == id {
						return ErrPreserved
					}
					continue
				}
				if err := q.SetMessageLocalFlag(ctx, sqlcgen.SetMessageLocalFlagParams{ID: row.ID, LocalFlag: *marked}); err != nil {
					return err
				}
				if *marked && acct.DeletedAt == nil && (row.RawSha256 == "" || row.AttachmentsState != "cached" || !s.archives.HasBlob(row.RawSha256)) {
					if err := q.QueueMarkedBody(ctx, row.ID); err != nil {
						return err
					}
				}
			}
			if _, err := q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.MustParse(platform.NewID()), MessageID: row.ID, Op: "index"}); err != nil {
				return err
			}
		}
		updated, err := q.GetMessage(ctx, id)
		if err != nil {
			return err
		}
		if updated.DedupeKey != msg.DedupeKey {
			return ErrNotFound
		}
		msg = updated
		return nil
	})
	if err != nil {
		return sqlcgen.Message{}, fmt.Errorf("update message flags: %w", err)
	}
	if unread != nil {
		s.refreshDedupeMailboxCounts(ctx, msg)
	}
	s.publishMessage(msg)
	return msg, nil
}

func updateReadState(ctx context.Context, q *sqlcgen.Queries, acct sqlcgen.Account, row sqlcgen.Message, read bool) error {
	flags := toggleFlag(row.Flags, "\\Seen", read)
	if err := q.UpdateMessageFlags(ctx, sqlcgen.UpdateMessageFlagsParams{ID: row.ID, Flags: flags, Keywords: row.Keywords}); err != nil {
		return err
	}
	if acct.DeletedAt != nil || acct.ReceiveProtocol != "imap" || row.PreservedAt != nil || row.Uid == nil {
		return nil
	}
	mb, err := q.GetMailbox(ctx, row.MailboxID)
	if err != nil {
		return err
	}
	if mb.Role == "sent" || mb.LocalOnly || mb.SyncMode == "pull" {
		return nil
	}
	payload, _ := json.Marshal(map[string]any{"add": read, "flags": []string{"\\Seen"}})
	_, err = q.EnqueuePendingOp(ctx, sqlcgen.EnqueuePendingOpParams{
		ID: uuid.MustParse(platform.NewID()), AccountID: row.AccountID, MailboxID: &row.MailboxID,
		MessageID: &row.ID, Uid: row.Uid, Kind: "flags", Payload: payload,
	})
	return err
}

// Move relocates a message locally and queues the IMAP operation.
func (s *Service) Move(ctx context.Context, id, mailboxID uuid.UUID) error {
	msg, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	target, err := s.store.GetMailbox(ctx, mailboxID)
	if err != nil {
		return fmt.Errorf("load target mailbox: %w", err)
	}
	if target.AccountID != msg.AccountID {
		return fmt.Errorf("%w: target mailbox belongs to another account", ErrInvalidTarget)
	}
	acct, err := s.store.GetAccount(ctx, msg.AccountID)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	if mailboxID == msg.MailboxID {
		return nil
	}
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockMessage(ctx, id)
		if err != nil {
			return err
		}
		if row.MailboxID != msg.MailboxID || row.PreservedAt != nil {
			return ErrInvalidTarget
		}
		src, err := q.GetMailbox(ctx, row.MailboxID)
		if err != nil {
			return err
		}
		if err := q.MoveMessage(ctx, sqlcgen.MoveMessageParams{ID: id, MailboxID: mailboxID}); err != nil {
			return err
		}
		if _, err := q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.MustParse(platform.NewID()), MessageID: id, Op: "index"}); err != nil {
			return err
		}
		if acct.ReceiveProtocol == "pop3" && target.Role == "trash" {
			return queuePOP3Delete(ctx, q, acct, row, &row.ID)
		}
		if acct.ReceiveProtocol != "imap" || target.LocalOnly || src.Role == "sent" || src.LocalOnly || src.SyncMode != "full" {
			return nil
		}
		if row.Uid == nil {
			return ErrInvalidTarget
		}
		payload, _ := json.Marshal(map[string]string{"dest": target.Path})
		_, err = q.EnqueuePendingOp(ctx, sqlcgen.EnqueuePendingOpParams{
			ID: uuid.MustParse(platform.NewID()), AccountID: row.AccountID, MailboxID: &row.MailboxID,
			MessageID: &row.ID, Uid: row.Uid, Kind: "move", Payload: payload,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("move message: %w", err)
	}
	srcID := msg.MailboxID
	msg.MailboxID = mailboxID
	s.refreshMailboxCounts(ctx, srcID)
	s.refreshMailboxCounts(ctx, mailboxID)
	s.publishMessage(msg)
	return nil
}

// refreshDedupeMailboxCounts refreshes every mailbox holding a copy of msg.
func (s *Service) refreshDedupeMailboxCounts(ctx context.Context, msg sqlcgen.Message) {
	ids, err := s.store.ListMailboxIDsForDedupe(ctx, sqlcgen.ListMailboxIDsForDedupeParams{
		AccountID: msg.AccountID, DedupeKey: msg.DedupeKey,
	})
	if err != nil {
		s.logger.Warn("list message mailboxes", "message", msg.ID, "error", err)
		ids = []uuid.UUID{msg.MailboxID}
	}
	for _, mailboxID := range ids {
		s.refreshMailboxCounts(ctx, mailboxID)
	}
}

// refreshMailboxCounts recomputes stored total and unread counters and pushes
// them to the sidebar. Read changes, moves and deletes alter the counts
// immediately, but the mailbox sync pass that normally recomputes them can be
// minutes away.
func (s *Service) refreshMailboxCounts(ctx context.Context, mailboxID uuid.UUID) {
	total, err := s.store.CountMessagesInMailbox(ctx, mailboxID)
	if err != nil {
		s.logger.Warn("count mailbox messages", "mailbox", mailboxID, "error", err)
		return
	}
	unread, err := s.store.CountUnreadInMailbox(ctx, mailboxID)
	if err != nil {
		s.logger.Warn("count mailbox unread", "mailbox", mailboxID, "error", err)
		return
	}
	if err := s.store.UpdateMailboxCounts(ctx, sqlcgen.UpdateMailboxCountsParams{
		ID: mailboxID, Total: int32(total), Unread: int32(unread),
	}); err != nil {
		s.logger.Warn("update mailbox counts", "mailbox", mailboxID, "error", err)
		return
	}
	s.hub.Publish("mailbox.updated", map[string]any{
		"mailboxId": mailboxID.String(), "total": total, "unread": unread,
	})
}

// Delete moves a message to the account's Trash folder. A message that is
// already in Trash is removed from the server permanently.
func (s *Service) Delete(ctx context.Context, id uuid.UUID) error {
	msg, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if msg.PreservedAt != nil {
		return s.deleteLocal(ctx, msg, true)
	}
	acct, err := s.store.GetAccount(ctx, msg.AccountID)
	if err != nil {
		return fmt.Errorf("load account: %w", err)
	}
	mb, err := s.store.GetMailbox(ctx, msg.MailboxID)
	if err != nil {
		return fmt.Errorf("load mailbox: %w", err)
	}
	target, targetErr := s.store.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: msg.AccountID, Role: "trash"})
	if targetErr != nil {
		// Servers without a Trash folder usually still expose Junk; keeping the
		// message there leaves it recoverable until the provider cleans it up.
		target, targetErr = s.store.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: msg.AccountID, Role: "junk"})
	}
	if targetErr != nil {
		return ErrNoDeleteTarget
	}
	if mb.ID == target.ID {
		return s.PermanentlyDelete(ctx, msg, acct)
	}
	return s.Move(ctx, id, target.ID)
}

func queuePOP3Delete(ctx context.Context, q *sqlcgen.Queries, acct sqlcgen.Account, msg sqlcgen.Message, reference *uuid.UUID) error {
	if !acct.Pop3DeleteOnServer || msg.Pop3Uidl == nil {
		return nil
	}
	payload, _ := json.Marshal(map[string]string{"uidl": *msg.Pop3Uidl})
	_, err := q.EnqueuePendingOp(ctx, sqlcgen.EnqueuePendingOpParams{
		ID: uuid.MustParse(platform.NewID()), AccountID: msg.AccountID, MailboxID: &msg.MailboxID,
		MessageID: reference, Kind: "pop3_delete", Payload: payload,
	})
	return err
}

// PermanentlyDelete keeps remote deletion independent of the removed row's
// cascading message_id foreign key. A UID-less placeholder is local only.
func (s *Service) PermanentlyDelete(ctx context.Context, msg sqlcgen.Message, acct sqlcgen.Account) error {
	err := s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockMessage(ctx, msg.ID)
		if err != nil {
			return err
		}
		if row.MailboxID != msg.MailboxID || row.PreservedAt != nil {
			return ErrInvalidTarget
		}
		if acct.ReceiveProtocol == "imap" && row.Uid != nil {
			if _, err := q.EnqueuePendingOp(ctx, sqlcgen.EnqueuePendingOpParams{
				ID: uuid.MustParse(platform.NewID()), AccountID: row.AccountID, MailboxID: &row.MailboxID,
				Uid: row.Uid, Kind: "delete", Payload: []byte("{}"),
			}); err != nil {
				return err
			}
		}
		if acct.ReceiveProtocol == "pop3" && row.Pop3Uidl != nil {
			if err := q.RememberPOP3Deletion(ctx, sqlcgen.RememberPOP3DeletionParams{AccountID: acct.ID, Uidl: *row.Pop3Uidl}); err != nil {
				return err
			}
			if err := queuePOP3Delete(ctx, q, acct, row, nil); err != nil {
				return err
			}
		}
		return deleteMessageRow(ctx, q, row.ID)
	})
	if err != nil {
		return fmt.Errorf("permanently delete: %w", err)
	}
	s.hub.Publish("message.removed", map[string]any{"messageId": msg.ID.String(), "mailboxId": msg.MailboxID.String()})
	s.refreshMailboxCounts(ctx, msg.MailboxID)
	return nil
}

func deleteMessageRow(ctx context.Context, q *sqlcgen.Queries, id uuid.UUID) error {
	if err := q.DeleteMessage(ctx, id); err != nil {
		return err
	}
	_, err := q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.MustParse(platform.NewID()), MessageID: id, Op: "delete"})
	return err
}

// DeleteLocal removes the row and queues a search deletion.
func (s *Service) DeleteLocal(ctx context.Context, msg sqlcgen.Message) error {
	return s.deleteLocal(ctx, msg, false)
}

func (s *Service) deleteLocal(ctx context.Context, msg sqlcgen.Message, allPreserved bool) error {
	removed := []sqlcgen.Message{msg}
	if err := s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if allPreserved {
			copies, err := q.GetMessagesByDedupe(ctx, sqlcgen.GetMessagesByDedupeParams{AccountID: msg.AccountID, DedupeKey: msg.DedupeKey})
			if err != nil {
				return err
			}
			removed = nil
			for _, copy := range copies {
				if copy.PreservedAt != nil {
					removed = append(removed, copy)
				}
			}
		}
		for _, row := range removed {
			if err := deleteMessageRow(ctx, q, row.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("delete local message: %w", err)
	}
	for _, row := range removed {
		s.hub.Publish("message.removed", map[string]any{"messageId": row.ID.String(), "mailboxId": row.MailboxID.String()})
	}
	return nil
}

// RefreshMailboxCounts recomputes and publishes the stored counters for a
// mailbox. Callers that remove rows outside Delete/PermanentlyDelete use it to
// keep the sidebar counts correct without waiting for the next sync pass.
func (s *Service) RefreshMailboxCounts(ctx context.Context, mailboxID uuid.UUID) {
	s.refreshMailboxCounts(ctx, mailboxID)
}

// CleanupMovedDuplicates drops UID-less rows that duplicate a synced row of
// the same message in the same mailbox. A local move clears the UID until the
// IMAP MOVE reports the destination UID, so a destination sync pass in that
// window inserts a second copy and leaves the placeholder behind.
func (s *Service) CleanupMovedDuplicates(ctx context.Context) (int, error) {
	ids, err := s.store.ListGhostMessageIDs(ctx)
	if err != nil {
		return 0, fmt.Errorf("list moved duplicates: %w", err)
	}
	removed := 0
	for _, id := range ids {
		msg, err := s.store.GetMessage(ctx, id)
		if err != nil {
			s.logger.Debug("load moved duplicate", "message", id, "error", err)
			continue
		}
		if err := s.DeleteLocal(ctx, msg); err != nil {
			s.logger.Warn("drop moved duplicate", "message", id, "error", err)
			continue
		}
		s.refreshMailboxCounts(ctx, msg.MailboxID)
		removed++
	}
	return removed, nil
}

// Archive copies the full message into local storage.
func (s *Service) Archive(ctx context.Context, id uuid.UUID) (sqlcgen.LocalArchive, error) {
	msg, err := s.Get(ctx, id)
	if err != nil {
		return sqlcgen.LocalArchive{}, err
	}
	if s.content == nil {
		return sqlcgen.LocalArchive{}, ErrContentUnavailable
	}
	raw, err := s.content.Raw(ctx, msg)
	if err != nil {
		return sqlcgen.LocalArchive{}, err
	}
	parsed, err := mime.Parse(raw, mime.Options{MaxAttachmentBytes: s.maxAttachmentBytes(), KeepAttachmentData: true})
	if err != nil {
		return sqlcgen.LocalArchive{}, fmt.Errorf("parse archive source: %w", err)
	}
	sha, err := s.archives.PutBlob(raw)
	if err != nil {
		return sqlcgen.LocalArchive{}, err
	}
	acct, _ := s.store.GetAccount(ctx, msg.AccountID)
	mb, _ := s.store.GetMailbox(ctx, msg.MailboxID)
	attachments := make([]map[string]any, 0, len(parsed.Attachments))
	for i, att := range parsed.Attachments {
		attachments = append(attachments, map[string]any{
			"id":       uuid.NewSHA1(uuid.NameSpaceOID, []byte(sha+att.PartPath)).String(),
			"filename": att.Filename, "contentType": att.ContentType, "size": att.Size,
			"disposition": att.Disposition, "contentId": att.ContentID, "index": i,
		})
	}
	fromJSON, _ := json.Marshal(addressJSON(parsed.From.Name, parsed.From.Email))
	toJSON, _ := json.Marshal(addressesJSON(parsed.To))
	ccJSON, _ := json.Marshal(addressesJSON(parsed.Cc))
	bccJSON, _ := json.Marshal(addressesJSON(parsed.Bcc))
	attsJSON, _ := json.Marshal(attachments)
	textSHA := ""
	if parsed.Text != "" {
		textSHA = sha
		_ = s.archives.PutText(sha, []byte(parsed.Text))
	}
	entry, err := s.store.InsertArchive(ctx, sqlcgen.InsertArchiveParams{
		ID: uuid.MustParse(platform.NewID()), OriginAccountID: &msg.AccountID,
		OriginAccountEmail: acct.Email, OriginMailboxPath: mb.Path,
		MessageIDHeader: msg.MessageIDHeader, Subject: parsed.Subject,
		FromAddr: fromJSON, ToAddrs: toJSON, CcAddrs: ccJSON, BccAddrs: bccJSON,
		SentAt: nullableTime(parsed.SentAt), ReceivedAt: msg.ReceivedAt, Size: int64(len(raw)),
		RawSha256: sha, TextSha256: textSHA, HasAttachments: len(parsed.Attachments) > 0,
		Attachments: attsJSON,
	})
	if err != nil {
		return sqlcgen.LocalArchive{}, fmt.Errorf("insert archive: %w", err)
	}
	if s.OnArchive != nil {
		if err := s.OnArchive(ctx, entry); err != nil {
			s.logger.Warn("index archive", "archive", entry.ID, "error", err)
		}
	}
	s.hub.Publish("archive.created", map[string]any{"archiveId": entry.ID.String()})
	return entry, nil
}

// UpdateSnippet stores a derived snippet.
func (s *Service) UpdateSnippet(ctx context.Context, id uuid.UUID, snippet string) {
	if err := s.store.UpdateMessageSnippet(ctx, sqlcgen.UpdateMessageSnippetParams{ID: id, Snippet: snippet}); err != nil {
		s.logger.Warn("update snippet", "message", id, "error", err)
	}
}

func (s *Service) maxAttachmentBytes() int64 {
	if s.AttachmentLimit != nil {
		return s.AttachmentLimit()
	}
	return 25 << 20
}

func (s *Service) publishMessage(msg sqlcgen.Message) {
	s.hub.Publish("message.updated", map[string]any{
		"messageId": msg.ID.String(), "mailboxId": msg.MailboxID.String(),
		"fields": []string{"flags", "localFlag"},
	})
}

func toggleFlag(flags []string, flag string, add bool) []string {
	out := make([]string, 0, len(flags)+1)
	found := false
	for _, f := range flags {
		if strings.EqualFold(f, flag) {
			found = true
			if !add {
				continue
			}
		}
		out = append(out, f)
	}
	if add && !found {
		out = append(out, flag)
	}
	return out
}

func messageFromUnified(row sqlcgen.ListUnifiedMessagesRow) sqlcgen.Message {
	return sqlcgen.Message{
		ID: row.ID, AccountID: row.AccountID, MailboxID: row.MailboxID, Uid: row.Uid,
		Pop3Uidl: row.Pop3Uidl, Modseq: row.Modseq, MessageIDHeader: row.MessageIDHeader,
		ProviderMsgID: row.ProviderMsgID, DedupeKey: row.DedupeKey, InReplyTo: row.InReplyTo,
		ReferencesList: row.ReferencesList, ThreadID: row.ThreadID, Subject: row.Subject,
		FromAddr: row.FromAddr, ToAddrs: row.ToAddrs, CcAddrs: row.CcAddrs, BccAddrs: row.BccAddrs,
		SentAt: row.SentAt, ReceivedAt: row.ReceivedAt, Size: row.Size, Flags: row.Flags,
		Keywords: row.Keywords, LocalFlag: row.LocalFlag, PreservedAt: row.PreservedAt,
		Snippet: row.Snippet, HasAttachments: row.HasAttachments, RawSha256: row.RawSha256,
		BodyState: row.BodyState, AttachmentsState: row.AttachmentsState,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func addressJSON(name, email string) map[string]string {
	out := map[string]string{"email": email}
	if name != "" {
		out["name"] = name
	}
	return out
}

func addressesJSON(addrs []mime.Address) []map[string]string {
	out := make([]map[string]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, addressJSON(a.Name, a.Email))
	}
	return out
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func messageFromRoleRow(row sqlcgen.ListMessagesByRoleRow) sqlcgen.Message {
	return sqlcgen.Message{
		ID: row.ID, AccountID: row.AccountID, MailboxID: row.MailboxID, Uid: row.Uid,
		Pop3Uidl: row.Pop3Uidl, Modseq: row.Modseq, MessageIDHeader: row.MessageIDHeader,
		ProviderMsgID: row.ProviderMsgID, DedupeKey: row.DedupeKey, InReplyTo: row.InReplyTo,
		ReferencesList: row.ReferencesList, ThreadID: row.ThreadID, Subject: row.Subject,
		FromAddr: row.FromAddr, ToAddrs: row.ToAddrs, CcAddrs: row.CcAddrs, BccAddrs: row.BccAddrs,
		SentAt: row.SentAt, ReceivedAt: row.ReceivedAt, Size: row.Size, Flags: row.Flags,
		Keywords: row.Keywords, LocalFlag: row.LocalFlag, PreservedAt: row.PreservedAt,
		Snippet: row.Snippet, HasAttachments: row.HasAttachments, RawSha256: row.RawSha256,
		BodyState: row.BodyState, AttachmentsState: row.AttachmentsState,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
