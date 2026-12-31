package session_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/fix/session/store"
	"github.com/sylr/fix2/fix/session/store/memstore"
	"github.com/sylr/fix2/transport"
	"github.com/sylr/fix2/transport/mem"
)

// expectNothing checks nothing is received, nor the connection closed, for d.
func (p *peer) expectNothing(d time.Duration) {
	p.t.Helper()
	select {
	case ev := <-p.frames:
		if ev.err != nil {
			p.t.Fatalf("connection ended: %v", ev.err)
		}
		p.t.Fatalf("got %s, want nothing", visible(ev.frame))
	case <-time.After(d):
	}
}

// defaultLogoutTimeout undoes the short LogoutTimeout of the tests' sessions.
func defaultLogoutTimeout(c *session.Config) { c.LogoutTimeout = 0 }

// The wait for the counterparty to disconnect, its Logout answered, ends
// LogoutTimeout after it is answered at most.
func TestLogoutAnswerWait(t *testing.T) {
	for _, tc := range []struct {
		name          string
		logoutTimeout time.Duration
		want          time.Duration
	}{
		{"default", 0, 10 * time.Second},
		{"shorter LogoutTimeout", 3 * time.Second, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, _, p := loggedOn(t, func(c *session.Config) { c.LogoutTimeout = tc.logoutTimeout })
				start := time.Now()
				p.send("5", 0)
				p.expect("5", "34", "2")
				ev := <-p.frames
				if ev.err == nil {
					t.Fatalf("got %s, want the connection closed", visible(ev.frame))
				}
				if d := time.Since(start); d != tc.want {
					t.Errorf("disconnected after %v, want %v", d, tc.want)
				}
			})
		})
	}
}

// Stop, while the counterparty has yet to disconnect, waits for it no longer
// than the session does, and reports no error.
func TestStopWhileAwaitingHangup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := loggedOn(t, defaultLogoutTimeout)
		p.send("5", 0)
		p.expect("5", "34", "2")
		time.Sleep(4 * time.Second)
		start := time.Now()
		if err := s.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
		if d := time.Since(start); d != 6*time.Second {
			t.Errorf("stopped after %v, want 6s", d)
		}
	})
}

// While the counterparty has yet to disconnect, a ResendRequest is served
// whatever its MsgSeqNum, and counted if it is the one expected; what else it
// sends is neither handled nor counted. A Logout is answered again only once
// after a ResendRequest, if valid and not received already.
func TestAfterLogoutAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &logBuffer{}
		s, rec, p := loggedOn(t, func(c *session.Config) {
			c.LogoutTimeout, c.Logger = 0, slog.New(slog.NewTextHandler(log, nil))
		})
		p.send("5", 2)
		p.expect("5", "34", "2")
		next := func(want uint64) {
			t.Helper()
			synctest.Wait()
			if got := s.NextTargetSeqNum(); got != want {
				t.Fatalf("NextTargetSeqNum = %d, want %d", got, want)
			}
		}
		next(3)
		p.send("D", 3, "11", "LATE")
		p.send("1", 4, "112", "PING")
		p.send("5", 5)
		p.expectNothing(time.Second)
		next(3)

		p.send("2", 6, "7", "1", "16", "0") // ahead of those ignored
		p.expect("4", "34", "1", "43", "Y", "123", "Y", "36", "3")
		p.expectNothing(time.Second) // no ResendRequest of ours
		next(3)
		p.send("5", 2, "43", "Y") // received already
		p.expectNothing(time.Second)
		p.send("5", 7)
		p.expect("5", "34", "3")
		p.send("5", 8)
		p.expectNothing(time.Second)
		next(3)

		p.send("2", 3, "7", "3", "16", "3") // the one expected
		p.expect("4", "34", "3", "43", "Y", "123", "Y", "36", "4")
		next(4)
		if strings.Contains(log.String(), "asking for the missing messages") {
			t.Error("logged a ResendRequest of ours, not sent")
		}
		if len(rec.apps) != 0 {
			t.Errorf("delivered %q", rec.apps)
		}
	})
}

