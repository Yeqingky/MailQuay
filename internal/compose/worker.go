package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"strings"
	"sync"
	"time"

	smtp "github.com/emersion/go-smtp"
	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/smtpclient"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

const (
	outboxLease         = 6 * time.Minute
	outboxDispatchLimit = 4
)

// Run starts the outbox dispatcher.
func (s *Service) Run(ctx context.Context) {

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	var wg sync.WaitGroup
	sem := make(chan struct{}, outboxDispatchLimit)
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-ticker.C:
			s.reapSMTPSessions(time.Now())
			s.dispatch(ctx, sem, &wg)
		case <-s.trigger:
			s.dispatch(ctx, sem, &wg)
		}
	}
}

func (s *Service) reapSMTPSessions(now time.Time) {
	s.smtpMu.Lock()
	sessions := make([]*smtpclient.Session, 0, len(s.smtpSessions))
	for _, session := range s.smtpSessions {
		sessions = append(sessions, session)
	}
	s.smtpMu.Unlock()
	for _, session := range sessions {
		session.CloseIfIdle(now)
	}
}

func (s *Service) triggerWorker(id uuid.UUID) {
	select {
	case s.trigger <- id:
	default:
	}
}

func (s *Service) dispatch(ctx context.Context, sem chan struct{}, wg *sync.WaitGroup) {
	// Only the dispatcher takes slots. Workers can only increase availability.
	available := cap(sem) - len(sem)
	if available == 0 {
		return
	}
	lease := time.Now().UTC().Add(outboxLease)
	rows, err := s.store.ClaimDueOutbox(ctx, sqlcgen.ClaimDueOutboxParams{LeaseUntil: &lease, Limit: int32(available)})
	if err != nil {
		s.logger.Warn("claim outbox", "error", err)
		return
	}
	for _, row := range rows {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		wg.Add(1)
		go func(outbox sqlcgen.Outbox) {
			defer wg.Done()
			defer func() {
				<-sem
				s.triggerWorker(outbox.ID)
			}()
			sendCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			s.sendOne(sendCtx, outbox)
		}(row)
	}
}

func (s *Service) sendOne(ctx context.Context, outbox sqlcgen.Outbox) {
	if outbox.Submission == "accepted" {
		if err := s.restoreSentCopy(ctx, outbox); err != nil {
			s.finish(ctx, outbox, "copy_failed", err.Error())
			return
		}
		s.finish(ctx, outbox, "sent", "")
		return
	}
	if outbox.Submission != "ready" {
		s.reconcileSubmission(ctx, outbox)
		return
	}
	draft, err := s.store.GetDraft(ctx, outbox.DraftID)
	if err != nil {
		s.failPermanent(ctx, outbox, err)
		return
	}
	acct, err := s.accounts.Get(ctx, outbox.AccountID)
	if err != nil {
		s.failPermanent(ctx, outbox, err)
		return
	}
	if acct.SmtpAddr == nil || *acct.SmtpAddr == "" {
		s.failPermanent(ctx, outbox, errors.New("account has no SMTP server configured"))
		return
	}
	raw, err := s.buildDraftMIME(ctx, acct, draft, outbox.MessageIDHeader)
	if err != nil {
		s.failPermanent(ctx, outbox, err)
		return
	}
	creds, err := s.accounts.Credentials(ctx, acct)
	if err != nil {
		s.failPermanent(ctx, outbox, err)
		return
	}
	var recipients []string
	var headers draftHeaders
	_ = json.Unmarshal(draft.Headers, &headers)
	for _, rawAddr := range append(append(append([]string{}, headers.To...), headers.Cc...), headers.Bcc...) {
		if addr, err := mail.ParseAddress(rawAddr); err == nil {
			recipients = append(recipients, addr.Address)
		}
	}
	recipients = uniqueStrings(recipients)
	if len(recipients) == 0 {
		s.failPermanent(ctx, outbox, errors.New("no valid recipients"))
		return
	}
	committing := false
	err = s.smtpSession(acct.ID).SendWithCommit(ctx, smtpclient.Config{
		Address: *acct.SmtpAddr, Security: acct.SmtpSecurity, Username: creds.SMTPUsername,
		Password: creds.SMTPPassword, AccessToken: creds.AccessToken,
		HELOHostname: acct.SmtpHeloHostname, Timeout: 60 * time.Second,
	}, acct.Email, recipients, raw, func() error {
		if err := s.advanceSubmission(ctx, outbox, "uncertain"); err != nil {
			return err
		}
		committing = true
		return nil
	})
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err != nil {
		var reply *smtp.SMTPError
		if committing && !errors.As(err, &reply) {
			s.reconcileSubmission(finishCtx, outbox)
			return
		}
		s.handleSendError(finishCtx, outbox, acct, err)
		return
	}
	if err := s.advanceSubmission(finishCtx, outbox, "accepted"); err != nil {
		s.logger.Error("persist SMTP acceptance", "outbox", outbox.ID, "error", err)
		return
	}
	if err := s.storeSentCopy(finishCtx, acct, draft, outbox.MessageIDHeader, raw); err != nil {
		s.finish(finishCtx, outbox, "copy_failed", err.Error())
		return
	}
	s.finish(finishCtx, outbox, "sent", "")
}

