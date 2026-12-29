package session_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/fix/tests/dicts/fix44"
	"github.com/sylr/fix2/transport/mem"
)

// The FIX session-level test cases, "FIX Session-level Test Cases and
// Expected Behaviors" of FIXT 1.1 (see docs/conformance.md for the edition),
// run against a session without tolerations, by both roles where the cases
// are for all systems. Subtests are named after the cases, 2f for condition f
// of case 2.
//
// Where fix2 does not do what a case expects, the test calls gap, which
// fails once it does.

// official is a scripted counterparty of a session logged on, of either role,
// both sides at MsgSeqNum 2.
type official struct {
	*peer
	t        *testing.T
	s        *session.Session
	rec      *recorder
	us, them string // the session's CompID and the peer's
}

// eachRole runs f for an initiator, then an acceptor, logged on with the FIX
// 4.4 dictionary and nothing tolerated.
func eachRole(t *testing.T, name string, change func(*session.Config), f func(*official)) {
	t.Helper()
	strict := func(c *session.Config) {
		c.Dictionaries.Session = fix44.Dictionary()
		if change != nil {
			change(c)
		}
	}
	t.Run(name+"/initiator", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, rec, p := loggedOn(t, strict)
			f(&official{p, t, s, rec, "INI", "ACC"})
		})
	})
	t.Run(name+"/acceptor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, rec, p := acceptorPeer(t, strict)
			p.write(fromInitiator(1), "A", "98", "0", "108", "30")
			p.expect("A", "34", "1", "98", "0", "108", "30")
			rec.wait(t, func() bool { return rec.logons == 1 })
			f(&official{p, t, s, rec, "ACC", "INI"})
		})
	})
}

// header returns the header of the peer's message seq.
func (o *official) header(seq int) hdr {
	return hdr{begin: session.FIX44, sender: o.them, target: o.us, seq: seq, sent: time.Now()}
}

// put writes the peer's message seq.
func (o *official) put(seq int, msgType string, fields ...string) {
	o.t.Helper()
	o.write(o.header(seq), msgType, fields...)
}

// order returns the fields of a valid order.
func (o *official) order(id string) []string {
	return []string{"11", id, "55", "X", "54", "1", "60", sendingTime(), "38", "1", "40", "1"}
}

// frame returns the peer's order seq, valid.
func (o *official) frame(seq int) []byte {
	return o.header(seq).build("D", o.order("O"+strconv.Itoa(seq))...).Build()
}

// delivered waits for the handler to have got the orders ids, no other.
func (o *official) delivered(ids ...string) {
	o.t.Helper()
	o.rec.wait(o.t, func() bool { return len(o.rec.apps) >= len(ids) })
	synctest.Wait()
	o.rec.mu.Lock()
	defer o.rec.mu.Unlock()
	if !slices.Equal(o.rec.apps, ids) {
		o.t.Errorf("delivered %q, want %q", o.rec.apps, ids)
	}
}

// expects checks the session is logged on and expects MsgSeqNum seq next:
// the peer's TestRequest seq is answered, by what the session sends next.
func (o *official) expects(seq int) {
	o.t.Helper()
	synctest.Wait()
	o.next(seq)
	id := "SEQ" + strconv.Itoa(seq)
	o.put(seq, "1", "112", id)
	o.expect("0", "8", session.FIX44, "112", id)
	o.next(seq + 1)
	if o.s.State() != session.StateLoggedOn {
		o.t.Errorf("State = %v, want logged on", o.s.State())
	}
}

// next checks the MsgSeqNum the session expects.
func (o *official) next(seq int) {
	o.t.Helper()
	if got := o.s.NextTargetSeqNum(); got != uint64(seq) {
		o.t.Errorf("NextTargetSeqNum = %d, want %d", got, seq)
	}
}

// resealed returns frame with its CheckSum made right.
func resealed(frame []byte) []byte {
	i := bytes.LastIndex(frame, []byte("\x0110=")) + 1
	return fmt.Appendf(frame[:i:i], "10=%03d\x01", fix.CheckSum(frame[:i]))
}

