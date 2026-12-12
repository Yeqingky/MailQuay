package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/httpapi/oapi"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/netpace"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

func (s *Server) ListMessages(w http.ResponseWriter, r *http.Request, params oapi.ListMessagesParams) {
	view := "mailbox"
	if params.View != nil {
		view = string(*params.View)
	}
	cursor, limit := parseCursorLimit(params.Limit, params.Cursor)
	opts := message.ListOptions{View: view, Cursor: cursor, Limit: limit}
	if params.AccountId != nil {
		id, ok := toUUID(*params.AccountId)
		if !ok {
			s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid account id.")
			return
		}
		opts.AccountID = &id
	}
	if params.MailboxId != nil {
		id, ok := toUUID(*params.MailboxId)
		if !ok {
			s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid mailbox id.")
			return
		}
		opts.MailboxID = &id
	}
	rows, next, err := s.messages.List(r.Context(), opts)
	if err != nil {
		if errors.Is(err, message.ErrInvalidQuery) {
			s.error(w, r, http.StatusBadRequest, "invalid_query", err.Error())
			return
		}
		s.internal(w, r, err)
		return
	}
	out := s.mapMessages(r, rows)
	resp := oapi.MessagePage{Messages: out}
	if next != "" {
		resp.NextCursor = &next
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) GetMessage(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	msg, err := s.messages.Get(r.Context(), messageID)
	if err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.internal(w, r, err)
		return
	}
	detail := s.messageDetail(r, msg)
	writeJSON(w, http.StatusOK, detail)
}

// messageDetail builds the full detail payload: attachments and account or
// mailbox names are part of the response so clients can replace their cached
// message after an update without losing the inline images.
func (s *Server) messageDetail(r *http.Request, msg sqlcgen.Message) oapi.MessageDetail {
	detail := mapMessageDetail(msg)
	atts, err := s.messages.Attachments(r.Context(), msg.ID)
	if err == nil {
		list := make([]oapi.Attachment, 0, len(atts))
		for _, att := range atts {
			list = append(list, mapAttachment(att))
		}
		detail.Attachments = &list
	}
	s.enrichOne(r, &detail)
	return detail
}

func (s *Server) GetMessageBody(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	force := r.URL.Query().Get("refresh") == "true"
	body, err := s.messages.Body(netpace.WithInteractive(r.Context()), messageID, force)
	if err != nil {
		switch {
		case errors.Is(err, message.ErrNotFound):
			s.error(w, r, http.StatusNotFound, "not_found", "Message not found.")
		case errors.Is(err, message.ErrContentUnavailable):
			s.error(w, r, http.StatusServiceUnavailable, "content_unavailable", "The message body is unavailable.")
		default:
			s.error(w, r, http.StatusServiceUnavailable, "content_unavailable", "The message body could not be fetched.")
		}
		return
	}
	attachments := make([]oapi.Attachment, 0, len(body.Attachments))
	for _, att := range body.Attachments {
		attachments = append(attachments, mapAttachment(att))
	}
	writeJSON(w, http.StatusOK, oapi.MessageBody{
		Html: body.HTML, Text: body.Text, RemoteImagesBlocked: body.RemoteImagesBlocked,
		FetchedFromServer: boolPtr(body.FetchedFromServer), Attachments: attachments,
	})
}

func (s *Server) GetRawMessage(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	msg, err := s.messages.Get(r.Context(), messageID)
	if err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.internal(w, r, err)
		return
	}
	raw, err := s.sync.Raw(netpace.WithInteractive(r.Context()), msg)
	if err != nil {
		s.error(w, r, http.StatusNotFound, "not_found", "Raw message unavailable.")
		return
	}
	w.Header().Set("Content-Type", "message/rfc822")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": safeFilename(msg.Subject) + ".eml"}))
	_, _ = w.Write(raw)
}

func (s *Server) DownloadAttachment(w http.ResponseWriter, r *http.Request, id oapi.MessageID, attachmentId oapi.AttachmentID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	attachmentID, ok := toUUID(attachmentId)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid attachment id.")
		return
	}
	msg, err := s.messages.Get(r.Context(), messageID)
	if err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.internal(w, r, err)
		return
	}
	att, err := s.messages.Attachment(r.Context(), messageID, attachmentID)
	if err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.internal(w, r, err)
		return
	}
	data, err := s.sync.AttachmentBytes(netpace.WithInteractive(r.Context()), msg, att)
	if err != nil {
		s.error(w, r, http.StatusNotFound, "not_found", "Attachment content unavailable.")
		return
	}
	writeAttachment(w, att.Filename, att.ContentType, data)
}

