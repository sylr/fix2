package session_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/fix/session/store/memstore"
	"github.com/sylr/fix2/transport"
	"github.com/sylr/fix2/transport/mem"
)

// outOfRange is a Logon asking for a HeartBtInt no acceptor of these tests
// accepts.
var outOfRange = []string{"98", "0", "108", "301"}

// The Logout that refuses a Logon goes out whatever follows the Logon, and
// however long the store takes to sync it, within WriteTimeout. The handler
// does not see the Logon, nor is it asked about another.
func TestLogonRefused_LogoutWritten(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		after string // MsgType of a message right after the Logon
	}{
		{"a Heartbeat after it", 0, "0"},
		{"a Logon after it", 0, "A"},
		{"a Logout after it", 0, "5"},
		{"slow Sync", 2 * time.Second, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := newSyncStore()
				st.delay.Store(int64(tc.delay))
				spy := &adminSpy{}
				s, rec, p := acceptorPeer(t, func(c *session.Config) {
					c.Store, c.LogonTimeout, c.WriteTimeout = st, time.Second, 10*time.Second
					spy.Handler = c.Handler
					c.Handler = spy
				})
				raw := fromInitiator(1).build("A", outOfRange...).Build()
				switch tc.after {
				case "":
				case "A":
					raw = append(raw, fromInitiator(2).build("A", "98", "0", "108", "30").Build()...)
				default:
					raw = append(raw, fromInitiator(2).build(tc.after).Build()...)
				}
				p.writeRaw(raw)
				p.expect("5", "34", "1", "58", "Invalid HeartBtInt(108), expected value between 1 and 300 seconds")
				ended(t, p)
				refusedLogon(t, rec)
				if got := spy.got(); len(got) != 0 {
					t.Errorf("FromAdmin got %q, want nothing of a Logon refused", got)
				}
				if s.NextTargetSeqNum() != 1 {
					t.Errorf("NextTargetSeqNum = %d, want 1", s.NextTargetSeqNum())
				}
			})
		})
	}
}

// halfClosing is a listener whose connections end, for reading only, after
// what they first read.
type halfClosing struct{ *mem.Listener }

func (l halfClosing) Accept(ctx context.Context) (transport.Conn, error) {
	c, err := l.Listener.Accept(ctx)
	return &halfClosed{Conn: c}, err
}

type halfClosed struct {
	transport.Conn
	ended bool
}

func (c *halfClosed) Read(b []byte) (int, error) {
	if c.ended {
		return 0, io.EOF
	}
	c.ended = true
	return c.Conn.Read(b)
}

// So does it if the counterparty closes its side only, or the application
// logs out or stops the session meanwhile, which wait for it.
func TestLogonRefused_LogoutWrittenWhileEnding(t *testing.T) {
	for name, end := range map[string]func(context.Context, *session.Session) error{
		"half-closed":                  nil,
		"half-closed within a message": nil,
		"Logout":                       func(ctx context.Context, s *session.Session) error { return s.Logout(ctx, "bye") },
		"Stop":                         func(ctx context.Context, s *session.Session) error { return s.Stop(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := newSyncStore()
				st.delay.Store(int64(2 * time.Second))
				a := session.NewAcceptor(session.AcceptorOptions{})
				s, err := a.Add(session.Config{
					ID:      session.SessionID{BeginString: session.FIX44, SenderCompID: "ACC", TargetCompID: "INI"},
					Handler: newRecorder(), Store: st,
				})
				if err != nil {
					t.Fatal(err)
				}
				l := mem.Listen("acceptor")
				if end == nil {
					a.Listen(halfClosing{l})
				} else {
					a.Listen(l)
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); a.Run(ctx) }()
				t.Cleanup(func() { cancel(); <-done })
				p := dialPeer(t, l)
				raw := fromInitiator(1).build("A", outOfRange...).Build()
				if name == "half-closed within a message" {
					raw = append(raw, "8=F"...)
				}
				p.writeRaw(raw)
				synctest.Wait()
				if end != nil {
					wait, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := end(wait, s); err != nil {
						t.Error(err)
					}
				}
				p.expect("5", "34", "1")
				ended(t, p)
			})
		})
	}
}

// A HeartBtInt is accepted up to the maximum, beyond a 32-bit int too.
func TestLogon_LongestHeartBtInt(t *testing.T) {
	for _, hb := range []string{"2147483647", "2147483648", "9223372036"} {
		t.Run(hb, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, _, p := acceptorPeer(t, func(c *session.Config) { c.MaxHeartBtInt = 9223372036 * time.Second })
				p.write(fromInitiator(1), "A", "98", "0", "108", hb)
				p.expect("A")
			})
		})
	}
}

// The bounds are compared with the other's default when it is left out.
func TestConfig_HeartBtIntBounds(t *testing.T) {
	cfg := session.Config{ID: session.SessionID{BeginString: session.FIX44, SenderCompID: "ACC", TargetCompID: "INI"}, Handler: newRecorder()}
	for _, tc := range []struct {
		min, max time.Duration
		ok       bool
	}{
		{0, 0, true}, {300 * time.Second, 0, true}, {301 * time.Second, 0, false}, {0, time.Second, true}, {20 * time.Second, 10 * time.Second, false},
	} {
		cfg.MinHeartBtInt, cfg.MaxHeartBtInt = tc.min, tc.max
		if err := cfg.Validate(); (err == nil) != tc.ok {
			t.Errorf("bounds %v and %v: %v, valid %v wanted", tc.min, tc.max, err, tc.ok)
		}
	}
}