// A replay asked for while waiting for the counterparty to disconnect is not
// cut short by that wait, but LogoutTimeout after its Logout's answer: the reason tells
// it, with the counterparty's.
func TestReplayAfterLogoutAnswerWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newWaitingRangeStore(1)
		st.wait.Store(true)
		_, rec, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, 20*time.Second })
		start := time.Now()
		p.send("5", 0, "58", "bye")
		p.expect("5", "34", "2")
		p.send("2", 0, "7", "1", "16", "0")
		p.expectNothing(19500 * time.Millisecond)
		ended(t, p)
		if d := time.Since(start); d != 20*time.Second {
			t.Errorf("disconnected after %v, want 20s", d)
		}
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		var le *session.LogoutError
		if !errors.As(rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || le.Err == nil || !strings.Contains(le.Err.Error(), "a resend asked for after our Logout") {
			t.Errorf("OnLogout got %v", rec.logouts[0])
		}
	})
}

// A resend renews the 10s the counterparty has to disconnect, from its last
// message sent, not from when the replay ends.
func TestResendRenewsHangupWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, defaultLogoutTimeout)
		p.send("5", 0)
		p.expect("5", "34", "2")
		time.Sleep(6 * time.Second)
		p.send("2", 0, "7", "1", "16", "0")
		p.expect("4", "34", "1")
		start := time.Now()
		p.expectNothing(9900 * time.Millisecond)
		ended(t, p)
		if d := time.Since(start); d != 10*time.Second {
			t.Errorf("disconnected after %v, want 10s", d)
		}
	})
}

// slowSends is a store whose Range, once it passed on every message, takes
// after more to return; each message takes every.
type slowSends struct {
	*memstore.Store
	every, after time.Duration
}

func (s slowSends) Range(ctx context.Context, gen, begin, end uint64, fn func(uint64, []byte, store.Hole) error) error {
	err := s.Store.Range(ctx, gen, begin, end, func(seq uint64, raw []byte, hole store.Hole) error {
		time.Sleep(s.every)
		return fn(seq, raw, hole)
	})
	time.Sleep(s.after)
	return err
}

// The 10s count from the last message written, the replay ending long after.
func TestHangupWaitCountsFromLastWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = slowSends{memstore.New(), 0, 4 * time.Second}, 0 })
		if _, err := s.Send(t.Context(), bigOrder()); err != nil {
			t.Fatal(err)
		}
		p.expect("D")
		p.send("5", 0)
		p.expect("5", "34", "3")
		p.send("2", 0, "7", "2", "16", "2")
		p.expect("D", "34", "2", "43", "Y") // a whole chunk, written before Range returns
		start := time.Now()
		p.expectNothing(9900 * time.Millisecond)
		ended(t, p)
		if d := time.Since(start); d != 10*time.Second {
			t.Errorf("disconnected after %v, want 10s", d)
		}
	})
}

// bigOrder returns an order a replay writes at once.
func bigOrder() *fix.Builder { return order("O").SetString(58, strings.Repeat("x", 70<<10)) }

// Chunks written every 500µs do not put off the end of a replay.
func TestReplayTrafficCutAtLogoutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := loggedOn(t, func(c *session.Config) {
			c.Store, c.LogoutTimeout = slowSends{memstore.New(), 500 * time.Microsecond, 0}, 5*time.Millisecond
		})
		for range 40 {
			if _, err := s.Send(t.Context(), bigOrder()); err != nil {
				t.Fatal(err)
			}
			p.expect("D")
		}
		start := time.Now()
		p.send("5", 0)
		p.send("2", 0, "7", "2", "16", "0")
		for ev := range p.frames {
			if ev.err != nil {
				break
			}
		}
		if d := time.Since(start); d > 7*time.Millisecond {
			t.Errorf("disconnected after %v, want 5ms", d)
		}
	})
}

