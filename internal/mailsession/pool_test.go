package mailsession

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/google/uuid"

	"github.com/Yeqingky/MailQuay/internal/imapclient"
)

func TestPoolReusesConnection(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	dial := dialer(t, addr, &dials)
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()

	for range 2 {
		if err := p.Do(context.Background(), id, false, dial, listMailboxes); err != nil {
			t.Fatal(err)
		}
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
}

func TestPoolOpensWorkConnectionsOnDemandAndReuses(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()

	var active, peak atomic.Int32
	started := make(chan struct{}, maxWorkConnections)
	release := make(chan struct{})
	fn := func(context.Context, *imapclient.Client) error {
		now := active.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		started <- struct{}{}
		<-release
		active.Add(-1)
		return nil
	}
	var wg sync.WaitGroup
	for range maxWorkConnections + 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), fn); err != nil {
				t.Error(err)
			}
		}()
	}
	for range maxWorkConnections {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("work connection did not start")
		}
	}
	select {
	case <-started:
		t.Fatal("pool opened more work connections than its limit")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if got := peak.Load(); got != maxWorkConnections {
		t.Fatalf("peak concurrent work = %d, want %d", got, maxWorkConnections)
	}
	if got := dials.Load(); got > maxWorkConnections {
		t.Fatalf("dials = %d, want at most %d", got, maxWorkConnections)
	}

	if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), listMailboxes); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load(); got > maxWorkConnections {
		t.Fatalf("reuse dialed again: dials = %d", got)
	}
}

func TestDedicatedIdleConnectionReservesOneSlot(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()

	idleCtx, cancelIdle := context.WithCancel(context.Background())
	defer cancelIdle()
	idleDone := make(chan error, 1)
	go func() {
		_, _, err := p.RunIdleRound(idleCtx, id, "INBOX", time.Minute, dialer(t, addr, &dials))
		idleDone <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for dials.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if dials.Load() == 0 {
		t.Fatal("IDLE connection was not opened")
	}

	started := make(chan struct{}, maxWorkConnections)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range maxWorkConnections {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), func(context.Context, *imapclient.Client) error {
				started <- struct{}{}
				<-release
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	for range maxWorkConnections {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("work connection did not start")
		}
	}
	if got, want := dials.Load(), int32(MaxConnectionsPerAccount); got != want {
		t.Fatalf("dials = %d, want %d total connections", got, want)
	}

	busy := make(chan error, 1)
	go func() {
		busy <- p.TryDo(context.Background(), id, 50*time.Millisecond, dialer(t, addr, &dials), listMailboxes)
	}()
	select {
	case err := <-busy:
		if !errors.Is(err, ErrBusy) {
			t.Fatalf("sixth connection error = %v, want ErrBusy", err)
		}
	case <-time.After(time.Second):
		t.Fatal("attempt to exceed the per-account limit did not return")
	}

	cancelIdle()
	select {
	case <-idleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("IDLE round did not stop")
	}
	close(release)
	wg.Wait()
}

func TestGatePrefersInteractiveWaiters(t *testing.T) {
	g := newGate(1)
	if ok, err := g.acquire(context.Background(), false, 0); err != nil || !ok {
		t.Fatalf("initial acquire = %v, %v", ok, err)
	}

	order := make(chan string, 3)
	order <- "first"
	normalDone := make(chan struct{})
	go func() {
		defer close(normalDone)
		if ok, err := g.acquire(context.Background(), false, 0); err != nil || !ok {
			t.Errorf("normal acquire = %v, %v", ok, err)
			return
		}
		order <- "normal"
		g.release()
	}()
	time.Sleep(10 * time.Millisecond)
	urgentDone := make(chan struct{})
	go func() {
		defer close(urgentDone)
		if ok, err := g.acquire(context.Background(), true, 0); err != nil || !ok {
			t.Errorf("urgent acquire = %v, %v", ok, err)
			return
		}
		order <- "urgent"
		g.release()
	}()
	time.Sleep(10 * time.Millisecond)
	g.release()
	<-normalDone
	<-urgentDone

	got := []string{<-order, <-order, <-order}
	want := []string{"first", "urgent", "normal"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("acquisition order = %v, want %v", got, want)
		}
	}
}