// A Logon refused is not processed, and LastMsgSeqNumProcessed (369) of the
// Logout refusing it does not say it is.
func TestLogonRefused_LastMsgSeqNumProcessed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, rec, l := acceptorAt(t, func(c *session.Config) { c.LastMsgSeqNumProcessed = true })
		p := dialPeer(t, l)
		p.write(fromInitiator(1), "A", "98", "0", "108", "30")
		p.expect("A", "34", "1")
		rec.wait(t, func() bool { return rec.logons == 1 })
		p.write(fromInitiator(2), "1", "112", "T")
		p.expect("0", "34", "2")
		p.conn.Close()
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		for i, tc := range []struct {
			seq    int
			fields []string
		}{
			{3, outOfRange},
			{4, outOfRange},
			{1, append(slices.Clone(outOfRange), "141", "Y")}, // resets nothing
			{1, []string{"98", "0", "108", "30"}},             // too low
		} {
			p := dialPeer(t, l)
			p.write(fromInitiator(tc.seq), "A", tc.fields...)
			p.expect("5", "34", string(rune('3'+i)), "369", "2")
			ended(t, p)
		}
	})
}

// The range an acceptor accepts, as told and as applied.
func TestLogonRefused_HeartBtIntRange(t *testing.T) {
	const most = 9223372036 * time.Second // whole seconds a Duration holds
	for _, tc := range []struct {
		name     string
		min, max time.Duration
		hb, text string
	}{
		{"range", 10 * time.Second, 60 * time.Second, "9", "Invalid HeartBtInt(108), expected value between 10 and 60 seconds"},
		{"one value", 30 * time.Second, 30 * time.Second, "31", "Invalid HeartBtInt(108), expected value 30 seconds"},
		{"the longest", most, most, "10", "Invalid HeartBtInt(108), expected value 9223372036 seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, rec, p := acceptorPeer(t, func(c *session.Config) { c.MinHeartBtInt, c.MaxHeartBtInt = tc.min, tc.max })
				p.write(fromInitiator(1), "A", "98", "0", "108", tc.hb)
				if got := string(p.expect("5").Get(58)); got != tc.text {
					t.Errorf("Logout Text %q, want %q", got, tc.text)
				}
				ended(t, p)
				refusedLogon(t, rec)
			})
		})
	}
}

// Logging out already, a message held ahead of a gap rejected for its
// OrigSendingTime stops what is held after it all the same.
func TestHeldArrival_RejectedWhileLoggingOut(t *testing.T) {
	for name, fill := range map[string]func(p *peer){
		"missing message": func(p *peer) { p.write(from(session.FIX44, 2), "D", "11", "O2") },
		"reset past them": func(p *peer) { p.write(from(session.FIX44, 5), "4", "36", "6") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, rec, p := loggedOn(t, func(c *session.Config) { c.LogoutTimeout = time.Minute })
				later := string(fix.AppendUTCTimestamp(nil, time.Now().Add(time.Second), fix.Milliseconds))
				p.write(from(session.FIX44, 3), "D", "43", "Y", "122", later, "11", "O3")
				p.expect("2", "7", "2")
				p.write(from(session.FIX44, 4), "D", "11", "O4")
				synctest.Wait()
				done := make(chan error, 1)
				go func() { done <- s.Logout(context.Background(), "bye") }()
				p.expect("5")
				fill(p)
				p.expect("3", "45", "3", "373", "10")
				synctest.Wait()
				rec.mu.Lock()
				if slices.Contains(rec.apps, "O3") || slices.Contains(rec.apps, "O4") {
					t.Errorf("delivered %q, neither O3 nor O4 wanted", rec.apps)
				}
				rec.mu.Unlock()
				if got := s.NextTargetSeqNum(); got != 4 {
					t.Errorf("NextTargetSeqNum = %d, want 4", got)
				}
				p.conn.Close()
				<-done
			})
		})
	}
}

// A message rejected for its OrigSendingTime is told counted, and the store
// has it so.
func TestOrigSendingTimeRejectedCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, st := make(rejects, 4), memstore.New()
		_, _, p := loggedOn(t, func(c *session.Config) { c.Observer, c.Store = obs, st })
		later := string(fix.AppendUTCTimestamp(nil, time.Now().Add(time.Second), fix.Milliseconds))
		p.write(from(session.FIX44, 2), "D", "43", "Y", "122", later, "11", "O2")
		p.expect("3", "45", "2", "373", "10")
		p.expect("5")
		if r := obs.next(t); r.Seq != 2 || !r.Counted {
			t.Errorf("observed %+v, want 2 counted", r)
		}
		ended(t, p)
		synctest.Wait()
		if state, err := st.Open(context.Background()); err != nil || state.NextTarget != 3 {
			t.Errorf("stored NextTarget = %d, %v, want 3", state.NextTarget, err)
		}
	})
}

// logoutless is a store that fails to append a Logout.
type logoutless struct{ *memstore.Store }

func (l logoutless) Append(ctx context.Context, gen, seq uint64, raw []byte) error {
	if m, err := fix.Parse(raw); err == nil && string(m.MsgType()) == "5" {
		return errors.New("disk full")
	}
	return l.Store.Append(ctx, gen, seq, raw)
}

// A Logout that cannot be stored disconnects, and the session is not left
// logging out.
func TestLogoutNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, rec, l := acceptorAt(t, func(c *session.Config) { c.Store = logoutless{memstore.New()} })
		p := dialPeer(t, l)
		p.write(fromInitiator(1), "A", "98", "0", "108", "30")
		p.expect("A")
		rec.wait(t, func() bool { return rec.logons == 1 })
		p.write(fromInitiator(1), "0") // too low
		ended(t, p)
		synctest.Wait()
		if got := s.State(); got == session.StateLoggingOut {
			t.Errorf("State = %v once disconnected", got)
		}
	})
}
