// Package mailsession keeps bounded, reusable IMAP connections per account.
//
// IMAP is stateful: a connection selects one mailbox at a time and commands
// must not interleave. MailQuay reserves one connection for the IDLE listener
// and opens reusable work connections on demand, up to the per-account hard
// limit.
package mailsession

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
)

const (
	// MaxConnectionsPerAccount is the hard per-account IMAP connection limit.
	MaxConnectionsPerAccount = 5
	// maxWorkConnections leaves one slot for the dedicated IDLE listener.
	maxWorkConnections = MaxConnectionsPerAccount - 1
	minWorkConnections = 1
	// connectionLimitCooldown keeps a reduced work limit in place long enough
	// for provider-side throttling to subside.
	connectionLimitCooldown = 5 * time.Minute
)

// DialFunc opens a paced connection. interactive is reserved for callers that
// need to express urgency to the dialer.
type DialFunc func(ctx context.Context, interactive bool) (*imapclient.Client, error)

// Pool owns reusable IMAP connections per account.
type Pool struct {
	idleTimeout time.Duration

	mu        sync.Mutex
	sessions  map[uuid.UUID]*Session
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// NewPool returns a pool with a hard five-connection per-account limit and a
// ten-minute work-connection idle timeout.
func NewPool(idleTimeout time.Duration) *Pool {
	if idleTimeout <= 0 {
		idleTimeout = 10 * time.Minute
	}
	p := &Pool{
		idleTimeout: idleTimeout,
		sessions:    make(map[uuid.UUID]*Session),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	go p.reaper()
	return p
}

// ErrBusy reports that a session stayed busy for the whole wait budget.
var ErrBusy = errors.New("mailsession: account connection busy")

// Configure changes the worker-connection idle timeout.
func (p *Pool) Configure(idleTimeout time.Duration) {
	if p == nil {
		return
	}
	if idleTimeout <= 0 {
		idleTimeout = 10 * time.Minute
	}
	p.mu.Lock()
	p.idleTimeout = idleTimeout
	p.mu.Unlock()
}

// Do runs fn on a reusable work connection. Interactive calls jump the queue.
// A new connection is opened only while the account is below its work-slot
// limit; the dedicated IDLE connection always occupies the fifth slot.
func (p *Pool) Do(ctx context.Context, accountID uuid.UUID, interactive bool, dial DialFunc, fn func(context.Context, *imapclient.Client) error) error {
	return p.do(ctx, accountID, interactive, 0, false, dial, fn)
}

// DoMutation is Do with an additional account-wide mutation gate. Sync, remote
// operations and draft appends stay serialized so they cannot reorder each
// other, while read-only body fetches may use other work connections.
func (p *Pool) DoMutation(ctx context.Context, accountID uuid.UUID, interactive bool, dial DialFunc, fn func(context.Context, *imapclient.Client) error) error {
	return p.do(ctx, accountID, interactive, 0, true, dial, fn)
}

// TryDo runs fn only if a work slot frees up within wait. Callers use it for
// low-priority background work that can simply retry on the next tick.
func (p *Pool) TryDo(ctx context.Context, accountID uuid.UUID, wait time.Duration, dial DialFunc, fn func(context.Context, *imapclient.Client) error) error {
	return p.do(ctx, accountID, false, wait, false, dial, fn)
}

// TryDoMutation is TryDo with the account-wide mutation gate.
func (p *Pool) TryDoMutation(ctx context.Context, accountID uuid.UUID, wait time.Duration, dial DialFunc, fn func(context.Context, *imapclient.Client) error) error {
	return p.do(ctx, accountID, false, wait, true, dial, fn)
}

func (p *Pool) do(ctx context.Context, accountID uuid.UUID, interactive bool, wait time.Duration, mutation bool, dial DialFunc, fn func(context.Context, *imapclient.Client) error) error {
	if p == nil {
		return transient(ctx, dial, interactive, fn)
	}
	s := p.session(accountID)
	if mutation {
		acquired, err := s.mutationGate.acquire(ctx, interactive, wait)
		if err != nil {
			return err
		}
		if !acquired {
			return ErrBusy
		}
		defer s.mutationGate.release()
	}
	acquired, err := s.workGate.acquire(ctx, interactive, wait)
	if err != nil {
		return err
	}
	if !acquired {
		return ErrBusy
	}
	defer s.workGate.release()
	return s.run(ctx, dial, fn)
}

func transient(ctx context.Context, dial DialFunc, interactive bool, fn func(context.Context, *imapclient.Client) error) error {
	c, err := dial(ctx, interactive)
	if err != nil {
		return err
	}
	defer c.Close()
	return fn(ctx, c)
}

// Drop discards the account's connections, for example after account settings
// changed. The next call dials again.
func (p *Pool) Drop(accountID uuid.UUID) {
	if p == nil {
		return
	}
	p.mu.Lock()
	s := p.sessions[accountID]
	delete(p.sessions, accountID)
	p.mu.Unlock()
	if s != nil {
		s.close()
	}
}

// Close closes every connection and stops the idle reaper.
func (p *Pool) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		close(p.stop)
		<-p.done
		p.mu.Lock()
		sessions := p.sessions
		p.sessions = make(map[uuid.UUID]*Session)
		p.mu.Unlock()
		for _, s := range sessions {
			s.close()
		}
	})
}

