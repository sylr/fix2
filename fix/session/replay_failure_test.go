package session_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/fix/session/store"
	"github.com/sylr/fix2/fix/session/store/memstore"
	"github.com/sylr/fix2/transport/mem"
)

// gatedRange holds the first Range until released, and fails it if told to.
type gatedRange struct {
	*memstore.Store
	release chan struct{}
	fail    bool
	once    sync.Once
}

func (g *gatedRange) Range(ctx context.Context, gen, begin, end uint64, fn func(uint64, []byte, store.Hole) error) error {
	var err error
	g.once.Do(func() {
		select {
		case <-g.release:
		case <-ctx.Done():
		}
		if g.fail {
			err = errors.New("read failure")
		}
	})
	if err != nil {
		return err
	}
	return g.Store.Range(ctx, gen, begin, end, fn)
}

// replayGated logs an initiator on, sends order A, MsgSeqNum 2, and starts a
// replay of it, which waits for st.
func replayGated(t *testing.T, st *gatedRange, change func(*session.Config)) (*session.Session, *peer) {
	t.Helper()
	l := mem.Listen("acceptor")
	s, _ := startInitiator(t, l, func(c *session.Config) {
		c.Store = st
		if change != nil {
			change(c)
		}
	})
	p := acceptPeer(t, l)
	p.expect("A")
	p.send("A", 0, "98", "0", "108", "30")
	synctest.Wait()
	if _, err := s.Send(t.Context(), order("A")); err != nil {
		t.Fatal(err)
	}
	p.expect("D", "34", "2")
	p.send("2", 0, "7", "2", "16", "2")
	synctest.Wait()
	return s, p
}

// received returns what p got since, as "MsgType MsgSeqNum PossDupFlag",
// until nothing more comes or the connection ends, which it tells.
func received(t *testing.T, p *peer) (got []string, ended bool) {
	t.Helper()
	for {
		synctest.Wait()
		select {
		case ev := <-p.frames:
			if ev.err != nil {
				return got, true
			}
			m, err := fix.Parse(ev.frame)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, string(m.MsgType())+" "+string(m.Get(34))+" "+string(m.Get(43)))
		default:
			return got, false
		}
	}
}

// An order held back behind a replay which fails is sent once, by the replay
// asked for again, not a second time as an original.
func TestReplayFailureHeldOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{}), fail: true}
		s, p := replayGated(t, st, nil)
		if _, err := s.Send(t.Context(), order("B")); err != nil {
			t.Fatal(err)
		}
		close(st.release)
		if got, _ := received(t, p); !slices.Equal(got, []string{"5 4 "}) {
			t.Fatalf("after the failure, got %q, want our Logout", got)
		}
		p.send("2", 0, "7", "2", "16", "0")
		p.send("5", 0)
		got, ended := received(t, p)
		if want := []string{"D 2 Y", "D 3 Y", "4 4 Y"}; !slices.Equal(got, want) || !ended {
			t.Errorf("got %q, ended %t, want %q and the end", got, ended, want)
		}
	})
}

// Our Logout held back behind a replay which fails is not left there: the
// connection ends.
func TestReplayFailureHeldLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{}), fail: true}
		s, p := replayGated(t, st, nil)
		if _, err := s.Send(t.Context(), order("B")); err != nil {
			t.Fatal(err)
		}
		go s.Logout(context.Background(), "bye")
		synctest.Wait()
		close(st.release)
		if got, ended := received(t, p); len(got) != 0 || !ended {
			t.Errorf("got %q, ended %t, want nothing and the end", got, ended)
		}
	})
}

// A handler stalled while our Logout is held back behind a replay ends the
// connection with that Logout, not with another.
func TestStallWhileLogoutHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{})}
		h := &stuck{recorder: newRecorder(), release: make(chan struct{})}
		defer close(h.release)
		s, p := replayGated(t, st, func(c *session.Config) {
			c.Handler, c.DeliveryQueue, c.MaxDeliveryStall = h, 1, 20*time.Millisecond
		})
		go s.Logout(context.Background(), "bye")
		synctest.Wait()
		for i := range 5 {
			p.send("D", 0, "11", strconv.Itoa(i))
		}
		time.Sleep(50 * time.Millisecond)
		close(st.release)
		got, ended := received(t, p)
		if want := []string{"D 2 Y", "5 3 "}; !slices.Equal(got, want) || !ended {
			t.Errorf("got %q, ended %t, want %q and the end", got, ended, want)
		}
	})
}

// The counterparty's Logout answered behind a replay which fails, OnLogout
// tells its text and the failure.
func TestReplayFailureTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &gatedRange{Store: memstore.New(), release: make(chan struct{}), fail: true}
		h := &logoutReason{}
		_, p := replayGated(t, st, func(c *session.Config) { c.Handler = h })
		p.send("5", 0, "58", "good night")
		synctest.Wait()
		close(st.release)
		if got, ended := received(t, p); len(got) != 0 || !ended {
			t.Errorf("got %q, ended %t, want nothing and the end", got, ended)
		}
		var le *session.LogoutError
		if !errors.As(h.err, &le) || !le.ByCounterparty || le.Text != "good night" || le.Err == nil {
			t.Errorf("OnLogout got %#v, want the counterparty's Text and the failure", h.err)
		}
	})
}

type logoutReason struct {
	session.BaseHandler
	err error
}

func (h *logoutReason) OnLogout(_ context.Context, _ *session.Session, err error) { h.err = err }
