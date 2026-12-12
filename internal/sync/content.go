package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/mime"
	"github.com/Yeqingky/MailQuay/internal/netpace"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

// Body implements message.Content.
func (s *Service) Body(ctx context.Context, msg sqlcgen.Message, force bool) (message.Body, error) {
	acct, err := s.store.GetAccount(ctx, msg.AccountID)
	if err != nil {
		return message.Body{}, fmt.Errorf("load account: %w", err)
	}
	part := ""
	sha := msg.RawSha256
	if msg.PreservedAt != nil && sha == "" {
		sha = msg.BodySha256
	}
	if acct.DownloadScope == "full_no_attachments" && !msg.LocalFlag && msg.PreservedAt == nil {
		part = "body"
		if sha == "" {
			sha = msg.BodySha256
		}
	}
	if !force && (acct.DownloadScope != "headers" || msg.LocalFlag || msg.PreservedAt != nil) && sha != "" && msg.BodyState == "cached" && s.storage.HasBlob(sha) {
		raw, err := s.readBlob(sha)
		if err != nil {
			return message.Body{}, err
		}
		return s.presentBody(ctx, msg, raw, false)
	}
	raw, err := s.fetchContent(ctx, acct, msg, part)
	if err != nil {
		return message.Body{}, err
	}
	return s.presentBody(ctx, msg, raw, true)
}

// Raw implements message.Content.
func (s *Service) Raw(ctx context.Context, msg sqlcgen.Message) ([]byte, error) {
	if msg.RawSha256 != "" && s.storage.HasBlob(msg.RawSha256) {
		return s.readBlob(msg.RawSha256)
	}
	acct, err := s.store.GetAccount(ctx, msg.AccountID)
	if err != nil {
		return nil, fmt.Errorf("load account: %w", err)
	}
	return s.fetchContent(ctx, acct, msg, "")
}

// AttachmentBytes returns decoded attachment content, fetching on demand.
func (s *Service) AttachmentBytes(ctx context.Context, msg sqlcgen.Message, att sqlcgen.Attachment) ([]byte, error) {
	if att.Sha256 != "" && s.storage.HasBlob(att.Sha256) {
		return s.readBlob(att.Sha256)
	}
	var raw []byte
	var err error
	path := att.PartPath
	if msg.Uid != nil && msg.RawSha256 == "" {
		acct, loadErr := s.store.GetAccount(ctx, msg.AccountID)
		if loadErr != nil {
			return nil, loadErr
		}
		raw, err = s.fetchContent(ctx, acct, msg, att.PartPath)
		path = "1"
	} else {
		raw, err = s.Raw(ctx, msg)
	}
	if err != nil {
		return nil, err
	}
	parsed, err := mime.Parse(raw, mime.Options{MaxAttachmentBytes: s.settings.MaxAttachmentBytes(), KeepAttachmentData: true})
	if err != nil {
		return nil, fmt.Errorf("parse message: %w", err)
	}
	for _, candidate := range parsed.Attachments {
		if candidate.PartPath == path {
			if len(candidate.Data) == 0 && candidate.Size > 0 {
				return nil, errors.New("attachment content unavailable")
			}
			if candidate.Size != att.Size {
				if err := s.store.SetDecodedAttachmentSize(ctx, sqlcgen.SetDecodedAttachmentSizeParams{ID: att.ID, Size: candidate.Size}); err != nil {
					s.logger.Warn("update decoded attachment size", "attachment", att.ID, "error", err)
				}
			}
			return candidate.Data, nil
		}
	}
	return nil, message.ErrNotFound
}

func (s *Service) readBlob(sha string) ([]byte, error) {
	reader, err := s.storage.OpenBlob(sha)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return readAllLimit(reader, 256<<20)
}