// garbled checks frame is ignored and counted garbled, MsgSeqNum 2 still
// expected.
func (o *official) garbled(frame []byte) {
	o.t.Helper()
	o.writeRaw(frame)
	o.expects(2)
	o.delivered()
	if got := o.s.Stats().Garbled.Load(); got == 0 {
		o.t.Error("not counted as garbled")
	}
}

// swallowed checks frame, order 2 damaged, is ignored with the message after it, which it runs
// into: how to find the next message is the implementation's choice (see
// docs/conformance.md), but the messages lost are asked for.
func (o *official) swallowed(frame []byte) {
	o.t.Helper()
	sent, o2, o3 := sendingTime(), o.order("O2"), o.order("O3") // as in the frames
	o.writeRaw(frame)
	o.writeRaw(o.frame(3))
	o.writeRaw(o.frame(4))
	o.expect("2", "34", "2", "7", "2", "16", "0")
	o.delivered()
	o.next(2)
	if got := o.s.Stats().Garbled.Load(); got == 0 {
		o.t.Error("not counted as garbled")
	}
	dup := []string{"43", "Y", "122", sent}
	o.put(2, "D", append(slices.Clone(dup), o2...)...)
	o.put(3, "D", append(slices.Clone(dup), o3...)...)
	o.delivered("O2", "O3", "O4")
	o.expects(5)
}

// ended checks the connection ends, within a second, with nothing more
// written, whole or not.
func ended(t *testing.T, p *peer) {
	t.Helper()
	select {
	case ev := <-p.frames:
		if ev.err == nil {
			t.Fatalf("got %s, want the connection closed", visible(ev.frame))
		}
		if !errors.Is(ev.err, io.EOF) {
			t.Fatalf("connection ended with %v, want io.EOF", ev.err)
		}
	case <-time.After(time.Second):
		t.Fatal("connection still open")
	}
}

// loggedOut checks the session, having sent its Logout, disconnects without
// an answer, sending nothing more, and tells its handler.
func (o *official) loggedOut() {
	o.t.Helper()
	ended(o.t, o.peer)
	o.rec.wait(o.t, func() bool { return len(o.rec.logouts) == 1 })
	var le *session.LogoutError
	if !errors.As(o.rec.logouts[0], &le) || le.ByCounterparty {
		o.t.Errorf("OnLogout got %v, want a LogoutError of ours", o.rec.logouts[0])
	}
}

// refusal reads what is sent before the connection ends, within a second,
// p's Logon or its answer, MsgSeqNum 1, refused: at most a Reject telling
// why, then a Logout. It returns whether there was a Logout, and its Text.
func refusal(t *testing.T, p *peer) (logout bool, text string) {
	t.Helper()
	rejected := false
	timeout := time.After(time.Second) // well before LogonTimeout
	for {
		select {
		case ev := <-p.frames:
			if errors.Is(ev.err, io.EOF) {
				return logout, text
			}
			if ev.err != nil {
				t.Fatal(ev.err)
			}
			m, err := fix.Parse(ev.frame)
			switch {
			case err != nil:
				t.Fatal(err)
			case string(m.MsgType()) == "3" && string(m.Get(45)) == "1" && len(m.Get(58)) > 0 && !rejected && !logout:
				rejected = true
			case string(m.MsgType()) == "5" && !logout:
				logout, text = true, string(m.Get(58))
			default:
				t.Fatalf("got %s", visible(ev.frame))
			}
		case <-timeout:
			t.Fatal("connection still open")
		}
	}
}

// gap reports a case fix2 does not conform to, or that it now does.
func gap(t *testing.T, conforms bool, what string) {
	t.Helper()
	if conforms {
		t.Errorf("no longer a gap, make the test require it: %s", what)
		return
	}
	t.Logf("known gap: %s", what)
}

