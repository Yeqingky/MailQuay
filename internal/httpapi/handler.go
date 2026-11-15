package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Yeqingky/MailQuay/internal/account"
	"github.com/Yeqingky/MailQuay/internal/auth"
	"github.com/Yeqingky/MailQuay/internal/compose"
	"github.com/Yeqingky/MailQuay/internal/config"
	"github.com/Yeqingky/MailQuay/internal/crypto"
	"github.com/Yeqingky/MailQuay/internal/events"
	"github.com/Yeqingky/MailQuay/internal/httpapi/oapi"
	"github.com/Yeqingky/MailQuay/internal/mailbox"
	"github.com/Yeqingky/MailQuay/internal/message"
	"github.com/Yeqingky/MailQuay/internal/platform"
	"github.com/Yeqingky/MailQuay/internal/push"
	"github.com/Yeqingky/MailQuay/internal/search"
	"github.com/Yeqingky/MailQuay/internal/settings"
	"github.com/Yeqingky/MailQuay/internal/storage"
	"github.com/Yeqingky/MailQuay/internal/store"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
	syncservice "github.com/Yeqingky/MailQuay/internal/sync"
)

// SearchRebuildFunc starts an asynchronous search index rebuild and returns
// the task id that tracks it.
type SearchRebuildFunc func(ctx context.Context) (uuid.UUID, error)

// Server implements the generated HTTP interface.
type Server struct {
	store          *store.Store
	cfg            *config.Config
	auth           *auth.Service
	accounts       *account.Service
	mailboxes      *mailbox.Service
	messages       *message.Service
	compose        *compose.Service
	settings       *settings.Service
	avatarSettings avatarSettingsSource
	sync           *syncservice.Service
	index          *search.Index
	reindex        SearchRebuildFunc
	hub            *events.Hub
	blobs          *storage.Store
	logger         *slog.Logger
	logs           *platform.LogBuffer
	oauth          *OAuth
	cipher         *crypto.Cipher
	push           *push.Service
}

// NewServer builds the HTTP server.
func NewServer(st *store.Store, cfg *config.Config, authSvc *auth.Service, accounts *account.Service,
	mailboxes *mailbox.Service, messages *message.Service, composeSvc *compose.Service,
	settingsSvc *settings.Service, syncSvc *syncservice.Service, index *search.Index, reindex SearchRebuildFunc,
	hub *events.Hub, blobs *storage.Store, logger *slog.Logger, cipher *crypto.Cipher, logs *platform.LogBuffer,
	pushSvc *push.Service) *Server {
	return &Server{
		store: st, cfg: cfg, auth: authSvc, accounts: accounts, mailboxes: mailboxes,
		messages: messages, compose: composeSvc, settings: settingsSvc, avatarSettings: settingsSvc, sync: syncSvc,
		index: index, reindex: reindex, hub: hub, blobs: blobs, logger: logger, cipher: cipher, logs: logs, push: pushSvc,
		oauth: NewOAuth(cfg, settingsSvc, st, accounts, cipher),
	}
}

type openapiUUID = openapi_types.UUID

type ctxKey int

const userKey ctxKey = 1

const csrfKey ctxKey = 2

// WithUser stores the authenticated session in a request context.
func WithUser(ctx context.Context, sess *auth.Session) context.Context {
	return context.WithValue(ctx, userKey, sess)
}

// UserFrom returns the authenticated session, if any.
func UserFrom(ctx context.Context) (*auth.Session, bool) {
	sess, ok := ctx.Value(userKey).(*auth.Session)
	return sess, ok
}

// WithCSRFToken stores the CSRF token issued for the current session.
func WithCSRFToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, csrfKey, token)
}

// CSRFTokenFrom returns the CSRF token issued for the current session.
func CSRFTokenFrom(ctx context.Context) (string, bool) {
	token, ok := ctx.Value(csrfKey).(string)
	return token, ok && token != ""
}

func (s *Server) user(ctx context.Context) (sqlcgen.User, bool) {
	sess, ok := UserFrom(ctx)
	if !ok || sess == nil {
		return sqlcgen.User{}, false
	}
	return sess.User, true
}

func (s *Server) error(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	payload := oapi.ErrorResponse{}
	payload.Error.Code = code
	payload.Error.Message = message
	if id, ok := r.Context().Value(requestIDKey).(string); ok {
		payload.Error.RequestId = &id
	}
	writeJSON(w, status, payload)
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.logger.Error("request failed", "path", r.URL.Path, "error", err)
	s.error(w, r, http.StatusInternalServerError, "internal_error", "An unexpected error occurred.")
}

// safeMessage returns err's text only when it carries one of the typed
// user-facing errors; anything else (database, file, IMAP) is logged and
// replaced by a fixed fallback so internal detail never reaches the client.
func (s *Server) safeMessage(r *http.Request, err error, fallback string, exposed ...error) string {
	for _, target := range exposed {
		if errors.Is(err, target) {
			return err.Error()
		}
	}
	s.logger.Error("request failed", "path", r.URL.Path, "error", err)
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func decodeJSON(r *http.Request, target any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 3<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(target)
}

func toUUID(id interface{ String() string }) (uuid.UUID, bool) {
	parsed, err := uuid.Parse(id.String())
	return parsed, err == nil
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func boolValue(v *bool, fallback bool) bool {
	if v == nil {
		return fallback
	}
	return *v
}

func mapAccountError(err error, w http.ResponseWriter, r *http.Request, s *Server) bool {
	switch {
	case errors.Is(err, account.ErrNotFound), errors.Is(err, message.ErrNotFound),
		errors.Is(err, mailbox.ErrNotFound), errors.Is(err, compose.ErrNotFound):
		s.error(w, r, http.StatusNotFound, "not_found", "The requested resource does not exist.")
		return true
	case errors.Is(err, auth.ErrUnauthorized):
		s.error(w, r, http.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return true
	}
	return false
}

func trimLower(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("content exceeds limit")
	}
	return data, nil
}