func (s *Service) presentBody(ctx context.Context, msg sqlcgen.Message, raw []byte, fetched bool) (message.Body, error) {
	parsed, err := mime.Parse(raw, mime.Options{MaxAttachmentBytes: s.settings.MaxAttachmentBytes(), KeepAttachmentData: false})
	if err != nil {
		return message.Body{}, fmt.Errorf("parse message: %w", err)
	}
	attachments, err := s.store.ListAttachments(ctx, msg.ID)
	if err != nil {
		return message.Body{}, err
	}
	// Header-only reads and older POP3 rows can have MIME data but no descriptors.
	if len(attachments) == 0 && len(parsed.Attachments) > 0 {
		params, err := s.prepareAttachments(msg.ID, parsed, nil)
		if err != nil {
			return message.Body{}, err
		}
		err = s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
			for _, att := range params {
				if err := q.InsertMissingAttachment(ctx, sqlcgen.InsertMissingAttachmentParams(att)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return message.Body{}, err
		}
		attachments, err = s.store.ListAttachments(ctx, msg.ID)
		if err != nil {
			return message.Body{}, err
		}
	}
	return message.Body{
		HTML: parsed.HTML, Text: parsed.Text, RemoteImagesBlocked: mime.HasRemoteImage(parsed.HTML),
		FetchedFromServer: fetched, Attachments: attachments,
	}, nil
}

func (s *Service) cacheRaw(ctx context.Context, acct sqlcgen.Account, msg sqlcgen.Message, raw []byte, sizes map[string]int64) error {
	sha, err := s.storage.PutBlob(raw)
	if err != nil {
		return err
	}
	keepAttachments := acct.DownloadScope == "full_with_attachments" || msg.LocalFlag || msg.PreservedAt != nil
	parsed, err := mime.Parse(raw, mime.Options{
		MaxAttachmentBytes: s.settings.MaxAttachmentBytes(),
		KeepAttachmentData: keepAttachments,
		KeepInlineImages:   true,
	})
	if err != nil {
		return err
	}
	if parsed.Text != "" {
		if err := s.storage.PutText(sha, []byte(parsed.Text)); err != nil {
			s.logger.Debug("put text cache", "message", msg.ID, "error", err)
		}
	}
	attachments, err := s.prepareAttachments(msg.ID, parsed, sizes)
	if err != nil {
		return err
	}
	return s.store.WithTx(ctx, func(q *sqlcgen.Queries) error {
		// An account edit or a mark change can supersede an in-flight download.
		current, err := q.LockMessage(ctx, msg.ID)
		if err != nil {
			return err
		}
		active, err := q.GetAccount(ctx, msg.AccountID)
		if err != nil {
			return err
		}
		if active.DeletedAt != nil || active.DownloadScope != acct.DownloadScope || current.LocalFlag != msg.LocalFlag || current.PreservedAt != nil {
			return nil
		}
		if sizes != nil {
			n, err := q.SetPartialBody(ctx, sqlcgen.SetPartialBodyParams{ID: msg.ID, BodySha256: sha, ExpectedRaw: msg.RawSha256})
			if err != nil || n == 0 {
				return err
			}
		}
		for _, att := range attachments {
			if _, err := q.InsertAttachment(ctx, att); err != nil {
				return err
			}
		}
		attState := "cached"
		if !keepAttachments {
			attState = "missing"
		}
		if err := q.SetMessageCacheState(ctx, sqlcgen.SetMessageCacheStateParams{
			ID: msg.ID, BodyState: "cached", AttachmentsState: attState,
			Snippet: snippet(parsed), HasAttachments: len(parsed.Attachments) > 0,
		}); err != nil {
			return err
		}
		if sizes == nil {
			if err := q.SetMessageRawInfo(ctx, sqlcgen.SetMessageRawInfoParams{
				ID: msg.ID, RawSha256: sha, BodyState: "cached",
			}); err != nil {
				return err
			}
			if msg.DedupeKey == "" || len(msg.DedupeKey) < 2 || msg.DedupeKey[0] != 'p' {
				newKey := message.DedupeKey(msg.ProviderMsgID, msg.MessageIDHeader, sha, msg.MailboxID.String(), msg.Uid)
				if newKey != msg.DedupeKey {
					if err := q.SetMessageDedupeKey(ctx, sqlcgen.SetMessageDedupeKeyParams{ID: msg.ID, DedupeKey: newKey}); err != nil {
						return err
					}
				}
			}
		}
		_, err = q.EnqueueSearchJob(ctx, sqlcgen.EnqueueSearchJobParams{ID: uuid.MustParse(platform.NewID()), MessageID: msg.ID, Op: "index"})
		return err
	})
}

// bodyFetchInterval spaces background raw fetches on a reused connection.
// Interactive reads skip it so opening a message stays immediate.
const bodyFetchInterval = 200 * time.Millisecond

type fetchKey struct {
	retain  bool
	part    string
	id      uuid.UUID
	mailbox uuid.UUID
	uid     int64
	scope   string
}

type fetchResult struct {
	done chan struct{}
	raw  []byte
	err  error
}

func (s *Service) fetchContent(ctx context.Context, acct sqlcgen.Account, msg sqlcgen.Message, part string) ([]byte, error) {
	key := fetchKey{retain: msg.LocalFlag || msg.PreservedAt != nil, part: part, id: msg.ID, mailbox: msg.MailboxID, scope: acct.DownloadScope}
	if msg.Uid != nil {
		key.uid = *msg.Uid
	}
	for ctx.Err() == nil {
		result := &fetchResult{done: make(chan struct{})}
		value, loaded := s.fetches.LoadOrStore(key, result)
		if !loaded {
			result.raw, result.err = s.download(ctx, acct, msg, part)
			s.fetches.Delete(key)
			close(result.done)
			return result.raw, result.err
		}
		other := value.(*fetchResult)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-other.done:
			// A cancelled first reader must not cancel another reader's request.
			if errors.Is(other.err, context.Canceled) || errors.Is(other.err, context.DeadlineExceeded) {
				continue
			}
			return other.raw, other.err
		}
	}
	return nil, ctx.Err()
}

