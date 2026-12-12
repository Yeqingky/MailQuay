package compose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/events"
	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/Yeqingky/MailQuay/internal/mailsession"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/netpace"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/settings"
	"github.com/Yeqingky/MailQuay/internal/smtpclient"
	"github.com/Yeqingky/MailQuay/internal/storage"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

var (
	// ErrNotFound is returned for missing drafts or outbox rows.
	ErrNotFound = errors.New("draft not found")
	// ErrRevisionConflict means the draft was changed elsewhere.
	ErrRevisionConflict = errors.New("draft revision conflict")
	// ErrInvalidDraft is returned for invalid compose input.
	ErrInvalidDraft = errors.New("invalid draft")
	// ErrInvalidUpload marks upload payloads rejected for size or lookup
	// reasons. Only errors carrying it are safe to show to the client.
	ErrInvalidUpload = errors.New("invalid upload")
	// ErrNotRetryable means the outbox row is not in a failed state, so a
	// retry would duplicate or resurrect a send.
	ErrNotRetryable = errors.New("outbox is not retryable")
)

// DraftInput is the editable draft payload.
type DraftInput struct {
	AccountID     uuid.UUID
	ReplyTo       string
	InReplyTo     string
	To            []string
	Cc            []string
	Bcc           []string
	Subject       string
	BodyText      string
	BodyHTML      string
	AttachmentIDs []uuid.UUID
	Revision      int32
}

// SendInput starts delivery for a draft.
type SendInput struct {
	AccountID   *uuid.UUID
	Revision    *int
	DraftID     uuid.UUID
	ScheduledAt *time.Time
}

// DraftAttachment is stored in drafts.attachments.
type DraftAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

type draftHeaders struct {
	To         []string `json:"to"`
	Cc         []string `json:"cc"`
	Bcc        []string `json:"bcc"`
	ReplyTo    string   `json:"replyTo,omitempty"`
	Subject    string   `json:"subject"`
	References []string `json:"references,omitempty"`
}

// Service manages drafts, sending and the outbox.
type Service struct {
	store    *store.Store
	accounts *account.Service
	settings *settings.Service
	messages *message.Service
	blobs    *storage.Store
	hub      *events.Hub
	logger   *slog.Logger
	pacer    *netpace.Pacer
	sessions *mailsession.Pool
	trigger  chan uuid.UUID

	smtpMu       sync.Mutex
	smtpSessions map[uuid.UUID]*smtpclient.Session
}

// NewService builds the compose service.
func NewService(st *store.Store, accounts *account.Service,
	settingsSvc *settings.Service, messages *message.Service, blobs *storage.Store,
	hub *events.Hub, logger *slog.Logger, pacer *netpace.Pacer, sessions *mailsession.Pool) *Service {
	return &Service{
		store: st, accounts: accounts, settings: settingsSvc,
		messages: messages, blobs: blobs, hub: hub, logger: logger, pacer: pacer,
		sessions: sessions, trigger: make(chan uuid.UUID, 32),
		smtpSessions: make(map[uuid.UUID]*smtpclient.Session),
	}
}

// Close closes every reusable SMTP connection.
func (s *Service) Close() {
	s.smtpMu.Lock()
	sessions := s.smtpSessions
	s.smtpSessions = make(map[uuid.UUID]*smtpclient.Session)
	s.smtpMu.Unlock()
	for _, session := range sessions {
		session.Close()
	}
}

// ForgetAccount closes the account's reusable SMTP connection.
func (s *Service) ForgetAccount(accountID uuid.UUID) {
	s.smtpMu.Lock()
	session := s.smtpSessions[accountID]
	delete(s.smtpSessions, accountID)
	s.smtpMu.Unlock()
	if session != nil {
		session.Close()
	}
}

func (s *Service) smtpSession(accountID uuid.UUID) *smtpclient.Session {
	s.smtpMu.Lock()
	defer s.smtpMu.Unlock()
	session := s.smtpSessions[accountID]
	if session == nil {
		session = smtpclient.NewSession()
		s.smtpSessions[accountID] = session
	}
	return session
}

// dialIMAP paces connection attempts before dialing. The account pool enforces
// the per-account connection limit.
func (s *Service) dialIMAP(ctx context.Context, cfg imapclient.Config) (*imapclient.Client, error) {
	if err := s.pacer.Wait(ctx, cfg.Address); err != nil {
		return nil, err
	}
	return imapclient.Dial(ctx, cfg)
}