func (p *Pool) session(accountID uuid.UUID) *Session {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[accountID]
	if s == nil {
		s = newSession()
		p.sessions[accountID] = s
	}
	return s
}

func (p *Pool) reaper() {
	defer close(p.done)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case now := <-ticker.C:
			p.reap(now)
		}
	}
}

// reap closes free work connections that have been idle longer than
// idleTimeout and restores a temporarily reduced work-slot limit.
func (p *Pool) reap(now time.Time) {
	p.mu.Lock()
	idleTimeout := p.idleTimeout
	sessions := make([]*Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.Unlock()
	for _, s := range sessions {
		s.reap(now, idleTimeout)
	}
}

// Session is the per-account connection set and its command gates.
type Session struct {
	workGate     *gate
	mutationGate *gate
	idleGate     *gate

	mu         sync.Mutex
	closed     bool
	work       []*workConn
	live       map[*imapclient.Client]struct{}
	idleClient *imapclient.Client
	workLimit  int
	limitUntil time.Time
}

type workConn struct {
	client   *imapclient.Client
	lastUsed time.Time
}

func newSession() *Session {
	return &Session{
		workGate:     newGate(maxWorkConnections),
		mutationGate: newGate(1),
		idleGate:     newGate(1),
		live:         make(map[*imapclient.Client]struct{}),
		workLimit:    maxWorkConnections,
	}
}

func (s *Session) run(ctx context.Context, dial DialFunc, fn func(context.Context, *imapclient.Client) error) error {
	c, err := s.acquireWorkConn(ctx, dial)
	if err != nil {
		return err
	}
	err = fn(ctx, c)
	s.releaseWorkConn(c, err)
	return err
}

func (s *Session) acquireWorkConn(ctx context.Context, dial DialFunc) (*imapclient.Client, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, errors.New("mailsession: account session closed")
		}
		var ready *workConn
		if n := len(s.work); n > 0 {
			ready = s.work[n-1]
			s.work = s.work[:n-1]
		}
		s.mu.Unlock()

		if ready != nil {
			if !ready.client.Closed() {
				if err := ready.client.Ping(ctx); err == nil {
					return ready.client, nil
				}
			}
			s.discard(ready.client)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		client, err := dial(ctx, false)
		if err != nil {
			s.reportDialFailure(err)
			return nil, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = client.Close()
			return nil, errors.New("mailsession: account session closed")
		}
		s.live[client] = struct{}{}
		s.mu.Unlock()
		return client, nil
	}
}

func (s *Session) releaseWorkConn(client *imapclient.Client, cause error) {
	if client == nil {
		return
	}
	if cause != nil || client.Closed() {
		s.discard(client)
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.discard(client)
		return
	}
	s.work = append(s.work, &workConn{client: client, lastUsed: time.Now()})
	s.mu.Unlock()
}

func (s *Session) reportDialFailure(cause error) {
	if !isConnectionLimit(cause) {
		return
	}
	s.mu.Lock()
	if s.workLimit <= minWorkConnections {
		s.limitUntil = time.Now().Add(connectionLimitCooldown)
		s.mu.Unlock()
		return
	}
	s.workLimit = minWorkConnections
	s.limitUntil = time.Now().Add(connectionLimitCooldown)
	s.workGate.setLimit(minWorkConnections)
	free := s.work
	s.work = nil
	s.mu.Unlock()
	for _, conn := range free {
		s.discard(conn.client)
	}
}