func (s *Service) download(ctx context.Context, acct sqlcgen.Account, msg sqlcgen.Message, part string) ([]byte, error) {
	if acct.ReceiveProtocol == "imap" && !netpace.IsInteractive(ctx) && !sleepCtx(ctx, bodyFetchInterval) {
		return nil, ctx.Err()
	}
	s.fetchLim.setLimit(s.settings.CurrentSnapshot().Effective.FetchConcurrency)
	if !s.fetchLim.acquire(ctx) {
		return nil, ctx.Err()
	}
	defer s.fetchLim.release()
	var sizes map[string]int64
	raw, err := s.downloadRaw(ctx, acct, msg, part, &sizes)
	if part != "" && part != "body" {
		return raw, err
	}
	if part == "" && acct.DownloadScope == "full_no_attachments" && !msg.LocalFlag && msg.PreservedAt == nil {
		return raw, err
	}
	if err == nil && part == "body" && acct.ReceiveProtocol == "pop3" {
		parsed, parseErr := mime.Parse(raw, mime.Options{})
		if parseErr != nil {
			return nil, parseErr
		}
		if omitted := omittedParts(parsed); len(omitted) > 0 {
			sizes = omitted
			raw, err = mime.WithoutAttachments(raw, sizes)
		}
	}
	if err == nil && (acct.DownloadScope != "headers" || msg.LocalFlag || msg.PreservedAt != nil) {
		if cacheErr := s.cacheRaw(ctx, acct, msg, raw, sizes); cacheErr != nil {
			if msg.LocalFlag {
				return nil, cacheErr
			}
			s.logger.Warn("cache message body", "message", msg.ID, "error", cacheErr)
		}
	}
	return raw, err
}