// A resend asked for while the write of our answer goes on past LogoutTimeout
// is not started.
func TestReplayNotStartedPastLogoutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		_, _, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, time.Second })
		st.block.Store(true)
		p.send("5", 0)
		<-st.entered
		p.send("2", 0, "7", "1", "16", "0")
		time.Sleep(2 * time.Second)
		st.block.Store(false)
		close(st.release)
		p.expect("5", "34", "2")
		ended(t, p)
	})
}

// A new Logout is answered, but until LogoutTimeout after our first answer.
func TestLogoutsAnsweredWithinFirstTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, func(c *session.Config) { c.LogoutTimeout = 8 * time.Second })
		p.send("5", 0)
		p.expect("5", "34", "2")
		start := time.Now()
		time.Sleep(6 * time.Second)
		p.send("2", 0, "7", "2", "16", "0")
		p.expect("4", "34", "2", "36", "3")
		p.send("5", 0)
		p.expect("5", "34", "3")
		p.expectNothing(1900 * time.Millisecond)
		ended(t, p)
		if d := time.Since(start); d != 8*time.Second {
			t.Errorf("disconnected after %v, want 8s", d)
		}
	})
}

// A ResendRequest is not served, sent again with PossDupFlag. One for nothing
// sent yet is still one after which a new Logout is answered.
func TestResendRequestKindsAfterLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, defaultLogoutTimeout)
		p.send("5", 2)
		p.expect("5", "34", "2")
		p.send("2", 3, "7", "1", "16", "0", "43", "Y", "122", sendingTime())
		p.send("5", 4)
		p.expectNothing(time.Second)
		p.send("2", 5, "7", "3", "16", "0")
		p.expectNothing(time.Second)
		p.send("5", 6)
		p.expect("5", "34", "3")
	})
}

// A ResendRequest received already, served again with
// ServeResendRequestSeqTooLow, does not have another Logout answered.
func TestStaleResendRequestAfterLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, func(c *session.Config) { c.ServeResendRequestSeqTooLow, c.LogoutTimeout = true, 0 })
		p.send("2", 2, "7", "1", "16", "0")
		p.expect("4", "34", "1")
		p.send("5", 3)
		p.expect("5", "34", "2")
		p.send("2", 2, "7", "1", "16", "0")
		p.expect("4", "34", "1")
		p.send("5", 4)
		p.expectNothing(time.Second)
	})
}

// A ResendRequest repeated, too low, is not served, nor has another Logout
// answered.
func TestTooLowResendRequestAfterLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, defaultLogoutTimeout)
		p.send("0", 2)
		p.send("0", 3)
		p.send("2", 4, "7", "1", "16", "0")
		p.expect("4", "34", "1")
		p.send("5", 3) // late: answered, whatever its MsgSeqNum
		p.expect("5", "34", "2")
		p.send("2", 4, "7", "2", "16", "0")
		p.send("5", 5)
		p.expectNothing(time.Second)
	})
}

// Our answers, held back behind replays, both go out after them.
func TestQueuedReplayBeforeBothAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{})}
		s, p := replayGated(t, st, nil)
		if _, err := s.Send(t.Context(), order("B")); err != nil {
			t.Fatal(err)
		}
		p.send("2", 0, "7", "3", "16", "3")
		p.send("5", 0)
		p.send("2", 0, "7", "3", "16", "0")
		p.send("5", 0)
		synctest.Wait()
		close(st.release)
		got, _ := received(t, p)
		if want := []string{"D 2 Y", "D 3 ", "D 3 Y", "5 4 ", "5 5 "}; !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

// Ahead of a gap, neither does a ResendRequest repeated without PossDupFlag.
func TestRepeatedResendRequestAheadOfGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, defaultLogoutTimeout)
		p.send("5", 2)
		p.expect("5", "34", "2")
		p.send("0", 3) // ignored
		p.send("2", 4, "7", "2", "16", "0")
		p.expect("4", "34", "2")
		p.send("5", 5)
		p.expect("5", "34", "3")
		p.send("2", 4, "7", "2", "16", "0")
		p.expect("4", "34", "2")
		p.send("5", 6)
		p.expectNothing(time.Second)
	})
}