// Case 1B, the initiator's logon.
func TestOfficialCase1B(t *testing.T) {
	// connected runs f on the connection of an initiator awaiting the
	// answer to its Logon: a and b.
	connected := func(name string, f func(*testing.T, *session.Session, *recorder, *peer)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := mem.Listen("acceptor")
				s, rec := startInitiator(t, l, func(c *session.Config) { c.Dictionaries.Session = fix44.Dictionary() })
				p := acceptPeer(t, l)
				p.expect("A", "34", "1", "49", "INI", "56", "ACC", "98", "0", "108", "30")
				f(t, s, rec, p)
			})
		})
	}
	connected("c", func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
		p.write(from(session.FIX44, 1), "A", "98", "0", "108", "30")
		rec.wait(t, func() bool { return rec.logons == 1 })
		p.write(from(session.FIX44, 2), "1", "112", "NEXT")
		p.expect("0", "34", "2", "112", "NEXT")
	})
	connected("c, MsgSeqNum too high", func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
		p.write(from(session.FIX44, 5), "A", "98", "0", "108", "30")
		p.expect("2", "34", "2", "7", "1", "16", "0")
		rec.wait(t, func() bool { return rec.logons == 1 })
		if got := s.NextTargetSeqNum(); got != 1 {
			t.Errorf("NextTargetSeqNum = %d, want 1", got)
		}
		p.write(from(session.FIX44, 1), "4", "43", "Y", "122", origSendingTime(), "123", "Y", "36", "5")
		p.write(from(session.FIX44, 6), "1", "112", "NEXT") // the Logon, 5, counted
		p.expect("0", "112", "NEXT")
	})
	for name, h := range map[string]func() []byte{
		"d, HeartBtInt missing": func() []byte { return from(session.FIX44, 1).build("A", "98", "0").Build() },
		"d, wrong CompID": func() []byte {
			return hdr{session.FIX44, "OTHER", "INI", 1, time.Now()}.build("A", "98", "0", "108", "30").Build()
		},
		"e": func() []byte { return from(session.FIX44, 1).build("0").Build() },
	} {
		connected(name, func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
			p.writeRaw(h())
			// The case has the initiator send a Logout with a Text before
			// it disconnects, the acceptor not being an unknown peer.
			logout, text := refusal(t, p)
			gap(t, logout, "a Logout before disconnecting")
			if logout && text == "" {
				t.Error("Logout without a Text")
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if rec.logons != 0 {
				t.Error("logged on")
			}
		})
	}
}

// unauthenticated is a handler refusing every Logon.
type unauthenticated struct{ *recorder }

func (unauthenticated) Authenticate(context.Context, *session.LogonRequest) error {
	return errors.New("unknown address")
}

