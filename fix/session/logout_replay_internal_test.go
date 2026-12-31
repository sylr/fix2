package session

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session/store"
	"github.com/sylr/fix2/fix/session/store/memstore"
	"github.com/sylr/fix2/transport/mem"
)

// rangeGate holds the first Range, and so the first replay, until released.
type rangeGate struct {
	*memstore.Store
	once             sync.Once
	entered, release chan struct{}
}

func (g *rangeGate) Range(ctx context.Context, gen, begin, end uint64, fn func(uint64, []byte, store.Hole) error) error {
	g.once.Do(func() {
		close(g.entered)
		select {
		case <-g.release:
		case <-ctx.Done():
		}
	})
	return g.Store.Range(ctx, gen, begin, end, fn)
}

// Our Logout, held back behind a replay, stays behind those queued too, asked
// for or not, and is written under its own MsgSeqNum, not gap-filled before:
// the counterparty may close once it has it.
func TestLogoutAfterQueuedReplays(t *testing.T) {
	replay := []string{"D 1 Y"}
	for _, tc := range []struct {
		name   string
		begin  int  // of the ResendRequest queued, sent after our Logout is held
		end    int  // its EndSeqNo
		before bool // the counterparty answers before the first replay ends
		peer   bool // the counterparty logs out, not us
		want   []string
	}{
		{"range before the Logout", 1, 1, true, false, slices.Concat(replay, replay, []string{"5 2 "})},
		{"range up to infinity", 1, 0, true, false, slices.Concat(replay, replay, []string{"5 2 "})},
		{"range up to infinity, answered after", 1, 0, false, false, slices.Concat(replay, replay, []string{"5 2 "})},
		{"range of the Logout alone", 2, 2, true, false, slices.Concat(replay, []string{"5 2 "})},
		{"counterparty's Logout", 1, 0, true, true, slices.Concat(replay, replay, []string{"5 2 "})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := &rangeGate{Store: memstore.New(), entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()
			s := fenceSession(t, func(c *Config) { c.Store, c.LogoutTimeout = gate, 5*time.Second })
			a, b := mem.Pipe()
			defer b.Close()
			c, err := s.attach(a, nil)
			if err != nil {
				t.Fatal(err)
			}
			go c.run()
			s.mu.Lock()
			s.phase = phaseEstablished
			s.mu.Unlock()

			seq := 0
			send := func(msgType string, set func(*fix.Builder)) {
				t.Helper()
				seq++
				m := fix.NewBuilder(FIX44, msgType).SetInt(34, seq).SetString(49, "B").SetString(56, "A").
					SetString(52, string(fix.AppendUTCTimestamp(nil, time.Now(), fix.Milliseconds)))
				if set != nil {
					set(m)
				}
				if _, err := b.Write(m.Build()); err != nil {
					t.Fatal(err)
				}
			}
			resend := func(begin, end int) {
				t.Helper()
				send("2", func(m *fix.Builder) { m.SetInt(7, begin).SetInt(16, end) })
			}
			wait := func(what string, ok func() bool) {
				t.Helper()
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
					s.mu.Lock()
					done := ok()
					s.mu.Unlock()
					if done {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal(what)
					}
				}
			}

			b.SetReadDeadline(time.Now().Add(10 * time.Second))
			framer := fix.NewFramer(b, fix.FramerOptions{})
			var got []string
			next := func() error {
				raw, err := framer.Next()
				if err != nil {
					return err
				}
				m, err := fix.Parse(bytes.Clone(raw))
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, string(m.MsgType())+" "+string(m.Get(34))+" "+string(m.Get(43)))
				return nil
			}

			sendWritten(t, s, "ORDER", "")
			if err := next(); err != nil {
				t.Fatal(err)
			}
			got = nil // the order itself
			resend(1, 1)
			select {
			case <-gate.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the first replay did not start")
			}
			if !tc.peer {
				s.mu.Lock()
				s.logoutLocked(c, "planned stop")
				s.mu.Unlock()
			}
			resend(tc.begin, tc.end)
			wait("the second replay was not queued", func() bool { return len(c.replayQueue) == 1 })
			if tc.before {
				send("5", nil)
				wait("the connection is not closing", func() bool { return c.closing })
			}
			release()
			for {
				err := next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("after %q: %v", got, err)
				}
				if !tc.before && got[len(got)-1][0] == '5' {
					send("5", nil)
				}
			}
			<-c.finished
			s.mu.Lock()
			answered := c.peerLoggedOut
			s.mu.Unlock()
			if !answered {
				t.Errorf("closed without the counterparty's Logout: %v", c.reason)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("written %q, want %q", got, tc.want)
			}
		})
	}
}

