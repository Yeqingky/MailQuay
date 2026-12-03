package mailsession

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
)

// ErrIdleUnsupported reports that the server does not advertise IDLE.
var ErrIdleUnsupported = errors.New("mailsession: server does not support IDLE")

// RunIdleRound enters IDLE on the account's dedicated listener connection.
// Work connections are opened separately and never interrupt this listener.
func (p *Pool) RunIdleRound(ctx context.Context, accountID uuid.UUID, mailboxPath string, timeout time.Duration, dial DialFunc) (changed, interrupted bool, err error) {
	if p == nil {
		return false, false, errors.New("mailsession: IDLE requires a connection pool")
	}
	return p.session(accountID).runDedicatedIdle(ctx, dial, mailboxPath, timeout)
}

func (s *Session) runDedicatedIdle(ctx context.Context, dial DialFunc, mailboxPath string, timeout time.Duration) (bool, bool, error) {
	acquired, err := s.idleGate.acquire(ctx, false, 0)
	if err != nil {
		return false, false, err
	}
	if !acquired {
		return false, false, ErrBusy
	}
	defer s.idleGate.release()

	client, err := s.idleConn(ctx, dial)
	if err != nil {
		return false, false, err
	}
	if !client.SupportsIdle() {
		s.discardIdleConnection(client)
		return false, false, ErrIdleUnsupported
	}
	if _, err := client.Select(ctx, mailboxPath); err != nil {
		s.discardIdleConnection(client)
		return false, false, err
	}
	changed, interrupted, err := client.IdleInterruptible(ctx, timeout, nil)
	if err != nil {
		s.discardIdleConnection(client)
	}
	return changed, interrupted, err
}

func (s *Session) idleConn(ctx context.Context, dial DialFunc) (*imapclient.Client, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.New("mailsession: account session closed")
	}
	if s.idleClient != nil && !s.idleClient.Closed() {
		client := s.idleClient
		s.mu.Unlock()
		return client, nil
	}
	old := s.idleClient
	s.idleClient = nil
	if old != nil {
		delete(s.live, old)
	}
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, err := dial(ctx, false)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = client.Close()
		return nil, errors.New("mailsession: account session closed")
	}
	s.idleClient = client
	s.live[client] = struct{}{}
	s.mu.Unlock()
	return client, nil
}

func (s *Session) discardIdleConnection(client *imapclient.Client) {
	s.mu.Lock()
	if s.idleClient == client {
		s.idleClient = nil
		delete(s.live, client)
	}
	s.mu.Unlock()
	_ = client.Close()
}
