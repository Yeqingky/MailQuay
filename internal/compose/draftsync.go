package compose

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
)

// PushDrafts mirrors recently edited drafts for accounts in mirror mode.
func (s *Service) PushDrafts(ctx context.Context) {
	snap, err := s.settings.Get(ctx)
	if err != nil || snap.Values.DraftSyncMode != "mirror" {
		return
	}
	delay := time.Duration(snap.Values.DraftPushDelaySeconds) * time.Second
	drafts, err := s.store.ListDraftsToPush(ctx, time.Now().UTC().Add(-delay))
	if err != nil {
		return
	}
	for _, draft := range drafts {
		if err := s.pushDraft(ctx, draft); err != nil {
			s.logger.Debug("push draft", "draft", draft.ID, "error", err)
		}
	}
}

func (s *Service) pushDraft(ctx context.Context, draft sqlcgen.Draft) error {
	if s.settings.Current().DraftSyncMode != "mirror" || draft.Status != "editing" || draft.SyncState != "local" {
		return nil
	}
	acct, err := s.accounts.Get(ctx, draft.AccountID)
	if err != nil {
		return err
	}
	if acct.ReceiveProtocol != "imap" || acct.ImapAddr == nil {
		return nil
	}
	creds, err := s.accounts.Credentials(ctx, acct)
	if err != nil {
		return err
	}
	draftsBox, err := s.store.GetMailboxByRole(ctx, sqlcgen.GetMailboxByRoleParams{AccountID: acct.ID, Role: "drafts"})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		draftsBox, err = s.store.UpsertMailbox(ctx, sqlcgen.UpsertMailboxParams{
			ID: uuid.MustParse(platform.NewID()), AccountID: acct.ID, Path: "Drafts", Name: "Drafts",
			Delimiter: "/", Role: "drafts", Attributes: []byte("[]"), LocalOnly: false,
			SyncMode: "off", Uidvalidity: nil, Uidnext: nil, Highestmodseq: nil,
		})
		if err != nil {
			return err
		}
	}
	msgID := "<" + draft.ID.String() + "@" + messageDomain(acct.Email) + ">"
	raw, err := s.buildDraftMIME(ctx, acct, draft, msgID)
	if err != nil {
		return err
	}
	err = s.sessions.DoMutation(ctx, acct.ID, false, s.imapDialer(acct, creds), func(ctx context.Context, client *imapclient.Client) error {
		latest, err := s.store.GetDraft(ctx, draft.ID)
		if err != nil {
			return err
		}
		if latest.Status != "editing" || latest.SyncState != "local" || latest.Revision != draft.Revision || s.settings.Current().DraftSyncMode != "mirror" {
			return nil
		}
		selected, err := client.Select(ctx, draftsBox.Path)
		if err != nil {
			return err
		}
		validity := int64(selected.UIDValidity)
		appended, err := client.Append(ctx, draftsBox.Path, []string{"\\Draft"}, time.Now().UTC(), raw)
		if err != nil {
			return fmt.Errorf("append draft: %w", err)
		}
		uid := appended
		var remoteUID *int64
		if uid != 0 {
			v := int64(uid)
			remoteUID = &v
		}
		if err := s.store.SetDraftRemote(ctx, sqlcgen.SetDraftRemoteParams{ID: draft.ID, RemoteUid: remoteUID, RemoteUidvalidity: &validity, SyncState: "pushed", Revision: draft.Revision}); err != nil {
			return err
		}
		if draft.RemoteUid != nil && *draft.RemoteUid > 0 && draft.RemoteUidvalidity != nil && *draft.RemoteUidvalidity == validity && uid != 0 && int64(uid) != *draft.RemoteUid {
			return client.Expunge(ctx, []uint32{uint32(*draft.RemoteUid)})
		}
		return nil
	})
	return err
}

func messageDomain(email string) string {
	parts := strings.SplitN(email, "@", 2)
	if len(parts) == 2 && parts[1] != "" {
		return parts[1]
	}
	return "mailquay.local"
}