// Our Logout is no message to resend: a ResendRequest dropped, too many being
// queued, does not keep it from eviction, which nothing would ever undo.
func TestUnservedWithoutLogout(t *testing.T) {
	for _, tc := range []struct {
		logout, app, begin, end uint64
		lo, hi                  uint64
	}{
		{0, 4, 3, 5, 3, 5},
		{5, 4, 3, 5, 3, 4},
		{5, 4, 3, 4, 3, 4},
		{5, 4, 5, 5, 0, 0},
		{5, 4, 5, 7, 0, 0},
		{5, 6, 5, 7, 6, 6}, // a BusinessMessageReject after the Logout
		{5, 6, 3, 7, 3, 6},
		{5, 6, 6, 6, 6, 6},
		{5, 6, 5, 5, 0, 0},
	} {
		s := &Session{}
		c := &conn{logoutSeq: tc.logout, lastApp: tc.app}
		s.unservedLocked(c, tc.begin, tc.end)
		if s.ret.unsentLo != tc.lo || s.ret.unsentHi != tc.hi {
			t.Errorf("Logout %d, %d to %d unserved: kept %d to %d, want %d to %d",
				tc.logout, tc.begin, tc.end, s.ret.unsentLo, s.ret.unsentHi, tc.lo, tc.hi)
		}
	}
}

// Having answered several Logouts, none of ours is kept from eviction.
func TestUnservedBetweenLogouts(t *testing.T) {
	s := &Session{}
	s.unservedLocked(&conn{firstLogout: 5, logoutSeq: 6, lastApp: 4}, 5, 6)
	if s.ret.unsentLo != 0 {
		t.Errorf("kept %d to %d, want none", s.ret.unsentLo, s.ret.unsentHi)
	}
}

// A replay cut short keeps from eviction what it was to resend and what was
// held back, not our Logout, written since: resent, nothing is left kept.
func TestUnsentWithoutLogout(t *testing.T) {
	s := fenceSession(t, func(c *Config) { c.Retention = Retention{Interval: time.Hour} })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.NextSender = 5
	c := &conn{logoutSeq: 4, lastApp: 3, replay: &replayJob{begin: 2, end: 2, asked: 4},
		heldFrames: []pendingFrame{{seq: 3}}}
	s.unsentLocked(c)
	if s.ret.unsentLo != 2 || s.ret.unsentHi != 3 {
		t.Errorf("kept %d to %d, want 2 to 3", s.ret.unsentLo, s.ret.unsentHi)
	}
	s.ret.deliveredLocked(2, 3)
	if s.ret.unsentLo != 0 {
		t.Errorf("resent, %d to %d still kept", s.ret.unsentLo, s.ret.unsentHi)
	}
}

// A probe wanted while a replay runs is sent once it ends: nothing else may
// wake the Wait which wanted it.
func TestProbeAfterReplay(t *testing.T) {
	s := fenceSession(t, nil)
	a, b := mem.Pipe()
	defer b.Close()
	tc := newHeldConn(a)
	close(tc.release)
	c, err := s.attach(tc, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.phase = phaseEstablished
	s.mu.Unlock()
	sendWritten(t, s, "ORDER", "")
	s.mu.Lock()
	s.startReplayLocked(c, 1, 1, false)
	s.probeLocked(c)
	early := s.receipts.pending
	s.mu.Unlock()
	if early != "" {
		t.Error("probe queued amid the replay")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if w := tc.written(); len(w) > 0 && bytes.Contains(w[len(w)-1], []byte("\x0135=1\x01")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no probe after the replay")
		}
	}
}