func (s *Session) reap(now time.Time, idleTimeout time.Duration) {
	s.mu.Lock()
	if s.workLimit < maxWorkConnections && !now.Before(s.limitUntil) {
		s.workLimit = maxWorkConnections
		s.limitUntil = time.Time{}
		s.workGate.setLimit(maxWorkConnections)
	}
	var stale []*imapclient.Client
	kept := s.work[:0]
	for _, conn := range s.work {
		if now.Sub(conn.lastUsed) >= idleTimeout || conn.client.Closed() {
			stale = append(stale, conn.client)
			continue
		}
		kept = append(kept, conn)
	}
	s.work = kept
	s.mu.Unlock()
	for _, client := range stale {
		s.discard(client)
	}
}

// discard closes a connection and removes it from the live set.
func (s *Session) discard(client *imapclient.Client) {
	if client == nil {
		return
	}
	s.mu.Lock()
	delete(s.live, client)
	s.mu.Unlock()
	_ = client.Close()
}

func (s *Session) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.work = nil
	live := make([]*imapclient.Client, 0, len(s.live))
	for client := range s.live {
		live = append(live, client)
	}
	s.live = make(map[*imapclient.Client]struct{})
	s.idleClient = nil
	s.mu.Unlock()
	for _, client := range live {
		_ = client.Close()
	}
}

func isConnectionLimit(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, phrase := range []string{
		"too many connections", "too many simultaneous connections",
		"connection limit", "maximum number of connections",
		"max connections", "connection quota",
	} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// gate limits concurrent holders while preferring interactive waiters.
type gate struct {
	mu      sync.Mutex
	limit   int
	active  int
	waiters []*waiter
}

type waiter struct {
	ch       chan struct{}
	urgent   bool
	granted  bool
	canceled bool
}

func newGate(limit int) *gate {
	if limit < 1 {
		limit = 1
	}
	return &gate{limit: limit}
}

// acquire blocks until the gate has a free slot. A positive timeout returns
// false when the budget expires first.
func (g *gate) acquire(ctx context.Context, urgent bool, timeout time.Duration) (bool, error) {
	g.mu.Lock()
	if g.active < g.limit {
		g.active++
		g.mu.Unlock()
		return true, nil
	}
	w := &waiter{ch: make(chan struct{}), urgent: urgent}
	if urgent {
		idx := 0
		for idx < len(g.waiters) && g.waiters[idx].urgent {
			idx++
		}
		g.waiters = append(g.waiters, nil)
		copy(g.waiters[idx+1:], g.waiters[idx:])
		g.waiters[idx] = w
	} else {
		g.waiters = append(g.waiters, w)
	}
	g.mu.Unlock()

	var timer *time.Timer
	var expired <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-w.ch:
		return true, nil
	case <-ctx.Done():
		g.abandon(w)
		return false, ctx.Err()
	case <-expired:
		g.abandon(w)
		return false, nil
	}
}

// abandon removes a waiter that gave up. If the gate was granted in the same
// instant, ownership is handed to the next waiter.
func (g *gate) abandon(w *waiter) {
	g.mu.Lock()
	if w.granted {
		g.active--
		g.dispatchLocked()
		g.mu.Unlock()
		return
	}
	w.canceled = true
	g.mu.Unlock()
}

func (g *gate) release() {
	g.mu.Lock()
	if g.active > 0 {
		g.active--
	}
	g.dispatchLocked()
	g.mu.Unlock()
}

func (g *gate) setLimit(limit int) {
	if limit < 1 {
		limit = 1
	}
	g.mu.Lock()
	g.limit = limit
	g.dispatchLocked()
	g.mu.Unlock()
}

func (g *gate) currentLimit() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.limit
}

func (g *gate) dispatchLocked() {
	for g.active < g.limit && len(g.waiters) > 0 {
		w := g.waiters[0]
		g.waiters = g.waiters[1:]
		if w.canceled {
			continue
		}
		w.granted = true
		g.active++
		close(w.ch)
	}
}