// acceptorAt runs an acceptor as acceptorPeer does, and returns where.
func acceptorAt(t *testing.T, change func(*session.Config)) (*session.Session, *recorder, *mem.Listener) {
	t.Helper()
	l := mem.Listen("acceptor")
	a := session.NewAcceptor(session.AcceptorOptions{})
	rec := newRecorder()
	cfg := session.Config{ID: session.SessionID{BeginString: session.FIX44, SenderCompID: "ACC", TargetCompID: "INI"}, Handler: rec}
	change(&cfg)
	s, err := a.Add(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.Listen(l)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return s, rec, l
}

func refusedLogon(t *testing.T, rec *recorder) {
	t.Helper()
	synctest.Wait()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.logons != 0 {
		t.Error("logged on")
	}
}

// Case 1S, the acceptor's logon. A refused Logon is not answered: FIX Session
// Layer §4.3.1 prevails for d, whose Logout the case makes mandatory (see
// docs/conformance.md), but for a HeartBtInt out of range, §4.3.5.2.
func TestOfficialCase1S(t *testing.T) {
	strict := func(c *session.Config) { c.Dictionaries.Session = fix44.Dictionary() }
	logon := []string{"98", "0", "108", "30"}
	accept := func(name string, f func(*testing.T, *session.Session, *recorder, *peer)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, rec, p := acceptorPeer(t, strict)
				f(t, s, rec, p)
			})
		})
	}
	accept("a", func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
		p.write(fromInitiator(1), "A", logon...)
		p.expect("A", "34", "1", "49", "ACC", "56", "INI", "98", "0", "108", "30")
		p.write(fromInitiator(2), "1", "112", "NEXT")
		p.expect("0", "34", "2", "112", "NEXT")
	})
	accept("a, MsgSeqNum too high", func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
		p.write(fromInitiator(5), "A", logon...)
		p.expect("A", "34", "1")
		p.expect("2", "34", "2", "7", "1", "16", "0")
		if got := s.NextTargetSeqNum(); got != 1 {
			t.Errorf("NextTargetSeqNum = %d, want 1", got)
		}
		p.write(fromInitiator(1), "4", "43", "Y", "122", origSendingTime(), "123", "Y", "36", "5")
		p.write(fromInitiator(6), "1", "112", "NEXT") // the Logon, 5, counted
		p.expect("0", "112", "NEXT")
	})
	// The second is 16s in nanoseconds, were it to overflow, and the last
	// ones more than an int holds, or its most.
	for _, hb := range []string{"301", "18446744090", "9223372036854775807", "9223372036854775808", "99999999999999999999999"} {
		accept("d, HeartBtInt out of range, "+hb, func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
			p.write(fromInitiator(1), "A", "98", "0", "108", hb)
			p.expect("5", "34", "1", "58", "Invalid HeartBtInt(108), expected value between 1 and 300 seconds")
			ended(t, p)
			refusedLogon(t, rec)
			if s.NextSenderSeqNum() != 2 || s.NextTargetSeqNum() != 1 {
				t.Errorf("next MsgSeqNums %d and %d, want 2 and 1", s.NextSenderSeqNum(), s.NextTargetSeqNum())
			}
		})
	}
	accept("d, HeartBtInt out of range and a field of another message", func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
		p.write(fromInitiator(1), "A", "98", "0", "108", "301", "55", "X")
		ended(t, p) // invalid otherwise too: no Logout
		refusedLogon(t, rec)
	})
	t.Run("d, HeartBtInt out of range, then within", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, rec, l := acceptorAt(t, strict)
			p := dialPeer(t, l)
			p.write(fromInitiator(1), "A", "98", "0", "108", "301")
			p.expect("5", "34", "1")
			ended(t, p)
			p = dialPeer(t, l)
			p.write(fromInitiator(2), "A", logon...)
			p.expect("A", "34", "2")
			p.expect("2", "34", "3", "7", "1", "16", "0") // the Logon refused is not counted
			rec.wait(t, func() bool { return rec.logons == 1 })
		})
	})
	t.Run("c, refused by the handler", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, rec, p := acceptorPeer(t, func(c *session.Config) {
				strict(c)
				c.Handler = unauthenticated{c.Handler.(*recorder)}
			})
			p.write(fromInitiator(1), "A", logon...)
			ended(t, p)
			refusedLogon(t, rec)
		})
	})
	t.Run("not a Logon, logged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, l, log := runAcceptor(t, session.AcceptorOptions{})
			p := dialPeer(t, l)
			p.write(fromInitiator(1), "0")
			ended(t, p)
			log.wait(t, "first message is not a Logon")
		})
	})
	t.Run("b", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, rec, l := acceptorAt(t, strict)
			p := dialPeer(t, l)
			p.write(fromInitiator(1), "A", logon...)
			p.expect("A", "34", "1")
			rec.wait(t, func() bool { return rec.logons == 1 })
			second := dialPeer(t, l)
			second.write(fromInitiator(1), "A", logon...)
			ended(t, second)
			// The first is undisturbed, no MsgSeqNum consumed.
			p.write(fromInitiator(2), "1", "112", "NEXT")
			p.expect("0", "34", "2", "112", "NEXT")
			synctest.Wait()
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if rec.logons != 1 || len(rec.logouts) != 0 {
				t.Errorf("%d logons, %d logouts, want 1 and 0", rec.logons, len(rec.logouts))
			}
		})
	})
	for name, h := range map[string]func() []byte{
		"c, SenderCompID": func() []byte {
			return hdr{session.FIX44, "OTHER", "ACC", 1, time.Now()}.build("A", logon...).Build()
		},
		"c, TargetCompID": func() []byte {
			return hdr{session.FIX44, "INI", "OTHER", 1, time.Now()}.build("A", logon...).Build()
		},
		"d, HeartBtInt missing": func() []byte { return fromInitiator(1).build("A", "98", "0").Build() },
		"d, SendingTime": func() []byte {
			return hdr{session.FIX44, "INI", "ACC", 1, time.Now().Add(-time.Hour)}.build("A", logon...).Build()
		},
		"not a Logon": func() []byte { return fromInitiator(1).build("0").Build() },
	} {
		accept(name, func(t *testing.T, s *session.Session, rec *recorder, p *peer) {
			p.writeRaw(h())
			ended(t, p)
			refusedLogon(t, rec)
			if s.NextSenderSeqNum() != 1 || s.NextTargetSeqNum() != 1 {
				t.Errorf("next MsgSeqNums %d and %d, want 1 and 1", s.NextSenderSeqNum(), s.NextTargetSeqNum())
			}
		})
	}
}