func (s *Service) downloadRaw(ctx context.Context, acct sqlcgen.Account, msg sqlcgen.Message, part string, sizes *map[string]int64) ([]byte, error) {
	creds, err := s.accounts.Credentials(ctx, acct)
	if err != nil {
		return nil, err
	}
	mb, err := s.store.GetMailbox(ctx, msg.MailboxID)
	if err != nil {
		return nil, err
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if acct.ReceiveProtocol == "imap" {
		if msg.Uid == nil {
			return nil, errors.New("message has no IMAP uid")
		}
		var raw []byte
		err := s.sessions.Do(fetchCtx, acct.ID, netpace.IsInteractive(ctx), s.imapDialer(acct, creds), func(ctx context.Context, client *imapclient.Client) error {
			selected, err := client.Select(ctx, mb.Path)
			if err != nil {
				return fmt.Errorf("select mailbox: %w", err)
			}
			if mb.Uidvalidity != nil && uint32(*mb.Uidvalidity) != selected.UIDValidity {
				return errors.New("mailbox UIDVALIDITY changed")
			}
			switch part {
			case "body":
				raw, *sizes, err = client.FetchBodyParts(ctx, uint32(*msg.Uid))
			case "":
				raw, err = client.FetchRaw(ctx, uint32(*msg.Uid))
			default:
				raw, err = client.FetchAttachment(ctx, uint32(*msg.Uid), part)
			}
			if err != nil {
				return fmt.Errorf("fetch raw: %w", err)
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
		return raw, nil
	}
	if msg.Pop3Uidl == nil {
		return nil, errors.New("message has no POP3 UIDL")
	}
	client, err := s.dialPOP3(fetchCtx, s.pop3Config(acct, creds))
	if err != nil {
		return nil, fmt.Errorf("connect pop3: %w", err)
	}
	defer client.Close()
	infos, err := client.UIDL(fetchCtx)
	if err != nil {
		return nil, fmt.Errorf("pop3 uidl: %w", err)
	}
	for _, info := range infos {
		if info.UIDL == *msg.Pop3Uidl {
			raw, err := client.Retr(fetchCtx, info.Number)
			if err != nil {
				return nil, fmt.Errorf("pop3 retr: %w", err)
			}
			_ = client.Quit(fetchCtx)
			return raw, nil
		}
	}
	return nil, errors.New("message no longer exists on the POP3 server")
}

// trimCachedBody rebuilds the display copy locally so shrinking the scope
// works offline and does not require another network download.
func (s *Service) trimCachedBody(ctx context.Context, acct sqlcgen.Account, id uuid.UUID) error {
	msg, err := s.store.GetMessage(ctx, id)
	if err != nil {
		return err
	}
	if msg.RawSha256 == "" || msg.LocalFlag || msg.PreservedAt != nil {
		return nil
	}
	raw, err := s.readBlob(msg.RawSha256)
	if err != nil {
		return err
	}
	parsed, err := mime.Parse(raw, mime.Options{})
	if err != nil {
		return err
	}
	omit := omittedParts(parsed)
	if len(omit) == 0 {
		return nil
	}
	display, err := mime.WithoutAttachments(raw, omit)
	if err != nil {
		return err
	}
	return s.cacheRaw(ctx, acct, msg, display, omit)
}

func (s *Service) prepareAttachments(messageID uuid.UUID, parsed *mime.Parsed, sizes map[string]int64) ([]sqlcgen.InsertAttachmentParams, error) {
	attachments := make([]sqlcgen.InsertAttachmentParams, 0, len(parsed.Attachments))
	for _, att := range parsed.Attachments {
		if size, ok := sizes[att.PartPath]; ok {
			att.Size = size
		}
		attSHA := ""
		if len(att.Data) > 0 {
			var err error
			attSHA, err = s.storage.PutBlob(att.Data)
			if err != nil {
				return nil, err
			}
		}
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(messageID.String()+att.PartPath))
		attachments = append(attachments, sqlcgen.InsertAttachmentParams{
			ID: id, MessageID: messageID, PartPath: att.PartPath, Filename: att.Filename,
			ContentType: att.ContentType, Size: att.Size, Sha256: attSHA,
			Disposition: att.Disposition, ContentID: att.ContentID,
		})
	}
	return attachments, nil
}

func omittedParts(parsed *mime.Parsed) map[string]int64 {
	omit := make(map[string]int64)
	for _, att := range parsed.Attachments {
		if strings.HasPrefix(att.ContentType, "image/") && (att.ContentID != "" || att.Disposition == "inline") {
			continue
		}
		omit[att.PartPath] = att.Size
	}
	return omit
}
