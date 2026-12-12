package sync

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/Yeqingky/MailQuay/internal/netpace"
)

func TestLimiterPrioritizesInteractiveWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newLimiter(1)
		ctx := t.Context()
		gate.acquire(ctx)
		next := make(chan string, 2)
		go func() {
			if gate.acquire(ctx) {
				next <- "prefetch"
			}
		}()
		synctest.Wait()
		go func() {
			if gate.acquire(netpace.WithInteractive(ctx)) {
				next <- "reader"
			}
		}()
		synctest.Wait()
		gate.release()
		if got := <-next; got != "reader" {
			t.Errorf("first = %s", got)
		}
		gate.release()
		<-next
		gate.release()
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if gate.acquire(cancelled) {
			t.Error("cancelled request took a slot")
		}
	})
}