func (s *Server) UpdateMessage(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	var body oapi.MessageUpdate
	if err := decodeJSON(r, &body); err != nil {
		s.error(w, r, http.StatusBadRequest, "invalid_request", "Malformed request body.")
		return
	}
	var unread *bool
	if body.Unread != nil {
		unread = body.Unread
	}
	msg, err := s.messages.Update(r.Context(), messageID, unread, body.Marked)
	if errors.Is(err, message.ErrPreserved) {
		s.error(w, r, http.StatusConflict, "preserved_message", err.Error())
		return
	}
	if err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.messageDetail(r, msg))
}

func (s *Server) MoveMessage(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	var body oapi.MoveMessageRequest
	if err := decodeJSON(r, &body); err != nil {
		s.error(w, r, http.StatusBadRequest, "invalid_request", "Malformed request body.")
		return
	}
	mailboxID, ok := toUUID(body.MailboxId)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid mailbox id.")
		return
	}
	if err := s.messages.Move(r.Context(), messageID, mailboxID); err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.error(w, r, http.StatusBadRequest, "move_failed", s.safeMessage(r, err, "The message could not be moved.", message.ErrInvalidTarget))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) DeleteMessage(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	if err := s.messages.Delete(r.Context(), messageID); err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		if errors.Is(err, message.ErrNoDeleteTarget) {
			s.error(w, r, http.StatusConflict, "delete_target_missing", err.Error())
			return
		}
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) ArchiveMessage(w http.ResponseWriter, r *http.Request, id oapi.MessageID) {
	messageID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid message id.")
		return
	}
	entry, err := s.messages.Archive(r.Context(), messageID)
	if err != nil {
		if mapAccountError(err, w, r, s) {
			return
		}
		s.error(w, r, http.StatusServiceUnavailable, "archive_failed", s.safeMessage(r, err, "The message could not be archived."))
		return
	}
	writeJSON(w, http.StatusCreated, mapArchive(entry))
}

// maxBatchIDs caps a single batch request so one call cannot fan out into an
// unbounded number of serial database and queue operations.
const maxBatchIDs = 200

func (s *Server) BatchMessages(w http.ResponseWriter, r *http.Request) {
	var body oapi.BatchRequest
	if err := decodeJSON(r, &body); err != nil {
		s.error(w, r, http.StatusBadRequest, "invalid_request", "Malformed request body.")
		return
	}
	if len(body.Ids) > maxBatchIDs {
		s.error(w, r, http.StatusBadRequest, "batch_too_large", "At most 200 message ids are allowed per batch.")
		return
	}
	var moveMailbox uuid.UUID
	switch body.Action {
	case "read", "unread", "mark", "unmark", "archive", "delete":
	case "move":
		if body.MailboxId == nil {
			s.error(w, r, http.StatusBadRequest, "mailbox_required", "mailboxId is required for move.")
			return
		}
		id, ok := toUUID(*body.MailboxId)
		if !ok {
			s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid mailbox id.")
			return
		}
		moveMailbox = id
	default:
		s.error(w, r, http.StatusBadRequest, "invalid_action", "Unsupported batch action.")
		return
	}
	result := oapi.BatchResult{Succeeded: []openapiUUID{}, Failed: []struct {
		Error string      `json:"error"`
		Id    openapiUUID `json:"id"`
	}{}}
	for _, rawID := range body.Ids {
		id, ok := toUUID(rawID)
		if !ok {
			continue
		}
		var err error
		switch body.Action {
		case "read":
			v := false
			_, err = s.messages.Update(r.Context(), id, &v, nil)
		case "unread":
			v := true
			_, err = s.messages.Update(r.Context(), id, &v, nil)
		case "mark":
			v := true
			_, err = s.messages.Update(r.Context(), id, nil, &v)
		case "unmark":
			v := false
			_, err = s.messages.Update(r.Context(), id, nil, &v)
		case "archive":
			_, err = s.messages.Archive(r.Context(), id)
		case "delete":
			err = s.messages.Delete(r.Context(), id)
		case "move":
			err = s.messages.Move(r.Context(), id, moveMailbox)
		}
		if err != nil {
			if !errors.Is(err, message.ErrNotFound) && !errors.Is(err, message.ErrNoDeleteTarget) {
				s.logger.Debug("batch message action failed", "action", body.Action, "id", rawID, "error", err)
			}
			result.Failed = append(result.Failed, struct {
				Error string      `json:"error"`
				Id    openapiUUID `json:"id"`
			}{Id: rawID, Error: batchFailureReason(err)})
			continue
		}
		result.Succeeded = append(result.Succeeded, rawID)
	}
	writeJSON(w, http.StatusOK, result)
}