// imapDialer returns the account session's quota-managed connection dialer.
func (s *Service) imapDialer(acct sqlcgen.Account, creds account.Credentials) mailsession.DialFunc {
	cfg := imapclient.Config{
		Address: deref(acct.ImapAddr), Security: acct.ImapSecurity, Username: acct.Username,
		Password: creds.Password, AccessToken: creds.AccessToken, Timeout: 30 * time.Second,
	}
	return func(ctx context.Context, _ bool) (*imapclient.Client, error) {
		return s.dialIMAP(ctx, cfg)
	}
}

// List returns drafts ordered by update time.
func (s *Service) List(ctx context.Context, accountID *uuid.UUID) ([]sqlcgen.Draft, error) {
	return s.store.ListDrafts(ctx, sqlcgen.ListDraftsParams{AccountID: accountID, PageLimit: 200})
}

// Get loads a draft.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (sqlcgen.Draft, error) {
	draft, err := s.store.GetDraft(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.Draft{}, ErrNotFound
		}
		return sqlcgen.Draft{}, fmt.Errorf("load draft: %w", err)
	}
	return draft, nil
}

// Create makes a new local draft.
func (s *Service) Create(ctx context.Context, in DraftInput) (sqlcgen.Draft, error) {
	if err := s.validateAccount(ctx, in.AccountID); err != nil {
		return sqlcgen.Draft{}, err
	}
	headers, err := encodeHeaders(in)
	if err != nil {
		return sqlcgen.Draft{}, err
	}
	attachments, err := s.resolveAttachments(ctx, in.AttachmentIDs)
	if err != nil {
		return sqlcgen.Draft{}, err
	}
	contentHash := hashContent(in, attachments)
	draft, err := s.store.CreateDraft(ctx, sqlcgen.CreateDraftParams{
		ID: uuid.MustParse(platform.NewID()), AccountID: in.AccountID,
		InReplyTo: in.InReplyTo, Headers: headers, BodyText: in.BodyText, BodyHtml: in.BodyHTML,
		Attachments: attachments, Revision: 1, ContentHash: contentHash, Origin: "new",
		SyncState: "local", Status: "editing",
	})
	if err != nil {
		return sqlcgen.Draft{}, fmt.Errorf("create draft: %w", err)
	}
	return draft, nil
}

// Lock the draft before its queue rows. A concurrent claim may change a
// pending row to sending while we wait, so check the locked row's status.
func lockEditableDraft(ctx context.Context, q *sqlcgen.Queries, id uuid.UUID) error {
	status, err := q.LockDraft(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status == "sent" {
		return ErrRevisionConflict
	}
	states, err := q.LockDraftDeliveries(ctx, id)
	if err != nil {
		return err
	}
	for _, state := range states {
		if state == "sending" || state == "sent" {
			return ErrRevisionConflict
		}
	}
	return nil
}

// Update saves draft content with optimistic revision checking.
func (s *Service) Update(ctx context.Context, id uuid.UUID, in DraftInput) (sqlcgen.Draft, error) {
	current, err := s.Get(ctx, id)
	if err != nil {
		return sqlcgen.Draft{}, err
	}
	if in.Revision == 0 {
		in.Revision = current.Revision
	}
	if in.AccountID != current.AccountID {
		if err := s.validateAccount(ctx, in.AccountID); err != nil {
			return sqlcgen.Draft{}, err
		}
	}
	headers, err := encodeHeaders(in)
	if err != nil {
		return sqlcgen.Draft{}, err
	}
	attachments, err := s.resolveAttachments(ctx, in.AttachmentIDs)
	if err != nil {
		return sqlcgen.Draft{}, err
	}
	contentHash := hashContent(in, attachments)
	var draft sqlcgen.Draft
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if err := lockEditableDraft(ctx, q, id); err != nil {
			return err
		}
		if err := q.DeleteOutboxByDraft(ctx, id); err != nil {
			return err
		}
		var updateErr error
		draft, updateErr = q.UpdateDraft(ctx, sqlcgen.UpdateDraftParams{AccountID: in.AccountID,
			ID:        id,
			InReplyTo: in.InReplyTo, Headers: headers, BodyText: in.BodyText, BodyHtml: in.BodyHTML,
			Attachments: attachments, ContentHash: contentHash, Revision: in.Revision,
		})
		return updateErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.Draft{}, ErrRevisionConflict
		}
		return sqlcgen.Draft{}, fmt.Errorf("update draft: %w", err)
	}
	return draft, nil
}

// Delete removes a draft.
func (s *Service) Delete(ctx context.Context, id uuid.UUID) error {
	return s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if err := lockEditableDraft(ctx, q, id); err != nil {
			return err
		}
		if err := q.DeleteOutboxByDraft(ctx, id); err != nil {
			return err
		}
		return q.DeleteDraft(ctx, id)
	})
}