// Case 2, the standard header.
func TestOfficialCase2(t *testing.T) {
	// a, h, j, l, n, p and s: the message as expected.
	eachRole(t, "a", nil, func(o *official) {
		o.writeRaw(o.frame(2))
		o.delivered("O2")
		o.expects(3)
	})
	eachRole(t, "b", nil, func(o *official) {
		o.writeRaw(o.frame(5))
		o.expect("2", "34", "2", "7", "2", "16", "0")
		o.next(2)
		o.delivered()
	})
	eachRole(t, "c", nil, func(o *official) {
		o.writeRaw(o.frame(1))
		o.expect("5", "58", "MsgSeqNum too low, expecting 2 but received 1")
		o.next(2)
		o.loggedOut()
		o.delivered()
	})
	eachRole(t, "d", nil, func(o *official) {
		o.garbled(bytes.Replace(o.frame(2), []byte("\x0155=X"), []byte("\x0155?X"), 1))
	})
	for name, sentAgain := range map[string]time.Duration{"e, received": time.Second, "e, received, equal times": 0} {
		eachRole(t, name, nil, func(o *official) {
			again := append([]string{"43", "Y", "122", sendingTime()}, o.order("O2")...)
			o.writeRaw(o.frame(2))
			o.delivered("O2")
			time.Sleep(sentAgain)
			o.put(2, "D", again...)
			o.expects(3)
			o.delivered("O2")
		})
	}
	// The session was told by hand to expect 8, 2 to 7 never received: the
	// case has a message below the one expected processed then.
	eachRole(t, "e, not received, too low", nil, func(o *official) {
		if err := o.s.SetNextTargetSeqNum(8); err != nil {
			o.t.Fatal(err)
		}
		o.put(5, "D", append([]string{"43", "Y", "122", origSendingTime()}, o.order("O5")...)...)
		o.expects(8)
		synctest.Wait()
		o.rec.mu.Lock()
		defer o.rec.mu.Unlock()
		if len(o.rec.apps) > 1 {
			o.t.Errorf("delivered %q", o.rec.apps)
		}
		gap(o.t, len(o.rec.apps) == 1, "a PossDup below the MsgSeqNum expected processed if never received: ignored")
	})
	eachRole(t, "e, not received", nil, func(o *official) {
		o.writeRaw(o.frame(3))
		o.expect("2", "7", "2", "16", "0")
		o.put(2, "D", append([]string{"43", "Y", "122", origSendingTime()}, o.order("O2")...)...)
		o.delivered("O2", "O3")
		o.expects(4)
	})
	eachRole(t, "f", nil, func(o *official) {
		sent := sendingTime()
		later := string(fix.AppendUTCTimestamp(nil, time.Now().Add(time.Minute), fix.Milliseconds))
		o.put(2, "D", append([]string{"43", "Y", "122", later}, o.order("O2")...)...)
		if text := string(o.expect("3", "45", "2", "372", "D", "373", "10").Get(58)); !strings.Contains(text, sent) || !strings.Contains(text, later) {
			o.t.Errorf("Reject Text %q, want %s and %s in it", text, sent, later)
		}
		text := string(o.expect("5").Get(58))
		gap(o.t, strings.Contains(text, sent), "a Text telling why on the Logout, which the Reject before it has")
		o.next(3)
		o.loggedOut()
		o.delivered()
	})
	eachRole(t, "g", nil, func(o *official) {
		o.put(2, "D", append([]string{"43", "Y"}, o.order("O2")...)...)
		o.expect("3", "45", "2", "371", "122", "372", "D", "373", "1")
		o.expects(3)
		o.delivered()
	})
	eachRole(t, "i", nil, func(o *official) {
		h := o.header(2)
		h.begin = session.FIX42
		o.write(h, "D", o.order("O2")...)
		m := o.expect("5")
		if text := string(m.Get(58)); !strings.Contains(text, "received \"FIX.4.2\"") {
			o.t.Errorf("Logout Text %q", text)
		}
		o.next(2)
		o.loggedOut()
		o.delivered()
	})
	for name, wrong := range map[string]func(*hdr){
		"k, SenderCompID": func(h *hdr) { h.sender = "OTHER" },
		"k, TargetCompID": func(h *hdr) { h.target = "OTHER" },
	} {
		eachRole(t, name, nil, func(o *official) { o.rejectedHeader(wrong, "9", "OTHER") })
	}
	eachRole(t, "m, too small", nil, func(o *official) { o.garbled(resealed(withBodyLength(o.frame(2), -1))) })
	eachRole(t, "m, too large", nil, func(o *official) { o.swallowed(resealed(withBodyLength(o.frame(2), 1))) })
	for name, skew := range map[string]time.Duration{"n, behind": -119 * time.Second, "n, ahead": 119 * time.Second} {
		eachRole(t, name, nil, func(o *official) {
			h := o.header(2)
			h.sent = h.sent.Add(skew)
			o.write(h, "D", o.order("O2")...)
			o.delivered("O2")
			o.expects(3)
		})
	}
	for name, skew := range map[string]time.Duration{"o, behind": -121 * time.Second, "o, ahead": 121 * time.Second} {
		eachRole(t, name, nil, func(o *official) {
			sent := time.Now().Add(skew)
			o.rejectedHeader(func(h *hdr) { h.sent = sent }, "10", string(fix.AppendUTCTimestamp(nil, sent, fix.Milliseconds)))
		})
	}
	// A UTCTimestamp cannot say it is not UTC: one of another zone is
	// inaccurate, as above, or, with an offset, malformed.
	eachRole(t, "o, with an offset", nil, func(o *official) {
		o.writeRaw(rawFrame("35=0|49="+o.them+"|56="+o.us+"|34=2|52="+sendingTime()+"+02:00|", ""))
		o.expect("3", "45", "2", "371", "52", "372", "0", "373", "6")
		o.expects(3)
	})
	eachRole(t, "q", nil, func(o *official) {
		o.put(2, "ZZZ", "11", "O2")
		o.expect("3", "45", "2", "372", "ZZZ", "373", "11")
		o.expects(3)
		o.delivered()
	})
	eachRole(t, "r", func(c *session.Config) { c.Handler = unsupported{c.Handler.(*recorder)} }, func(o *official) {
		o.writeRaw(o.frame(2))
		o.expect("j", "45", "2", "372", "D", "380", "3")
		o.expects(3)
	})
	eachRole(t, "r, not in the dictionary's messages", nil, func(o *official) {
		o.put(2, "F", "11", "O2") // OrderCancelRequest, which the test dictionary leaves out
		o.expect("j", "45", "2", "372", "F", "380", "3")
		o.expects(3)
		o.delivered()
	})
	for name, order := range map[string]string{
		"t, MsgType fourth":    "8=FIX.4.4|9=%d|49=%s|35=0|56=%s|34=2|52=%s|",
		"t, BodyLength third":  "8=FIX.4.4|35=0|9=%d|49=%s|56=%s|34=2|52=%s|",
		"t, BeginString third": "9=%d|35=0|8=FIX.4.4|49=%s|56=%s|34=2|52=%s|",
	} {
		eachRole(t, name, nil, func(o *official) {
			at := sendingTime()
			n := len("35=0|49=|56=|34=2|52=|") + len(o.them+o.us+at)
			o.garbled(resealed([]byte(strings.ReplaceAll(fmt.Sprintf(order, n, o.them, o.us, at)+"10=000|", "|", "\x01"))))
		})
	}
}