// batchFailureReason maps an internal error to a stable client-facing reason
// instead of echoing database or IMAP error text.
func batchFailureReason(err error) string {
	switch {
	case errors.Is(err, message.ErrNoDeleteTarget):
		return "delete_target_missing"
	case errors.Is(err, message.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
		return "not_found"
	default:
		return "operation_failed"
	}
}

func (s *Server) GetThread(w http.ResponseWriter, r *http.Request, id openapiUUID) {
	threadID, ok := toUUID(id)
	if !ok {
		s.error(w, r, http.StatusBadRequest, "invalid_id", "Invalid thread id.")
		return
	}
	rows, err := s.store.ListThreadMessages(r.Context(), &threadID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	rows = s.dedupeThreadRows(r, rows)
	writeJSON(w, http.StatusOK, map[string]any{"messages": s.mapMessages(r, rows)})
}

// dedupeThreadRows keeps one copy per dedupe key. A message synced into
// several folders is the same physical mail, so only one card belongs in the
// conversation. Sent and inbox copies win over archive and custom folders;
// junk and trash copies are the last resort.
func (s *Server) dedupeThreadRows(r *http.Request, rows []sqlcgen.Message) []sqlcgen.Message {
	if len(rows) < 2 {
		return rows
	}
	ranks := make(map[string]int)
	roleRanks := make(map[uuid.UUID]int)
	rankOf := func(mailboxID uuid.UUID) int {
		if rank, ok := roleRanks[mailboxID]; ok {
			return rank
		}
		role := ""
		if mb, err := s.store.GetMailbox(r.Context(), mailboxID); err == nil {
			role = string(mb.Role)
		}
		if rank, ok := ranks[role]; ok {
			roleRanks[mailboxID] = rank
			return rank
		}
		rank := 6
		switch role {
		case "sent":
			rank = 0
		case "inbox":
			rank = 1
		case "archive":
			rank = 2
		case "custom":
			rank = 3
		case "junk":
			rank = 4
		case "trash":
			rank = 5
		}
		ranks[role] = rank
		roleRanks[mailboxID] = rank
		return rank
	}

	out := make([]sqlcgen.Message, 0, len(rows))
	positions := make(map[string]int, len(rows))
	for _, row := range rows {
		key := row.DedupeKey
		if key == "" {
			out = append(out, row)
			continue
		}
		if index, ok := positions[key]; ok {
			if rankOf(row.MailboxID) < rankOf(out[index].MailboxID) {
				out[index] = row
			}
			continue
		}
		positions[key] = len(out)
		out = append(out, row)
	}
	return out
}

func (s *Server) mapMessages(r *http.Request, rows []sqlcgen.Message) []oapi.MessageSummary {
	accounts, _ := s.store.ListAccounts(r.Context())
	accountMap := make(map[uuid.UUID]sqlcgen.Account, len(accounts))
	for _, acct := range accounts {
		accountMap[acct.ID] = acct
	}
	mailboxMap := make(map[uuid.UUID]sqlcgen.Mailbox)
	out := make([]oapi.MessageSummary, 0, len(rows))
	for _, row := range rows {
		item := mapMessage(row)
		if acct, ok := accountMap[row.AccountID]; ok {
			item.AccountEmail = &acct.Email
			item.AccountName = &acct.Name
		}
		mb, ok := mailboxMap[row.MailboxID]
		if !ok {
			mb, _ = s.store.GetMailbox(r.Context(), row.MailboxID)
			mailboxMap[row.MailboxID] = mb
		}
		if mb.ID != uuid.Nil {
			item.MailboxPath = &mb.Path
			role := string(mb.Role)
			item.MailboxRole = &role
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) enrichOne(r *http.Request, detail *oapi.MessageDetail) {
	if acct, err := s.store.GetAccount(r.Context(), uuid.UUID(detail.AccountId)); err == nil {
		detail.AccountEmail = &acct.Email
		detail.AccountName = &acct.Name
	}
	if mb, err := s.store.GetMailbox(r.Context(), uuid.UUID(detail.MailboxId)); err == nil {
		detail.MailboxPath = &mb.Path
		role := string(mb.Role)
		detail.MailboxRole = &role
	}
}

func writeAttachment(w http.ResponseWriter, filename, contentType string, data []byte) {
	w.Header().Set("Content-Type", attachmentContentType(contentType))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": safeFilename(filename)}))
	w.Header().Set("Content-Length", intToString(len(data)))
	_, _ = w.Write(data)
}

// attachmentContentType normalizes the media type recorded for an attachment.
// Malformed values fall back to application/octet-stream so the stored header
// cannot inject or echo an invalid type.
func attachmentContentType(value string) string {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "application/octet-stream"
	}
	mediaType = strings.ToLower(mediaType)
	if len(params) == 0 {
		return mediaType
	}
	if formatted := mime.FormatMediaType(mediaType, params); formatted != "" {
		return formatted
	}
	return mediaType
}

func safeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "_")
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.TrimSpace(name)
	if name == "" {
		return "attachment"
	}
	return name
}

func intToString(v int) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

var _ = base64.RawURLEncoding