// Send queues a draft for delivery.
func (s *Service) Send(ctx context.Context, in SendInput) (sqlcgen.Outbox, error) {
	draft, err := s.Get(ctx, in.DraftID)
	if err != nil {
		return sqlcgen.Outbox{}, err
	}
	if (in.AccountID != nil && draft.AccountID != *in.AccountID) || (in.Revision != nil && int(draft.Revision) != *in.Revision) {
		return sqlcgen.Outbox{}, ErrRevisionConflict
	}
	if draft.Status == "sent" || draft.Status == "copy_failed" {
		return sqlcgen.Outbox{}, fmt.Errorf("%w: draft was already sent", ErrInvalidDraft)
	}
	if err := s.validateAccount(ctx, draft.AccountID); err != nil {
		return sqlcgen.Outbox{}, err
	}
	var hd draftHeaders
	_ = json.Unmarshal(draft.Headers, &hd)
	if len(hd.To) == 0 && len(hd.Cc) == 0 && len(hd.Bcc) == 0 {
		return sqlcgen.Outbox{}, fmt.Errorf("%w: draft has no recipients", ErrInvalidDraft)
	}
	acct, err := s.accounts.Get(ctx, draft.AccountID)
	if err != nil {
		return sqlcgen.Outbox{}, err
	}
	messageID := makeMessageID(acct.Email)
	status := "pending"
	next := time.Now().UTC()
	var scheduled *time.Time
	if in.ScheduledAt != nil && in.ScheduledAt.After(time.Now().UTC()) {
		t := in.ScheduledAt.UTC()
		scheduled = &t
		status = "scheduled"
		next = t
	}
	var outbox sqlcgen.Outbox
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if err := lockEditableDraft(ctx, q, draft.ID); err != nil {
			return err
		}
		n, err := q.ReserveDraft(ctx, sqlcgen.ReserveDraftParams{ID: draft.ID, AccountID: draft.AccountID, Revision: draft.Revision})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrRevisionConflict
		}
		if err := q.DeleteOutboxByDraft(ctx, draft.ID); err != nil {
			return err
		}
		outbox, err = q.CreateOutbox(ctx, sqlcgen.CreateOutboxParams{
			ID: uuid.MustParse(platform.NewID()), AccountID: draft.AccountID,
			DraftID: draft.ID, MessageIDHeader: messageID, Status: status,
			ScheduledAt: scheduled, NextAttemptAt: next,
		})
		return err
	})
	if err != nil {
		return sqlcgen.Outbox{}, fmt.Errorf("create outbox: %w", err)
	}
	s.publishOutbox(outbox)
	if status == "pending" {
		s.triggerWorker(outbox.ID)
	}
	return outbox, nil
}

// ListOutbox returns active outbox records.
func (s *Service) ListOutbox(ctx context.Context) ([]sqlcgen.Outbox, error) {
	return s.store.ListOutbox(ctx)
}

// Retry resets a failed outbox record. Any other state (sent, cancelled,
// scheduled, pending, sending) is rejected, so a retry cannot duplicate a
// delivery or fire a scheduled message early.
func (s *Service) Retry(ctx context.Context, id uuid.UUID) error {
	if _, err := s.store.GetOutbox(ctx, id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	// The WHERE clause on status keeps the check atomic with the worker.
	updated, err := s.store.RetryOutbox(ctx, sqlcgen.RetryOutboxParams{ID: id, NextAttemptAt: time.Now().UTC(), LastError: ""})
	if err != nil {
		return err
	}
	if updated == 0 {
		return ErrNotRetryable
	}
	s.triggerWorker(id)
	return nil
}

// RetryDeliveryTask targets only the delivery that produced this failure.
// A copy failure keeps its accepted phase through every subsequent claim.
func (s *Service) RetryDeliveryTask(ctx context.Context, id, accountID uuid.UUID) error {
	err := s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		n, err := q.RetryDeliveryTask(ctx, sqlcgen.RetryDeliveryTaskParams{ID: id, AccountID: accountID})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotRetryable
		}
		return q.DismissTask(ctx, id)
	})
	if err != nil {
		return err
	}
	s.hub.Publish("task.removed", map[string]any{"taskId": id.String()})
	s.triggerWorker(id)
	return nil
}

// Cancel stops a pending or scheduled send while keeping the draft.
func (s *Service) Cancel(ctx context.Context, id uuid.UUID) error {
	outbox, err := s.store.GetOutbox(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if err := lockEditableDraft(ctx, q, outbox.DraftID); err != nil {
			return err
		}
		n, err := q.CancelOutbox(ctx, id)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrRevisionConflict
		}
		if err := q.CancelTask(ctx, id); err != nil {
			return err
		}
		return q.SetDraftStatus(ctx, sqlcgen.SetDraftStatusParams{ID: outbox.DraftID, Status: "editing"})
	})
	if err != nil {
		return err
	}
	s.hub.Publish("task.removed", map[string]any{"taskId": id.String()})
	outbox.Status = "cancelled"
	s.publishOutbox(outbox)
	return nil
}