// A second answer waiting for the write of the first, or of an order before
// both, which went on past LogoutTimeout, is not sent. A replay not done for
// it is told.
func TestSecondAnswerNotSentPastLogoutTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		order, replay bool
	}{{"after the first", false, false}, {"with the first", true, false}, {"a replay behind", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
				log := &logBuffer{}
				s, rec, p := loggedOn(t, func(c *session.Config) {
					c.Store, c.LogoutTimeout, c.Logger = st, time.Second, slog.New(slog.NewTextHandler(log, nil))
				})
				st.block.Store(true)
				if tc.order {
					if _, err := s.Send(t.Context(), order("O1")); err != nil {
						t.Fatal(err)
					}
					<-st.entered
				}
				p.send("5", 0)
				if !tc.order {
					<-st.entered
				}
				p.send("2", 0, "7", "9", "16", "0") // nothing sent yet: no replay
				p.send("5", 0)
				if tc.replay {
					p.send("2", 0, "7", "1", "16", "1")
				}
				time.Sleep(2 * time.Second)
				st.block.Store(false)
				close(st.release)
				if tc.order {
					p.expect("D", "34", "2")
					p.expect("5", "34", "3")
				} else {
					p.expect("5", "34", "2")
				}
				ended(t, p)
				rec.wait(t, func() bool { return len(rec.logouts) == 1 })
				var le *session.LogoutError
				if !errors.As(rec.logouts[0], &le) || (le.Err != nil) != tc.replay {
					t.Errorf("OnLogout got %v, a replay cut: %t", rec.logouts[0], tc.replay)
				}
				if strings.Contains(log.String(), "counterparty still connected") == tc.replay {
					t.Errorf("a replay cut: %t, logged %s", tc.replay, log)
				}
			})
		})
	}
}

// timingOut is a connection whose writes time out once fail is set.
type timingOut struct {
	transport.Conn
	fail *atomic.Bool
}

func (c timingOut) Write(b []byte) (int, error) {
	if c.fail.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	return c.Conn.Write(b)
}

type timingOutDialer struct {
	transport.Dialer
	fail *atomic.Bool
}

func (d timingOutDialer) Dial(ctx context.Context) (transport.Conn, error) {
	c, err := d.Dialer.Dial(ctx)
	if err != nil {
		return nil, err
	}
	return timingOut{c, d.fail}, nil
}

// A resend timing out after our answer to the counterparty's Logout is told,
// with its Logout.
func TestWriteTimeoutResendingAfterLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		l := mem.Listen("acceptor")
		_, rec, p := logOn(t, timingOutDialer{l, &fail}, l, defaultLogoutTimeout)
		p.send("5", 0, "58", "bye")
		p.expect("5", "34", "2")
		fail.Store(true)
		p.send("2", 0, "7", "1", "16", "0")
		ended(t, p)
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		var le *session.LogoutError
		if !errors.As(rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || !errors.Is(le, os.ErrDeadlineExceeded) {
			t.Errorf("OnLogout got %v, want the Logout and the timeout", rec.logouts[0])
		}
	})
}

// A Logout sent before the ResendRequest, ignored then sent again, is not the
// new one: that is answered.
func TestOldLogoutAfterResendRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, defaultLogoutTimeout)
		p.send("5", 2)
		p.expect("5", "34", "2")
		p.send("5", 3)
		p.send("2", 4, "7", "2", "16", "0")
		p.expect("4", "34", "2")
		p.send("5", 3)
		p.expectNothing(time.Second)
		p.send("5", 5)
		p.expect("5", "34", "3")
	})
}