func (s *Service) advanceSubmission(ctx context.Context, row sqlcgen.Outbox, phase string) error {
	n, err := s.store.AdvanceSubmission(ctx, sqlcgen.AdvanceSubmissionParams{ID: row.ID, Attempts: row.Attempts, Submission: phase})
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("outbox lease expired")
	}
	return nil
}

func (s *Service) restoreSentCopy(ctx context.Context, row sqlcgen.Outbox) error {
	acct, err := s.accounts.Get(ctx, row.AccountID)
	if err != nil {
		return err
	}
	if acct.ReceiveProtocol == "imap" {
		if !needsSentCopy(acct) {
			return nil
		}
	} else {
		exists, err := s.store.HasLocalSentCopy(ctx, sqlcgen.HasLocalSentCopyParams{AccountID: acct.ID, MessageIDHeader: row.MessageIDHeader})
		if err != nil || exists {
			return err
		}
	}
	draft, err := s.store.GetDraft(ctx, row.DraftID)
	if err != nil {
		return err
	}
	raw, err := s.buildDraftMIME(ctx, acct, draft, row.MessageIDHeader)
	if err != nil {
		return err
	}
	return s.storeSentCopy(ctx, acct, draft, row.MessageIDHeader, raw)
}

func (s *Service) reconcileSubmission(ctx context.Context, row sqlcgen.Outbox) {
	acct, err := s.accounts.Get(ctx, row.AccountID)
	found := false
	if err == nil && acct.ReceiveProtocol == "imap" {
		mb, mbErr := s.store.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: acct.ID, Role: "sent"})
		if mbErr == nil {
			creds, credErr := s.accounts.Credentials(ctx, acct)
			if credErr == nil {
				err = s.sessions.Do(ctx, acct.ID, false, s.imapDialer(acct, creds), func(ctx context.Context, client *imapclient.Client) error {
					if _, err := client.Select(ctx, mb.Path); err != nil {
						return err
					}
					var searchErr error
					found, searchErr = client.HasMessageID(ctx, row.MessageIDHeader)
					return searchErr
				})
			}
		}
	}
	switch {
	case found && err == nil:
		s.finish(ctx, row, "sent", "")
	default:
		s.finish(ctx, row, "failed", "Delivery uncertain. Check Sent before retrying.")
	}
}