// rejectedHeader checks the peer's order 2, its header made wrong, is
// rejected for reason, with a Text telling what, and counted, and logs out.
func (o *official) rejectedHeader(wrong func(*hdr), reason, what string) {
	o.t.Helper()
	h := o.header(2)
	wrong(&h)
	o.write(h, "D", o.order("O2")...)
	if text := string(o.expect("3", "34", "2", "45", "2", "372", "D", "373", reason).Get(58)); !strings.Contains(text, what) {
		o.t.Errorf("Reject Text %q, want %q in it", text, what)
	}
	m := o.expect("5", "34", "3")
	gap(o.t, strings.Contains(string(m.Get(58)), what), "a Text telling why on the Logout, which the Reject before it has")
	o.next(3)
	o.loggedOut()
	o.delivered()
}

// Case 3, the standard trailer. A valid one, a and d, is every other case's.
func TestOfficialCase3(t *testing.T) {
	checkSum := func(frame []byte) (int, string) {
		i := bytes.LastIndex(frame, []byte("\x0110=")) + 1
		return i, string(frame[i+3 : len(frame)-1])
	}
	for name, damage := range map[string]func([]byte) []byte{
		"b": func(f []byte) []byte {
			i, sum := checkSum(f)
			n, _ := strconv.Atoi(sum)
			next := strconv.Itoa(1000 + (n+1)%256)[1:]
			return append(f[:i:i], "10="+next+"\x01"...)
		},
		"c": func([]byte) []byte { return rawFrame("no field|", "") },
		"e, four digits": func(f []byte) []byte {
			i, sum := checkSum(f)
			return append(f[:i:i], "10=0"+sum+"\x01"...)
		},
	} {
		eachRole(t, name, nil, func(o *official) { o.garbled(damage(o.frame(2))) })
	}
	eachRole(t, "e, two digits", nil, func(o *official) {
		// A CheckSum below 100, its value right without its leading 0.
		for i := range 1000 {
			f := o.header(2).build("D", o.order("O"+strconv.Itoa(i))...).Build()
			if at, sum := checkSum(f); sum[0] == '0' {
				o.garbled(append(f[:at:at], "10="+sum[1:]+"\x01"...))
				return
			}
		}
		o.t.Fatal("no CheckSum below 100")
	})
	eachRole(t, "e, before the last field", nil, func(o *official) {
		// BodyLength counts up to the last field, CheckSum within it.
		at := sendingTime()
		f := rawFrame("35=D|49="+o.them+"|56="+o.us+"|34=2|52="+at+"|11=O2|55=X|54=1|60="+at+"|38=1|10=000|40=1|", "")
		i, _ := checkSum(f)
		o.swallowed(f[:i])
	})
	eachRole(t, "e, not delimited", nil, func(o *official) {
		f := o.frame(2)
		o.swallowed(f[:len(f)-1])
	})
	eachRole(t, "e, bytes after it", nil, func(o *official) {
		// CheckSum ends the message, FIX TagValue §4.3.4: what follows is
		// garbage before the next one, not part of it.
		o.writeRaw(append(o.frame(2), "58=after\x01"...))
		o.delivered("O2")
		o.expects(3)
		if got := o.s.Stats().Garbled.Load(); got == 0 {
			o.t.Error("the bytes after CheckSum not counted as garbled")
		}
	})
}