// The write of our first answer going on past LogoutTimeout is not cut short
// for a second answer, held back behind a resend: that is not started.
func TestFirstAnswerNotCutShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		_, _, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, time.Second })
		st.block.Store(true)
		p.send("5", 0)
		<-st.entered
		p.send("2", 0, "7", "1", "16", "0")
		p.send("5", 0)
		time.Sleep(2 * time.Second)
		st.block.Store(false)
		close(st.release)
		p.expect("5", "34", "2")
		ended(t, p)
	})
}

// What comes past LogoutTimeout, the write of our answer still going on, is
// not handled: neither side's sequence numbers move.
func TestNothingHandledPastLogoutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		s, _, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, time.Second })
		t.Cleanup(func() { close(st.release) })
		st.block.Store(true)
		p.send("5", 0)
		<-st.entered
		time.Sleep(2 * time.Second)
		p.send("2", 0, "7", "1", "16", "0")
		p.send("5", 0)
		synctest.Wait()
		if out, in := s.NextSenderSeqNum(), s.NextTargetSeqNum(); out != 3 || in != 3 {
			t.Errorf("next MsgSeqNums %d sent, %d received, want 3 and 3", out, in)
		}
	})
}

// Both our answers held back behind a replay waiting for an order's write:
// LogoutTimeout ends the connection, as with one.
func TestBothAnswersHeldCutAtLogoutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		s, rec, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, time.Second })
		t.Cleanup(func() { close(st.release) })
		st.block.Store(true)
		if _, err := s.Send(t.Context(), order("O1")); err != nil {
			t.Fatal(err)
		}
		<-st.entered
		start := time.Now()
		for range 2 {
			p.send("2", 0, "7", "1", "16", "0")
			p.send("5", 0)
		}
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		if d := time.Since(start); d != time.Second {
			t.Errorf("disconnected after %v, want 1s", d)
		}
	})
}

// divergedRange is a store whose Range fails once fail is set, as one that
// moved on without the session.
type divergedRange struct {
	*memstore.Store
	fail *atomic.Bool
}

func (d divergedRange) Range(ctx context.Context, gen, begin, end uint64, fn func(uint64, []byte, store.Hole) error) error {
	if d.fail.Load() {
		return store.ErrGenerationGone
	}
	return d.Store.Range(ctx, gen, begin, end, fn)
}

// A store that moved on, found out by a resend after our answer to the
// counterparty's Logout, is told with that Logout.
func TestStoreDivergedResendingAfterLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		_, rec, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = divergedRange{memstore.New(), &fail}, 0 })
		p.send("5", 0, "58", "bye")
		p.expect("5", "34", "2")
		fail.Store(true)
		p.send("2", 0, "7", "1", "16", "0")
		ended(t, p)
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		var le *session.LogoutError
		if !errors.As(rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || !errors.Is(le, store.ErrGenerationGone) {
			t.Errorf("OnLogout got %v, want the Logout and the store's error", rec.logouts[0])
		}
	})
}

// A Sync cancelled for taking longer than WriteTimeout is told as such.
func TestSyncTimeoutTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newSyncStore()
		s, rec, _ := loggedOn(t, func(c *session.Config) { c.Store = st })
		st.hang.Store(true)
		if _, err := s.Send(t.Context(), order("O1")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		st.hang.Store(false)
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		if err := rec.logouts[0]; !strings.Contains(err.Error(), "longer than WriteTimeout") {
			t.Errorf("OnLogout got %v, want the Sync's timeout", err)
		}
	})
}

// Our Logout answered, a replay waiting for its write is not started past
// LogoutTimeout, even before the timer tells so.
func TestReplayNotStartedOurLogoutAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		s, _, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, 500*time.Microsecond })
		st.block.Store(true)
		go s.Logout(context.Background(), "bye")
		<-st.entered
		p.send("2", 0, "7", "1", "16", "0")
		p.send("5", 0)
		time.Sleep(750 * time.Microsecond)
		st.block.Store(false)
		close(st.release)
		p.expect("5", "34", "2")
		ended(t, p)
	})
}