func TestConnectionLimitReducesWorkSlots(t *testing.T) {
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()
	limitErr := errors.New("too many simultaneous connections")
	failDial := func(context.Context, bool) (*imapclient.Client, error) {
		return nil, limitErr
	}
	if err := p.Do(context.Background(), id, false, failDial, listMailboxes); !errors.Is(err, limitErr) {
		t.Fatalf("dial error = %v, want %v", err, limitErr)
	}
	s := p.session(id)
	if got := s.workGate.currentLimit(); got != minWorkConnections {
		t.Fatalf("work limit after connection error = %d, want %d", got, minWorkConnections)
	}
	s.reap(time.Now().Add(connectionLimitCooldown+time.Second), time.Minute)
	if got := s.workGate.currentLimit(); got != maxWorkConnections {
		t.Fatalf("restored work limit = %d, want %d", got, maxWorkConnections)
	}
}

func TestMutationGateSerializesRemoteWrites(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	mutationDone := make(chan struct{})
	go func() {
		defer close(mutationDone)
		if err := p.DoMutation(context.Background(), id, false, dialer(t, addr, &dials), func(context.Context, *imapclient.Client) error {
			started <- struct{}{}
			<-release
			return nil
		}); err != nil {
			t.Error(err)
		}
	}()
	<-started

	bodyDone := make(chan error, 1)
	go func() {
		bodyDone <- p.Do(context.Background(), id, false, dialer(t, addr, &dials), listMailboxes)
	}()
	select {
	case err := <-bodyDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read-only work was blocked by a mutation")
	}

	secondStarted := make(chan struct{}, 1)
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		if err := p.DoMutation(context.Background(), id, false, dialer(t, addr, &dials), func(context.Context, *imapclient.Client) error {
			secondStarted <- struct{}{}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-secondStarted:
		t.Fatal("two remote mutations ran concurrently")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-mutationDone
	<-secondDone
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want two reusable connections", got)
	}
}

func TestPoolRedialsAfterError(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()
	boom := errors.New("boom")
	fail := func(context.Context, *imapclient.Client) error { return boom }

	if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), fail); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), listMailboxes); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2", got)
	}
}

func TestReapClosesIdleWorkConnections(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	p := NewPool(3 * time.Minute)
	defer p.Close()
	id := uuid.New()
	if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), listMailboxes); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	s := p.sessions[id]
	p.mu.Unlock()
	s.mu.Lock()
	if len(s.work) == 0 {
		s.mu.Unlock()
		t.Fatal("session has no reusable work connection")
	}
	conn := s.work[0].client
	s.mu.Unlock()
	p.reap(time.Now().Add(4 * time.Minute))
	if !conn.Closed() {
		t.Fatal("idle work connection was not closed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.work) != 0 {
		t.Fatalf("reaped session still has %d free connections", len(s.work))
	}
}

func TestTryDoReturnsBusy(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	p := NewPool(time.Minute)
	defer p.Close()
	id := uuid.New()

	started := make(chan struct{}, maxWorkConnections)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range maxWorkConnections {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Do(context.Background(), id, false, dialer(t, addr, &dials), func(context.Context, *imapclient.Client) error {
				started <- struct{}{}
				<-release
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	for range maxWorkConnections {
		<-started
	}

	err := p.TryDo(context.Background(), id, 50*time.Millisecond, dialer(t, addr, &dials), listMailboxes)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	close(release)
	wg.Wait()
	if got := dials.Load(); got != maxWorkConnections {
		t.Fatalf("dials = %d, want %d", got, maxWorkConnections)
	}
}

func TestNilPoolUsesTransientConnection(t *testing.T) {
	addr := startServer(t)
	var dials atomic.Int32
	var p *Pool
	for range 2 {
		if err := p.Do(context.Background(), uuid.New(), false, dialer(t, addr, &dials), listMailboxes); err != nil {
			t.Fatal(err)
		}
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2", got)
	}
}

func listMailboxes(ctx context.Context, c *imapclient.Client) error {
	_, err := c.List(ctx)
	return err
}

func dialer(t *testing.T, addr string, dials *atomic.Int32) DialFunc {
	t.Helper()
	return func(ctx context.Context, interactive bool) (*imapclient.Client, error) {
		dials.Add(1)
		return imapclient.Dial(ctx, imapclient.Config{
			Address: addr, Security: imapclient.SecurityNone,
			Username: "alice", Password: "secret", Timeout: 5 * time.Second,
		})
	}
}

func startServer(t *testing.T) string {
	t.Helper()
	mem := imapmemserver.New()
	user := imapmemserver.NewUser("alice", "secret")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(user)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}},
		InsecureAuth: true,
	})
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = ln.Close()
	})
	return ln.Addr().String()
}
