package sync

import (
	"context"
	"sync"

	"github.com/Yeqingky/MailQuay/internal/netpace"
)

// limiter is a resizable concurrency gate. Settings changes take effect for
// new acquisitions without restarting workers.
type limiter struct {
	mu      sync.Mutex
	limit   int
	active  int
	readers int
	changed chan struct{}
}

func newLimiter(limit int) *limiter {
	if limit < 1 {
		limit = 1
	}
	return &limiter{limit: limit, changed: make(chan struct{})}
}

func (l *limiter) setLimit(limit int) {
	if limit < 1 {
		limit = 1
	}
	l.mu.Lock()
	if l.limit != limit {
		l.limit = limit
		l.notify()
	}
	l.mu.Unlock()
}

func (l *limiter) acquire(ctx context.Context) bool {
	reader := netpace.IsInteractive(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	if reader {
		l.readers++
		defer func() {
			l.readers--
			if l.readers == 0 && ctx.Err() != nil {
				l.notify()
			}
		}()
	}
	for ctx.Err() == nil {
		if l.active < l.limit && (reader || l.readers == 0) {
			l.active++
			return true
		}
		changed := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		l.mu.Lock()
	}
	return false
}

func (l *limiter) notify() { close(l.changed); l.changed = make(chan struct{}) }

func (l *limiter) release() {
	l.mu.Lock()
	if l.active > 0 {
		l.active--
		l.notify()
	}
	l.mu.Unlock()
}

func (l *limiter) currentLimit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}
