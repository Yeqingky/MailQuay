package smtpclient

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	smtp "github.com/emersion/go-smtp"
)

type testBackend struct {
	mu          sync.Mutex
	connections int
	messages    int
	resets      int
	rejectRcpt  bool
}

func (b *testBackend) NewSession(*smtp.Conn) (smtp.Session, error) {
	b.mu.Lock()
	b.connections++
	b.mu.Unlock()
	return &testSession{backend: b}, nil
}

type testSession struct {
	backend *testBackend
}

func (s *testSession) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *testSession) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, username, password string) error {
		if username != "alice" || password != "secret" {
			return smtp.ErrAuthFailed
		}
		return nil
	}), nil
}

func (s *testSession) Mail(string, *smtp.MailOptions) error { return nil }

func (s *testSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	s.backend.mu.Lock()
	reject := s.backend.rejectRcpt
	s.backend.mu.Unlock()
	if reject {
		return &smtp.SMTPError{Code: 550, Message: "recipient rejected"}
	}
	_ = to
	return nil
}

func (s *testSession) Data(r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	s.backend.mu.Lock()
	s.backend.messages++
	s.backend.mu.Unlock()
	return nil
}

func (s *testSession) Reset() {
	s.backend.mu.Lock()
	s.backend.resets++
	s.backend.mu.Unlock()
}

func (s *testSession) Logout() error { return nil }

func startTestServer(t *testing.T, backend *testBackend) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := smtp.NewServer(backend)
	server.Domain = "localhost"
	server.AllowInsecureAuth = true
	server.ReadTimeout = 5 * time.Second
	server.WriteTimeout = 5 * time.Second
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = ln.Close()
	})
	return ln.Addr().String()
}

func testConfig(addr string) Config {
	return Config{
		Address: addr, Security: SecurityNone, Username: "alice", Password: "secret",
		HELOHostname: "localhost", Timeout: 5 * time.Second,
	}
}

func TestSessionReusesAuthenticatedConnection(t *testing.T) {
	backend := &testBackend{}
	addr := startTestServer(t, backend)
	cfg := testConfig(addr)
	session := NewSession()
	defer session.Close()

	for range 2 {
		if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
			t.Fatal(err)
		}
	}
	backend.mu.Lock()
	connections, messages := backend.connections, backend.messages
	backend.mu.Unlock()
	if connections != 1 {
		t.Fatalf("connections = %d, want 1", connections)
	}
	if messages != 2 {
		t.Fatalf("messages = %d, want 2", messages)
	}

	session.Close()
	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.connections != 2 {
		t.Fatalf("connections after Close = %d, want 2", backend.connections)
	}
}

func TestSessionReusesConnectionAfterPingAge(t *testing.T) {
	backend := &testBackend{}
	addr := startTestServer(t, backend)
	cfg := testConfig(addr)
	session := NewSession()
	defer session.Close()

	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	session.mu.Lock()
	session.lastUsed = time.Now().Add(-time.Minute)
	session.mu.Unlock()
	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.connections != 1 {
		t.Fatalf("connections = %d, want 1", backend.connections)
	}
	if backend.messages != 2 {
		t.Fatalf("messages = %d, want 2", backend.messages)
	}
}

func TestSessionResetsAfterRejectedRecipient(t *testing.T) {
	backend := &testBackend{}
	addr := startTestServer(t, backend)
	cfg := testConfig(addr)
	session := NewSession()
	defer session.Close()

	backend.mu.Lock()
	backend.rejectRcpt = true
	backend.mu.Unlock()
	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err == nil {
		t.Fatal("rejected recipient was accepted")
	}
	backend.mu.Lock()
	backend.rejectRcpt = false
	backend.mu.Unlock()
	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.resets == 0 {
		t.Fatal("session did not send RSET after a rejected transaction")
	}
	if backend.connections != 1 {
		t.Fatalf("connections = %d, want 1", backend.connections)
	}
}

func TestSessionCloseIfIdle(t *testing.T) {
	backend := &testBackend{}
	addr := startTestServer(t, backend)
	cfg := testConfig(addr)
	session := NewSession()
	defer session.Close()

	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	session.mu.Lock()
	session.lastUsed = time.Now().Add(-SessionIdleTimeout)
	session.mu.Unlock()
	if !session.CloseIfIdle(time.Now()) {
		t.Fatal("idle session was not closed")
	}
	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.connections != 2 {
		t.Fatalf("connections = %d, want 2", backend.connections)
	}
}

func TestSessionReconnectsAfterIdleTimeout(t *testing.T) {
	backend := &testBackend{}
	addr := startTestServer(t, backend)
	cfg := testConfig(addr)
	session := NewSession()
	defer session.Close()

	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	session.mu.Lock()
	session.lastUsed = time.Now().Add(-SessionIdleTimeout)
	session.mu.Unlock()
	if err := session.Send(context.Background(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.connections != 2 {
		t.Fatalf("connections = %d, want 2", backend.connections)
	}
}

func TestSessionRedialsImmediatelyAfterDisconnect(t *testing.T) {
	backend := &testBackend{}
	cfg := testConfig(startTestServer(t, backend))
	session := NewSession()
	defer session.Close()
	send := func() {
		t.Helper()
		if err := session.Send(t.Context(), cfg, "alice@example.com", []string{"bob@example.com"}, []byte("Subject: test\r\n\r\nbody\r\n")); err != nil {
			t.Fatal(err)
		}
	}
	send()
	if err := session.conn.Close(); err != nil {
		t.Fatal(err)
	}
	send()
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.messages != 2 || backend.connections != 2 {
		t.Fatalf("messages=%d connections=%d", backend.messages, backend.connections)
	}
}