// slowObserver is an Observer slow to look at what is sent.
type slowObserver struct{}

func (slowObserver) OnOutbound(*session.Session, session.Frame) { time.Sleep(time.Second) }
func (slowObserver) OnInbound(*session.Session, session.Frame)  {}

// The 10s count from the write itself, not from when the session is done with
// it.
func TestHangupWaitDespiteSlowObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, p := loggedOn(t, func(c *session.Config) { c.Observer, c.LogoutTimeout = slowObserver{}, 0 })
		time.Sleep(2 * time.Second) // done with our Logon
		p.send("5", 0)
		p.expect("5", "34", "2")
		start := time.Now()
		p.expectNothing(9900 * time.Millisecond)
		ended(t, p)
		if d := time.Since(start); d != 10*time.Second {
			t.Errorf("disconnected after %v, want 10s", d)
		}
	})
}

// What is written just before LogonTimeout does not put it off.
func TestLogonTimeoutNotPutOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		st.block.Store(true)
		l := mem.Listen("acceptor")
		startInitiator(t, l, func(c *session.Config) { c.Store, c.LogonTimeout = st, 200*time.Millisecond })
		p := acceptPeer(t, l)
		<-st.entered
		start := time.Now()
		time.Sleep(199500 * time.Microsecond)
		st.block.Store(false)
		close(st.release)
		p.expect("A")
		ended(t, p)
		if d := time.Since(start); d != 200*time.Millisecond {
			t.Errorf("disconnected after %v, want 200ms", d)
		}
	})
}

// failingAppend is a store whose Append fails with err once fail is set.
type failingAppend struct {
	*memstore.Store
	fail *atomic.Bool
	err  error
}

func (f failingAppend) Append(ctx context.Context, gen, seq uint64, raw []byte) error {
	if f.fail.Load() {
		return f.err
	}
	return f.Store.Append(ctx, gen, seq, raw)
}

// A second answer that cannot be stored is told, with the counterparty's
// Logout, whether the session halts for it or not.
func TestSecondAnswerNotStored(t *testing.T) {
	for _, failure := range []error{errors.New("disk full"), store.ErrUnknownOutcome} {
		t.Run(failure.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var fail atomic.Bool
				_, rec, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = failingAppend{memstore.New(), &fail, failure}, 0 })
				p.send("5", 0, "58", "bye")
				p.expect("5", "34", "2")
				p.send("2", 0, "7", "1", "16", "0")
				p.expect("4", "34", "1")
				fail.Store(true)
				p.send("5", 0)
				ended(t, p)
				rec.wait(t, func() bool { return len(rec.logouts) == 1 })
				var le *session.LogoutError
				if !errors.As(rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || !errors.Is(le, failure) {
					t.Errorf("OnLogout got %v, want the Logout and %v", rec.logouts[0], failure)
				}
			})
		})
	}
}

// failingSync is a store whose Sync fails once fail is set.
type failingSync struct {
	*memstore.Store
	fail *atomic.Bool
	err  error
}

func (f failingSync) Sync(context.Context, uint64, uint64) error {
	if f.fail.Load() {
		return f.err
	}
	return nil
}

// A Sync failing for a resend after our answer to the counterparty's Logout
// is told, with its Logout.
func TestSyncFailureResendingAfterLogout(t *testing.T) {
	for _, failure := range []error{errors.New("disk gone"), store.ErrUnknownOutcome} {
		t.Run(failure.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var fail atomic.Bool
				_, rec, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = failingSync{memstore.New(), &fail, failure}, 0 })
				p.send("5", 0, "58", "bye")
				p.expect("5", "34", "2")
				fail.Store(true)
				p.send("2", 0, "7", "1", "16", "0")
				ended(t, p)
				rec.wait(t, func() bool { return len(rec.logouts) == 1 })
				var le *session.LogoutError
				if !errors.As(rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || !errors.Is(le, failure) {
					t.Errorf("OnLogout got %v, want the Logout and the Sync error", rec.logouts[0])
				}
			})
		})
	}
}