func (s *Service) handleSendError(ctx context.Context, outbox sqlcgen.Outbox, acct sqlcgen.Account, cause error) {
	limit := s.settings.RetryLimit(ctx)
	permanent := isPermanentSMTPError(cause)
	if permanent || int(outbox.Attempts) > limit {
		s.failPermanent(ctx, outbox, cause)
		return
	}
	delay := platform.Backoff(int(outbox.Attempts)+1, 30*time.Second, 15*time.Minute)
	next := time.Now().UTC().Add(delay)
	err := s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		n, err := q.ScheduleOutboxRetry(ctx, sqlcgen.ScheduleOutboxRetryParams{ID: outbox.ID, Attempts: outbox.Attempts, NextAttemptAt: next, LastError: cause.Error()})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("stale outbox claim")
		}
		return q.RecordDeliveryTask(ctx, deliveryTask(outbox, "running", cause.Error()))
	})
	if err != nil {
		s.logger.Warn("schedule outbox retry", "outbox", outbox.ID, "error", err)
		return
	}
	outbox.Status = "pending"
	outbox.LastError = cause.Error()
	s.publishOutbox(outbox)
	s.publishDeliveryTask(deliveryTask(outbox, "running", cause.Error()))
}

func (s *Service) failPermanent(ctx context.Context, outbox sqlcgen.Outbox, cause error) {
	s.finish(ctx, outbox, "failed", cause.Error())
}

func (s *Service) finish(parent context.Context, row sqlcgen.Outbox, status, detail string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	taskStatus := "failed"
	if status == "sent" {
		taskStatus = "completed"
	}
	row.Status = status
	task := deliveryTask(row, taskStatus, detail)
	err := s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := q.LockDraft(ctx, row.DraftID); err != nil {
			return err
		}
		n, err := q.FinishOutbox(ctx, sqlcgen.FinishOutboxParams{ID: row.ID, Attempts: row.Attempts, Status: status, LastError: detail})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("stale outbox claim")
		}
		if err := q.SetDraftStatus(ctx, sqlcgen.SetDraftStatusParams{ID: row.DraftID, Status: status, LastError: detail}); err != nil {
			return err
		}
		return q.RecordDeliveryTask(ctx, task)
	})
	if err != nil {
		s.logger.Error("finish outbox", "outbox", row.ID, "error", err)
		return
	}
	row.LastError = detail
	s.publishOutbox(row)
	s.publishDeliveryTask(task)
}

func deliveryTask(row sqlcgen.Outbox, status, detail string) sqlcgen.RecordDeliveryTaskParams {
	message := "sending mail"
	if row.Status == "copy_failed" {
		message = "saving sent copy"
	}
	return sqlcgen.RecordDeliveryTaskParams{ID: row.ID, AccountID: &row.AccountID, Status: status, Message: message, Error: detail}
}

func (s *Service) publishDeliveryTask(task sqlcgen.RecordDeliveryTaskParams) {
	done := 0
	if task.Status == "completed" {
		done = 1
	}
	s.hub.Publish("task.updated", map[string]any{
		"taskId": task.ID.String(), "type": "outbox_send", "accountId": task.AccountID.String(),
		"status": task.Status, "done": done, "total": 1, "unit": "messages", "error": task.Error, "message": task.Message,
	})
	if task.Status == "completed" {
		s.hub.Publish("task.removed", map[string]any{"taskId": task.ID.String()})
	}
}

