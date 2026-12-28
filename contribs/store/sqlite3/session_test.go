package sqlite3_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sylr/fix2/contribs/store/sqlite3"
	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/transport/mem"
)

type broker struct {
	session.BaseHandler
	orders chan string
}

func (b *broker) FromApp(_ context.Context, _ *session.Session, m *fix.Message, in session.Inbound) error {
	b.orders <- fmt.Sprintf("order %s, seq %d", m.Get(11), in.Seq)
	return nil
}

// An initiator restarted on the same database carries on with its sequence
// numbers: the acceptor, which kept running, takes its Logon.
func TestSessionRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fix2.db")
	l := mem.Listen("broker")
	acceptor := session.NewAcceptor(session.AcceptorOptions{})
	b := &broker{orders: make(chan string, 1)}
	if _, err := acceptor.Add(session.Config{
		ID:      session.SessionID{BeginString: session.FIX44, SenderCompID: "BROKER", TargetCompID: "CLIENT"},
		Handler: b,
	}); err != nil {
		t.Fatal(err)
	}
	acceptor.Listen(l)
	actx, acancel := context.WithCancel(context.Background())
	var awg sync.WaitGroup
	awg.Go(func() { _ = acceptor.Run(actx) })
	defer func() { acancel(); awg.Wait() }()

	id := session.SessionID{BeginString: session.FIX44, SenderCompID: "CLIENT", TargetCompID: "BROKER"}
	run := func(order string) uint64 {
		t.Helper()
		st, err := sqlite3.OpenFile(path, id.String())
		if err != nil {
			t.Fatal(err)
		}
		initiator := session.NewInitiator(session.InitiatorOptions{})
		client, err := initiator.Add(session.Config{ID: id, HeartBtInt: 30 * time.Second, Store: st, Handler: session.BaseHandler{}}, l)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); _ = initiator.Run(ctx) }()
		for client.State() != session.StateLoggedOn {
			if ctx.Err() != nil {
				t.Fatalf("not logged on: %v", client.Err())
			}
			time.Sleep(time.Millisecond)
		}
		receipt, err := client.Send(ctx, fix.NewBuilder(session.FIX44, "D").
			SetString(11, order).
			SetString(55, "AAPL").
			SetString(54, "1"))
		if err != nil {
			t.Fatal(err)
		}
		sent := client.NextSenderSeqNum() - 1
		if err := receipt.Wait(ctx, session.Acknowledged); err != nil {
			t.Fatal(err)
		}
		cancel()
		<-done
		return sent
	}

	first := run("ORD-1")
	if got, want := <-b.orders, fmt.Sprintf("order ORD-1, seq %d", first); got != want {
		t.Errorf("first run: %s, want %s", got, want)
	}
	second := run("ORD-2")
	if second <= first+1 {
		t.Errorf("second run sent order %d, after %d in the first: sequence numbers started over", second, first)
	}
	if got, want := <-b.orders, fmt.Sprintf("order ORD-2, seq %d", second); got != want {
		t.Errorf("second run: %s, want %s", got, want)
	}
}

type rewindHandler struct {
	session.BaseHandler
	entered, release chan struct{}
}

func (h *rewindHandler) FromApp(_ context.Context, _ *session.Session, m *fix.Message, _ session.Inbound) error {
	if string(m.Get(11)) == "pending" {
		close(h.entered)
		<-h.release
	}
	return nil
}

// The peer closes without sending a Logout that could advance the target.
// Stop drains the handler and closes SQLite before the store is reopened.
func TestSessionRewindRestart(t *testing.T) {
	for _, tc := range []string{"pending", "caught-up"} {
		t.Run(tc, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.db")
			open := func() *sqlite3.Store {
				st, err := sqlite3.OpenFile(path, "recovery")
				if err != nil {
					t.Fatal(err)
				}
				return st
			}
			st := open()
			h := &rewindHandler{entered: make(chan struct{}), release: make(chan struct{})}
			l := mem.Listen("acceptor")
			defer l.Close()
			i := session.NewInitiator(session.InitiatorOptions{ReconnectMin: time.Minute, ReconnectMax: time.Minute})
			s, err := i.Add(session.Config{
				ID:            session.SessionID{BeginString: session.FIX44, SenderCompID: "INI", TargetCompID: "ACC"},
				Store:         st,
				Handler:       h,
				LogoutTimeout: time.Second,
			}, l)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			done := make(chan struct{})
			go func() { defer close(done); _ = i.Run(ctx) }()
			defer func() { cancel(); <-done }()
			p := accept(t, l, 1)
			p.expect("A")
			p.send("A", "98", "0", "108", "30")
			p.send("D", "11", "old")
			waitFor(t, "checkpoint 3", func() bool {
				state, err := st.Open(ctx)
				return err == nil && state.NextTarget == 3
			})
			if tc == "pending" {
				p.send("D", "11", "pending")
				select {
				case <-h.entered:
				case <-ctx.Done():
					close(h.release)
					t.Fatal(ctx.Err())
				}
			}
			err = s.SetNextTargetSeqNum(2)
			close(h.release)
			if err != nil {
				t.Fatal(err)
			}
			want := uint64(2)
			if tc == "caught-up" {
				p.seq = 2
				p.send("D", "11", "replacement")
				want = 3
			}
			waitFor(t, "live target", func() bool { return s.NextTargetSeqNum() == want })
			p.conn.Close()
			if err := s.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			<-s.Done()
			restart := open()
			defer restart.Close()
			state, err := restart.Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if state.NextTarget != want {
				t.Errorf("NextTarget after reopen = %d, want %d", state.NextTarget, want)
			}
		})
	}
}