// A Logout received ahead of a gap and answered is not answered again, sent
// twice, a ResendRequest between, nor told to the handler again.
func TestDuplicateLogoutAheadOfGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spied := &adminSpy{}
		_, _, p := loggedOn(t, func(c *session.Config) {
			c.LogoutTimeout, c.TolerateLogoutBeforeGapRecovery = 0, true
			*spied = adminSpy{Handler: c.Handler}
			c.Handler = spied
		})
		p.send("5", 5)
		p.expect("5", "34", "2")
		p.send("2", 6, "7", "1", "16", "0")
		p.expect("4", "34", "1", "36", "3")
		p.send("5", 5)
		p.send("5", 7, "43", "Y", "122", sendingTime())
		p.expectNothing(time.Second)
		if got := spied.got(); slices.Contains(got, "5/7") || slices.Index(got, "5/5") != len(got)-2 {
			t.Errorf("FromAdmin got %q", got)
		}
		p.send("5", 7)
		p.expect("5", "34", "3")
	})
}

// malformed returns p's next message, a tag of it malformed.
func malformed(p *peer) []byte {
	p.seq++
	return resealed(bytes.Replace(from(session.FIX44, p.seq).build("0", "112", "X").Build(), []byte("112=X"), []byte("1x2=X"), 1))
}

// A resend of our first answer cut short once a second Logout was answered
// keeps neither from eviction.
func TestLogoutsAnsweredNotKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := newWaitingRangeStore(2)
		s, h, p := retained(t, session.Retention{Interval: time.Hour}, 0, func(c *session.Config) { c.Store, c.LogoutTimeout = st, 0 })
		st.wait.Store(true)
		p.send("5", 0)
		p.expect("5", "34", "2")
		p.send("2", 0, "7", "2", "16", "0")
		st.waitRange(t)
		p.send("5", 0)
		waitFor(t, func() bool { return s.NextSenderSeqNum() == 4 })
		p.conn.Close()
		h.wait(t, func() bool { return len(h.logouts) == 1 })
		if lo, hi := session.Unsent(s); lo != 0 {
			t.Errorf("kept %d to %d, want none", lo, hi)
		}
	})
}

// What the counterparty goes on sending, ResendRequests for nothing sent yet
// or messages ignored, does not put off the end of the wait.
func TestLogoutAnswerWaitUnderFlood(t *testing.T) {
	next := func(msgType string, fields ...string) func(*peer) []byte {
		return func(p *peer) []byte {
			p.seq++
			return from(session.FIX44, p.seq).build(msgType, fields...).Build()
		}
	}
	for _, tc := range []struct {
		name  string
		frame func(*peer) []byte
	}{
		{"ResendRequest", next("2", "7", "9", "16", "0")},
		{"Heartbeat", next("0")},
		{"malformed tag", malformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, _, p := loggedOn(t, func(c *session.Config) { c.LogoutTimeout = 300 * time.Millisecond })
				p.send("5", 0)
				p.expect("5", "34", "2")
				start := time.Now()
				for time.Since(start) < time.Second {
					if _, err := p.conn.Write(tc.frame(p)); err != nil {
						break // disconnected
					}
					time.Sleep(500 * time.Microsecond)
				}
				if d := time.Since(start); d < 300*time.Millisecond || d > 303*time.Millisecond {
					t.Errorf("disconnected after %v, want 300ms", d)
				}
				ended(t, p)
			})
		})
	}
}

// A ResendRequest received while a replay holds back our answer and an order
// never sent is served after the order went out as itself.
func TestQueuedReplayKeepsUnsentOrder(t *testing.T) {
	t.Run("alone", func(t *testing.T) { queuedReplayKeepsUnsentOrder(t, false) })
	t.Run("merged", func(t *testing.T) { queuedReplayKeepsUnsentOrder(t, true) })
}

