package smtpclient

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	smtp "github.com/emersion/go-smtp"
)

const (
	// SessionIdleTimeout closes a reused connection after five idle minutes.
	SessionIdleTimeout = 5 * time.Minute
	// sessionMaxMessages recycles a connection after a bounded number of
	// transactions, before provider-side message limits are hit.
	sessionMaxMessages = 100
)

// Session keeps one authenticated SMTP connection for an account. Callers
// serialize access through the session; an idle connection is checked with
// NOOP before reuse and dropped after any transaction or transport error.
type Session struct {
	mu       sync.Mutex
	cfg      Config
	client   *smtp.Client
	conn     net.Conn
	lastUsed time.Time
	sends    int
}

// NewSession returns an idle SMTP session.
func NewSession() *Session {
	return &Session{}
}

// Send submits one message, reusing the account's authenticated connection
// when it is healthy. The caller must not invoke Send concurrently for the
// same account; the session serializes calls with a mutex anyway.
func (s *Session) Send(ctx context.Context, cfg Config, from string, recipients []string, raw []byte) error {
	return s.SendWithCommit(ctx, cfg, from, recipients, raw, nil)
}

// SendWithCommit calls beforeCommit immediately before terminating DATA.
func (s *Session) SendWithCommit(ctx context.Context, cfg Config, from string, recipients []string, raw []byte, beforeCommit func() error) error {
	timeout, err := validateSend(cfg, from, recipients)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.client != nil && (s.cfg != cfg || time.Since(s.lastUsed) >= SessionIdleTimeout || s.sends >= sessionMaxMessages) {
		s.dropLocked()
	}
	if s.client != nil {
		if err := s.noopLocked(ctx, timeout); err != nil {
			s.dropLocked()
		}
	}
	if s.client == nil {
		dialCtx, cancel := context.WithTimeout(ctx, timeout)
		client, conn, err := dial(dialCtx, cfg, timeout)
		cancel()
		if err != nil {
			return err
		}
		s.client = client
		s.conn = conn
		s.cfg = cfg
		s.sends = 0
	}

	if err := sendOnClient(ctx, s.client, s.conn, timeout, from, recipients, raw, beforeCommit); err != nil {
		s.recoverLocked(ctx, timeout)
		return err
	}
	s.lastUsed = time.Now()
	s.sends++
	return nil
}

// CloseIfIdle closes a connection that has been idle for at least
// SessionIdleTimeout. It is safe to call from a periodic reaper.
func (s *Session) CloseIfIdle(now time.Time) bool {
	if s == nil || !s.mu.TryLock() {
		return false
	}
	defer s.mu.Unlock()
	if s.client == nil || now.Sub(s.lastUsed) < SessionIdleTimeout {
		return false
	}
	s.dropLocked()
	return true
}

// Close terminates the reusable connection.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.dropLocked()
	s.mu.Unlock()
}

func (s *Session) noopLocked(ctx context.Context, timeout time.Duration) error {
	if s.client == nil || s.conn == nil {
		return errors.New("smtpclient: session is not connected")
	}
	return do(ctx, s.conn, timeout, func() error {
		return s.client.Noop()
	})
}

// recoverLocked attempts RSET after a rejected transaction. A connection that
// cannot be reset is discarded so the next Send starts clean.
func (s *Session) recoverLocked(ctx context.Context, timeout time.Duration) {
	if s.client == nil {
		return
	}
	if ctx.Err() != nil {
		s.dropLocked()
		return
	}
	resetTimeout := min(timeout, 5*time.Second)
	resetCtx, cancel := context.WithTimeout(context.Background(), resetTimeout)
	err := do(resetCtx, s.conn, resetTimeout, func() error {
		return s.client.Reset()
	})
	cancel()
	if err != nil {
		s.dropLocked()
		return
	}
	s.lastUsed = time.Now()
}

// dropLocked closes the transport without waiting for a QUIT exchange.
func (s *Session) dropLocked() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.client = nil
	s.conn = nil
	s.cfg = Config{}
	s.sends = 0
}