// Reschedule moves a scheduled send.
func (s *Service) Reschedule(ctx context.Context, id uuid.UUID, scheduledAt time.Time) (sqlcgen.Outbox, error) {
	outbox, err := s.store.RescheduleOutbox(ctx, sqlcgen.RescheduleOutboxParams{ID: id, ScheduledAt: &scheduledAt})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlcgen.Outbox{}, ErrNotFound
		}
		return sqlcgen.Outbox{}, err
	}
	s.publishOutbox(outbox)
	return outbox, nil
}

func (s *Service) validateAccount(ctx context.Context, accountID uuid.UUID) error {
	if accountID == uuid.Nil {
		return errors.New("accountId is required")
	}
	_, err := s.accounts.Get(ctx, accountID)
	return err
}

func (s *Service) resolveAttachments(ctx context.Context, ids []uuid.UUID) (json.RawMessage, error) {
	if len(ids) == 0 {
		return json.RawMessage("[]"), nil
	}
	rows, err := s.store.ListUploadedAttachments(ctx, ids)
	if err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, fmt.Errorf("%w: one or more attachments were not found", ErrInvalidDraft)
	}
	out := make([]DraftAttachment, 0, len(rows))
	for _, row := range rows {
		out = append(out, DraftAttachment{
			ID: row.ID.String(), Filename: row.Filename, ContentType: row.ContentType,
			Size: row.Size, SHA256: row.Sha256,
		})
	}
	raw, _ := json.Marshal(out)
	return raw, nil
}

// Upload stores an attachment and returns its metadata.
func (s *Service) Upload(ctx context.Context, filename, contentType string, data []byte) (sqlcgen.UploadedAttachment, error) {
	if limit := s.settings.MaxAttachmentBytes(); int64(len(data)) > limit {
		return sqlcgen.UploadedAttachment{}, fmt.Errorf("%w: attachment exceeds the %d byte limit", ErrInvalidUpload, limit)
	}
	sha, err := s.blobs.PutBlob(data)
	if err != nil {
		return sqlcgen.UploadedAttachment{}, err
	}
	return s.store.CreateUploadedAttachment(ctx, sqlcgen.CreateUploadedAttachmentParams{
		ID: uuid.MustParse(platform.NewID()), Filename: sanitizeFilename(filename),
		ContentType: defaultContentType(contentType), Size: int64(len(data)), Sha256: sha,
	})
}

func encodeHeaders(in DraftInput) (json.RawMessage, error) {
	if _, err := parseAddressList(in.To); err != nil {
		return nil, err
	}
	if _, err := parseAddressList(in.Cc); err != nil {
		return nil, err
	}
	if _, err := parseAddressList(in.Bcc); err != nil {
		return nil, err
	}
	replyTo := strings.TrimSpace(in.ReplyTo)
	if replyTo != "" {
		if _, err := parseAddressList([]string{replyTo}); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(draftHeaders{To: in.To, Cc: in.Cc, Bcc: in.Bcc, ReplyTo: replyTo, Subject: in.Subject})
	return raw, err
}

func hashContent(in DraftInput, attachments json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(in.Subject))
	h.Write([]byte{0})
	h.Write([]byte(in.BodyText))
	h.Write([]byte{0})
	h.Write([]byte(in.BodyHTML))
	h.Write([]byte{0})
	h.Write([]byte(in.ReplyTo))
	h.Write([]byte{0})
	h.Write(attachments)
	return hex.EncodeToString(h.Sum(nil))
}

func makeMessageID(email string) string {
	domain := "mailquay.local"
	if _, err := mail.ParseAddress(email); err == nil {
		parts := strings.SplitN(email, "@", 2)
		if len(parts) == 2 && parts[1] != "" {
			domain = parts[1]
		}
	}
	id, _ := uuid.NewV7()
	return "<" + id.String() + "@" + domain + ">"
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "_")
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\x00", "")
	name = strings.TrimSpace(name)
	if name == "" {
		return "attachment"
	}
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}

func defaultContentType(ctype string) string {
	if strings.TrimSpace(ctype) == "" {
		return "application/octet-stream"
	}
	return ctype
}

func (s *Service) publishOutbox(outbox sqlcgen.Outbox) {
	payload := map[string]any{
		"outboxId": outbox.ID.String(), "status": outbox.Status, "draftId": outbox.DraftID.String(),
	}
	if outbox.LastError != "" {
		payload["error"] = outbox.LastError
	}
	s.hub.Publish("outbox.updated", payload)
}