func queuedReplayKeepsUnsentOrder(t *testing.T, merged bool) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{})}
		s, p := replayGated(t, st, nil)
		if _, err := s.Send(t.Context(), order("B")); err != nil {
			t.Fatal(err)
		}
		p.send("5", 0)
		p.send("2", 0, "7", "3", "16", "3")
		if merged {
			p.send("2", 0, "7", "3", "16", "0")
		}
		synctest.Wait()
		close(st.release)
		got, _ := received(t, p)
		if want := []string{"D 2 Y", "D 3 ", "D 3 Y", "5 4 "}; !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

// The counterparty's Logout, received once a stalled handler's Logout waits
// behind a replay, is not answered: that Logout stays the last message, and
// the session disconnects without waiting.
func TestStallLogoutThenPeerLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{})}
		h := &stuck{recorder: newRecorder(), release: make(chan struct{})}
		s, p := replayGated(t, st, func(c *session.Config) {
			c.LogoutTimeout = time.Minute
			c.Handler, c.DeliveryQueue, c.MaxDeliveryStall = h, 1, 20*time.Millisecond
		})
		for i := range 5 {
			p.send("D", 0, "11", strconv.Itoa(i))
		}
		waitFor(t, func() bool { return s.State() == session.StateStalled })
		close(h.release)
		p.send("5", 0)
		p.send("2", 0, "7", "2", "16", "0")
		synctest.Wait()
		close(st.release)
		p.expect("D", "34", "2", "43", "Y")
		p.expect("5", "34", "3")
		ended(t, p)
	})
}

// Our Logout being written, answered, and a resend asked for before the
// answer waiting: LogoutTimeout ends the connection, not the end of the write.
func TestAnsweredLogoutWritingReplayWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &syncGate{Store: memstore.New(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		s, _, p := loggedOn(t, func(c *session.Config) { c.Store, c.LogoutTimeout = st, time.Second })
		t.Cleanup(sync.OnceFunc(func() { close(st.release) }))
		st.block.Store(true)
		done := make(chan struct{})
		go func() { defer close(done); s.Logout(context.Background(), "bye") }()
		<-st.entered
		start := time.Now()
		p.send("2", 0, "7", "1", "16", "0")
		time.Sleep(500 * time.Millisecond)
		p.send("5", 0) // the second left counts from it
		<-done
		if d := time.Since(start); d != 1500*time.Millisecond {
			t.Errorf("disconnected after %v, want 1.5s", d)
		}
	})
}

// A Seal error while resending after our answer to the counterparty's Logout
// is told, with its Logout.
func TestSealFailureResendingAfterLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGCM(t, "7", "k")
		var fail atomic.Bool
		_, rec, p, _, _ := encryptedInitiator(t, g, func(c *session.Config) { c.Encrypter, c.LogoutTimeout = failLater{g, &fail}, 0 })
		p.writeRaw(sealedMsg(t, g, 2, "5", "58", "bye"))
		p.expect("5")
		fail.Store(true)
		p.writeRaw(sealedMsg(t, g, 3, "2", "7", "1", "16", "0"))
		ended(t, p)
		rec.wait(t, func() bool { return len(rec.logouts) == 1 })
		var le *session.LogoutError
		if !errors.As(rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || le.Err == nil || !strings.Contains(le.Err.Error(), "key gone") {
			t.Errorf("OnLogout got %v, want the Logout and the Seal error", rec.logouts[0])
		}
	})
}

// An answer to the counterparty's Logout that cannot be stored is not sent:
// the session is disconnected, and says so.
func TestLogoutAnswerNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, p := acceptorPeer(t, func(c *session.Config) { c.Store = logoutless{memstore.New()} })
		p.write(fromInitiator(1), "A", "98", "0", "108", "30")
		p.expect("A")
		p.write(fromInitiator(2), "5")
		ended(t, p)
		if got := s.State(); got != session.StateDisconnected {
			t.Errorf("State = %v, want disconnected", got)
		}
	})
}
