package session_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/transport"
	"github.com/sylr/fix2/transport/mem"
)

// logoutHeldListener accepts connections whose write holding a Logout goes
// through, then returns only once the connection is closed: the
// counterparty reads it, and may hang up, before the writer is done.
type logoutHeldListener struct{ transport.Listener }

func (l logoutHeldListener) Accept(ctx context.Context) (transport.Conn, error) {
	c, err := l.Listener.Accept(ctx)
	if err != nil {
		return nil, err
	}
	return &logoutHeldConn{Conn: c, closed: make(chan struct{})}, nil
}

type logoutHeldConn struct {
	transport.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *logoutHeldConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err == nil && bytes.Contains(b, []byte("\x0135=5\x01")) {
		<-c.closed
	}
	return n, err
}

func (c *logoutHeldConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// The counterparty hanging up once it read the answer to its Logout, before
// our writer is done with it, is still the counterparty logging out, its
// Text the reason: not a connection lost.
func TestLogoutReasonWhenAnswerReadBeforeWritten(t *testing.T) {
	l := mem.Listen("acceptor")
	a := session.NewAcceptor(session.AcceptorOptions{})
	rec := newRecorder()
	_, err := a.Add(session.Config{
		ID:      session.SessionID{BeginString: session.FIX44, SenderCompID: "INI", TargetCompID: "ACC"},
		Handler: rec,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.Listen(logoutHeldListener{l})
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- a.Run(ctx) }()
	defer func() { cancel(); <-ran }()

	p := logOnPeer(t, l, rec)
	p.send("5", 0, "58", "end of day")
	p.expect("5")
	p.conn.Close()
	rec.wait(t, func() bool { return len(rec.logouts) == 1 })
	rec.mu.Lock()
	reason := rec.logouts[0]
	rec.mu.Unlock()
	var le *session.LogoutError
	if !errors.As(reason, &le) || !le.ByCounterparty || le.Text != "end of day" {
		t.Errorf("logout reason %v, want the counterparty's Logout", reason)
	}
}