func (s *Service) buildDraftMIME(ctx context.Context, acct sqlcgen.Account, draft sqlcgen.Draft, messageID string) ([]byte, error) {
	var headers draftHeaders
	if err := json.Unmarshal(draft.Headers, &headers); err != nil {
		return nil, fmt.Errorf("decode draft headers: %w", err)
	}
	to, err := parseAddressList(headers.To)
	if err != nil {
		return nil, err
	}
	cc, err := parseAddressList(headers.Cc)
	if err != nil {
		return nil, err
	}
	bcc, err := parseAddressList(headers.Bcc)
	if err != nil {
		return nil, err
	}
	var atts []DraftAttachment
	_ = json.Unmarshal(draft.Attachments, &atts)
	blobs := make([]attachmentBlob, 0, len(atts))
	for _, att := range atts {
		if att.SHA256 == "" {
			continue
		}
		data, err := s.readAttachment(att.SHA256)
		if err != nil {
			return nil, fmt.Errorf("read attachment %s: %w", att.Filename, err)
		}
		blobs = append(blobs, attachmentBlob{Filename: att.Filename, ContentType: att.ContentType, Data: data})
	}
	text, html := draft.BodyText, draft.BodyHtml
	return buildMIME(messageParts{
		From: senderAddress(acct), To: to, Cc: cc, Bcc: bcc,
		ReplyTo: headers.ReplyTo, Subject: headers.Subject,
		MessageID: messageID, InReplyTo: draft.InReplyTo, References: headers.References,
		Date: time.Now().UTC(), Text: text, HTML: html, Attachments: blobs,
	})
}

func (s *Service) readAttachment(sha string) ([]byte, error) {
	reader, err := s.blobs.OpenBlob(sha)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data := make([]byte, 0, 1024)
	buf := make([]byte, 32*1024)
	for {
		n, err := reader.Read(buf)
		data = append(data, buf[:n]...)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return data, nil
}

// Match the submission endpoint, including custom domains hosted by a
// provider. Explicit per-account settings take precedence over heuristics.
func needsSentCopy(acct sqlcgen.Account) bool {
	switch acct.SentCopyMode {
	case "none":
		return false
	case "append":
		return true
	}
	host, _, _ := net.SplitHostPort(deref(acct.SmtpAddr))
	switch strings.TrimSuffix(strings.ToLower(host), ".") {
	case "smtp.qq.com", "smtp.163.com", "smtp.126.com", "smtp.yeah.net", "smtp.gmail.com", "smtp.googlemail.com", "smtp.office365.com", "smtp-mail.outlook.com":
		return false
	}
	return true
}

func (s *Service) storeSentCopy(ctx context.Context, acct sqlcgen.Account, draft sqlcgen.Draft, messageID string, raw []byte) error {
	if acct.ReceiveProtocol != "imap" {
		return s.storeLocalSent(ctx, acct, draft, messageID, raw)
	}
	if !needsSentCopy(acct) {
		return nil
	}
	if acct.SentCopyMode == "auto" {
		// Give server-side filing a chance to finish before acquiring an IMAP connection.
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	creds, err := s.accounts.Credentials(ctx, acct)
	if err != nil {
		return err
	}
	sent, err := s.store.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: acct.ID, Role: "sent"})
	if err != nil {
		return fmt.Errorf("sent mailbox not found: %w", err)
	}
	return s.sessions.DoMutation(ctx, acct.ID, false, s.imapDialer(acct, creds), func(ctx context.Context, client *imapclient.Client) error {
		if _, err := client.Select(ctx, sent.Path); err != nil {
			return err
		}
		exists, err := client.HasMessageID(ctx, messageID)
		if err != nil || exists {
			return err
		}
		if _, err := client.Append(ctx, sent.Path, []string{"\\Seen"}, time.Now().UTC(), raw); err != nil {
			return err
		}
		return nil
	})
}

func (s *Service) storeLocalSent(ctx context.Context, acct sqlcgen.Account, draft sqlcgen.Draft, headerID string, raw []byte) error {
	sent, err := s.store.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: acct.ID, Role: "sent"})
	if err != nil {
		created, err := s.store.UpsertMailbox(ctx, sqlcgen.UpsertMailboxParams{
			ID: uuid.MustParse(platform.NewID()), AccountID: acct.ID, Path: "Sent", Name: "Sent",
			Delimiter: "/", Role: "sent", Attributes: []byte("[]"), LocalOnly: true,
			SyncMode: "off", Uidvalidity: nil, Uidnext: nil, Highestmodseq: nil,
		})
		if err != nil {
			return err
		}
		sent = created
	}
	sha, err := s.blobs.PutBlob(raw)
	if err != nil {
		return err
	}
	var headers draftHeaders
	_ = json.Unmarshal(draft.Headers, &headers)
	toJSON, _ := json.Marshal(headers.To)
	ccJSON, _ := json.Marshal(headers.Cc)
	bccJSON, _ := json.Marshal(headers.Bcc)
	sender := senderAddress(acct)
	fromJSON, _ := json.Marshal(map[string]string{"name": sender.Name, "email": sender.Address})
	received := time.Now().UTC()

	dedupe := message.DedupeKey("", headerID, sha, sent.ID.String(), nil)
	msg := sqlcgen.InsertMessageParams{
		ID: uuid.MustParse(platform.NewID()), AccountID: acct.ID, MailboxID: sent.ID,
		Uid: nil, Pop3Uidl: nil, Modseq: nil, MessageIDHeader: headerID,
		ProviderMsgID: "", DedupeKey: dedupe, InReplyTo: message.NormalizeMessageID(draft.InReplyTo),
		ReferencesList: message.NormalizeReferences(headers.References),
		Subject:        headers.Subject, FromAddr: fromJSON, ToAddrs: toJSON, CcAddrs: ccJSON, BccAddrs: bccJSON,
		SentAt: &received, ReceivedAt: received, Size: int64(len(raw)), Flags: []string{"\\Seen"},
		Keywords: []string{}, LocalFlag: false, PreservedAt: nil, Snippet: truncateRunes(draft.BodyText, 180),
		HasAttachments: false, RawSha256: sha, BodyState: "cached", AttachmentsState: "missing",
	}
	err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		threadID, err := message.ResolveThread(ctx, q, acct.ID, draft.InReplyTo, headers.References, headers.Subject, headerID, received)
		if err != nil {
			return err
		}
		msg.ThreadID = threadID
		row, err := q.InsertMessage(ctx, msg)
		if err != nil {
			return err
		}
		if threadID != nil {
			if err := q.IncrementThread(ctx, sqlcgen.IncrementThreadParams{ID: *threadID, LastMessageAt: received}); err != nil {
				return err
			}
		}
		_, err = q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{
			ID: uuid.MustParse(platform.NewID()), MessageID: row.ID, Op: "index",
		})
		return err
	})
	if err != nil {
		return err
	}
	if draft.BodyText != "" {
		_ = s.blobs.PutText(sha, []byte(draft.BodyText))
	}
	_ = s.store.UpdateMailboxCounts(ctx, sqlcgen.UpdateMailboxCountsParams{ID: sent.ID, Total: sent.Total + 1, Unread: sent.Unread})
	return nil
}

func isPermanentSMTPError(err error) bool {
	var reply *smtp.SMTPError
	if errors.As(err, &reply) {
		return reply.Code >= 500 && reply.Code < 600
	}
	var code int
	if _, scanErr := fmt.Sscanf(err.Error(), "%d ", &code); scanErr == nil && code >= 400 && code < 600 {
		return code >= 500
	}
	return errors.Is(err, smtp.ErrAuthFailed)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
	}
	return out
}

func deref(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// SendNow attempts one outbox record immediately (integration tests and admin retries).
func (s *Service) SendNow(ctx context.Context, outboxID uuid.UUID) error {
	lease := time.Now().Add(outboxLease)
	outbox, err := s.store.ClaimSpecificOutbox(ctx, sqlcgen.ClaimSpecificOutboxParams{ID: outboxID, LeaseUntil: &lease})
	if err != nil {
		return err
	}
	s.sendOne(ctx, outbox)
	return nil
}

// senderAddress builds the From header for an account. The default send name
// falls back to the account display name when it is not configured.
func senderAddress(acct sqlcgen.Account) mail.Address {
	name := strings.TrimSpace(acct.DefaultSendName)
	if name == "" {
		name = acct.Name
	}
	return mail.Address{Name: name, Address: acct.Email}
}
