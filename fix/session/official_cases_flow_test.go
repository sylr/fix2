package session_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/session"
)

// gapFill writes the peer's SequenceReset seq to next, in GapFill mode, with
// more header fields.
func (o *official) gapFill(seq, next string, header ...string) {
	o.t.Helper()
	o.put(atoi(seq), "4", append(slices.Clone(header), "123", "Y", "36", next)...)
}

func atoi(s string) int {
	n, _ := fix.ParseInt([]byte(s))
	return int(n)
}

// Case 4, sending Heartbeats, and 5, receiving one.
func TestOfficialCase4And5(t *testing.T) {
	eachRole(t, "4a", nil, func(o *official) {
		start := time.Now()
		o.drain(1)
		o.onTime(time.Since(start))
	})
	eachRole(t, "4a, each interval, the peer sending", nil, func(o *official) {
		start := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := range 13 { // at 7s, 17s and so on, no deadline of ours
				time.Sleep(time.Duration(7+10*i)*time.Second - time.Since(start))
				if _, err := o.conn.Write(o.header(2 + i).build("0").Build()); err != nil {
					o.t.Error(err)
				}
			}
		}()
		for last := start; time.Since(start) < 110*time.Second; last = time.Now() {
			o.drain(1)
			o.onTime(time.Since(last))
		}
		<-done
		synctest.Wait()
		if n := len(o.frames); n != 0 {
			o.t.Errorf("%d more messages after the last Heartbeat", n)
		}
	})
	eachRole(t, "4b", nil, func(o *official) {
		o.put(2, "1", "112", "ID")
		o.expect("0", "34", "2", "112", "ID")
	})
	eachRole(t, "5", nil, func(o *official) {
		o.put(2, "0")
		o.expects(3)
	})
}

// onTime checks a Heartbeat came d after the message before it, HeartBtInt.
func (o *official) onTime(d time.Duration) {
	o.t.Helper()
	if d < 30*time.Second || d > 30*time.Second+10*time.Millisecond {
		o.t.Errorf("Heartbeat after %v, want HeartBtInt, 30s", d)
	}
}

// drain reads n Heartbeats, however long they take.
func (o *official) drain(n int) {
	o.t.Helper()
	for range n {
		if m := o.read(); string(m.MsgType()) != "0" {
			o.t.Fatalf("got MsgType %s, want a Heartbeat", m.MsgType())
		}
	}
}

// untilEnd returns what the session sends until it disconnects, within two
// minutes.
func (o *official) untilEnd() []*fix.Message {
	o.t.Helper()
	var got []*fix.Message
	timeout := time.After(2 * time.Minute)
	for {
		select {
		case ev := <-o.frames:
			if errors.Is(ev.err, io.EOF) {
				return got
			}
			if ev.err != nil {
				o.t.Fatal(ev.err)
			}
			m, err := fix.Parse(ev.frame)
			if err != nil {
				o.t.Fatal(err)
			}
			got = append(got, &m)
		case <-timeout:
			o.t.Fatalf("connection still open, after %q", msgTypes(got))
		}
	}
}

func msgTypes(ms []*fix.Message) []string {
	var types []string
	for _, m := range ms {
		types = append(types, string(m.MsgType()))
	}
	return types
}

// Case 6, sending a TestRequest: after HeartBtInt and 20% of it, its answer
// tracked, another message coming before it.
func TestOfficialCase6(t *testing.T) {
	// asked waits for the TestRequest and returns its ID.
	asked := func(o *official) string {
		o.t.Helper()
		start := time.Now()
		o.drain(1)
		m := o.read()
		if string(m.MsgType()) != "1" || len(m.Get(112)) == 0 {
			o.t.Fatalf("got MsgType %s, want a TestRequest", m.MsgType())
		}
		if d := time.Since(start); d < 36*time.Second || d > 37*time.Second {
			o.t.Errorf("TestRequest after %v, want 36s", d)
		}
		return string(m.Get(112))
	}
	eachRole(t, "answered", nil, func(o *official) {
		id := asked(o)
		start := time.Now()
		o.put(2, "0")
		o.put(3, "0", "112", id)
		// Past the time to answer, 36s, the peer not silent.
		for seq := 4; seq < 7; seq++ { // the last at 27s
			time.Sleep(9 * time.Second)
			o.put(seq, "0")
		}
		o.drain(1)
		o.onTime(time.Since(start))
		time.Sleep(10 * time.Second)
		o.put(7, "0")
		synctest.Wait()
		if n := len(o.frames); n != 0 {
			o.t.Errorf("%d more messages after the Heartbeat", n)
		}
		o.expects(8)
	})
	for name, id := range map[string]string{"not answered": "", "answered with another TestReqID": "OTHER"} {
		eachRole(t, name, nil, func(o *official) {
			asked(o)
			start := time.Now()
			if id != "" {
				o.put(2, "0", "112", id)
				time.Sleep(20 * time.Second)
				o.put(3, "0") // not silent
			}
			o.drain(1) // due meanwhile
			o.onTime(time.Since(start))
			got := o.untilEnd()
			if d := time.Since(start); d < 36*time.Second || d > 37*time.Second {
				o.t.Errorf("disconnected after %v, want 36s", d)
			}
			o.rec.wait(o.t, func() bool { return len(o.rec.logouts) == 1 })
			if err := o.rec.logouts[0]; !strings.Contains(err.Error(), "no answer to TestRequest") {
				o.t.Errorf("OnLogout got %v", err)
			}
			told := len(got) == 1 && string(got[0].MsgType()) == "5" && len(got[0].Get(58)) > 0
			if !told && len(got) != 0 {
				o.t.Errorf("sent %q before disconnecting, want at most a Logout telling why", msgTypes(got))
			}
			gap(o.t, told, "a Logout telling why before disconnecting (FIX Session Layer §4.5.5, a should)")
		})
	}
}

// Case 7, receiving a Reject.
func TestOfficialCase7(t *testing.T) {
	eachRole(t, "7", nil, func(o *official) {
		o.put(2, "3", "45", "1", "58", "no")
		o.expects(3)
	})
}

// Case 8, receiving a ResendRequest: application messages again, a gap fill
// for administrative ones, the sequence unmoved.
func TestOfficialCase8(t *testing.T) {
	sent := func(o *official) (o2, reject, o5, o6 *fix.Message) {
		o.t.Helper()
		// Each at its own time, which its retransmission is to tell.
		o2 = o.sendOrder("O2") // 2
		time.Sleep(time.Second)
		o.put(2, "1", "112", "") // rejected, 3: no value
		reject = o.expect("3", "34", "3", "45", "2")
		time.Sleep(time.Second)
		o.put(3, "1", "112", "HB") // answered, 4
		o.expect("0", "34", "4", "112", "HB")
		o5 = o.sendOrder("O5")
		time.Sleep(time.Second)
		o6 = o.sendOrder("O6")
		time.Sleep(time.Second)
		return o2, reject, o5, o6
	}
	unmoved := func(o *official) {
		o.t.Helper()
		if got := o.s.NextSenderSeqNum(); got != 7 {
			o.t.Errorf("NextSenderSeqNum = %d after the replay, want 7", got)
		}
		o.expects(5)
	}
	eachRole(t, "all", nil, func(o *official) {
		o2, reject, o5, o6 := sent(o)
		o.put(4, "2", "7", "1", "16", "0")
		o.resent("4", "1", "123", "Y", "36", "2")
		o.again(o2)
		// A Reject may be resent, FIXT 1.1, Message Recovery.
		if m := o.read(); string(m.MsgType()) == "3" {
			fields := []string{"34", "3", "122", string(reject.Get(52))}
			for _, tag := range []string{"45", "58", "371", "372", "373"} {
				fields = append(fields, tag, string(reject.Get(atoi(tag))))
			}
			o.isResent(m, fields...)
			o.resent("4", "4", "123", "Y", "36", "5")
		} else {
			o.isResent(m, "35", "4", "34", "3", "123", "Y", "36", "5")
		}
		o.again(o5)
		o.again(o6)
		unmoved(o)
	})
	eachRole(t, "one", nil, func(o *official) {
		o2, _, _, _ := sent(o)
		o.put(4, "2", "7", "2", "16", "2")
		o.again(o2)
		unmoved(o)
	})
	eachRole(t, "a range", nil, func(o *official) {
		_, _, o5, _ := sent(o)
		o.put(4, "2", "7", "4", "16", "5")
		o.resent("4", "4", "123", "Y", "36", "5")
		o.again(o5)
		unmoved(o)
	})
}

// submit has the session send the order of fields f.
func (o *official) submit(f []string) error {
	b := fix.NewBuilder(session.FIX44, "D")
	for i := 0; i < len(f); i += 2 {
		b.Append(atoi(f[i]), []byte(f[i+1]))
	}
	_, err := o.s.Send(context.Background(), b)
	return err
}

// sendOrder has the session send a valid order, which the peer reads.
func (o *official) sendOrder(id string) *fix.Message {
	o.t.Helper()
	if err := o.submit(o.order(id)); err != nil {
		o.t.Fatal(err)
	}
	return o.expect("D", "11", id)
}

// read returns the next message the session sends, within a minute.
func (o *official) read() *fix.Message {
	o.t.Helper()
	select {
	case ev := <-o.frames:
		if ev.err != nil {
			o.t.Fatalf("connection ended: %v", ev.err)
		}
		m, err := fix.Parse(ev.frame)
		if err != nil {
			o.t.Fatal(err)
		}
		return &m
	case <-time.After(time.Minute):
		o.t.Fatal("nothing sent")
	}
	return nil
}

// isResent checks m, with fields, is marked as a retransmission.
func (o *official) isResent(m *fix.Message, fields ...string) {
	o.t.Helper()
	for i, fields := 0, append([]string{"43", "Y"}, fields...); i < len(fields); i += 2 {
		if got := string(m.Get(atoi(fields[i]))); got != fields[i+1] {
			o.t.Errorf("retransmitted %s: tag %s is %q, want %q", m.MsgType(), fields[i], got, fields[i+1])
		}
	}
	orig, err1 := fix.ParseUTCTimestamp(m.Get(122))
	at, err2 := fix.ParseUTCTimestamp(m.Get(52))
	if err1 != nil || err2 != nil || orig.After(at) || !at.Equal(time.Now().Truncate(time.Millisecond)) {
		o.t.Errorf("OrigSendingTime %q, SendingTime %q", m.Get(122), m.Get(52))
	}
}

// resent reads the retransmission of message seq.
func (o *official) resent(msgType, seq string, fields ...string) {
	o.t.Helper()
	o.isResent(o.expect(msgType, "34", seq), fields...)
}

// again reads the retransmission of m, unchanged but for its header.
func (o *official) again(m *fix.Message) {
	o.t.Helper()
	fields := []string{"34", string(m.Get(34)), "122", string(m.Get(52))}
	for _, tag := range []string{"11", "55", "54", "60", "38", "40"} {
		fields = append(fields, tag, string(m.Get(atoi(tag))))
	}
	o.isResent(o.expect(string(m.MsgType())), fields...)
}

// Case 9, synchronizing sequence numbers after an application failure, by
// hand: only the MsgSeqNum expected, set back while disconnected.
func TestOfficialCase9(t *testing.T) {
	eachRole(t, "9", nil, func(o *official) {
		o.conn.Close()
		o.rec.wait(o.t, func() bool { return len(o.rec.logouts) == 1 })
		waitFor(o.t, func() bool { return o.s.State() != session.StateLoggedOn })
		if err := o.s.SetNextTargetSeqNum(1); err != nil {
			o.t.Fatal(err)
		}
		if got := o.s.NextTargetSeqNum(); got != 1 {
			o.t.Errorf("NextTargetSeqNum = %d, want 1", got)
		}
	})
}

// Case 10, receiving a SequenceReset in GapFill mode.
func TestOfficialCase10(t *testing.T) {
	eachRole(t, "a", nil, func(o *official) {
		o.gapFill("5", "8")
		o.expect("2", "7", "2", "16", "0")
		if got := o.s.NextTargetSeqNum(); got != 2 {
			o.t.Errorf("NextTargetSeqNum = %d, want 2", got)
		}
	})
	eachRole(t, "b", nil, func(o *official) {
		o.gapFill("2", "8")
		o.expects(8)
	})
	eachRole(t, "c", nil, func(o *official) {
		o.gapFill("1", "8", "43", "Y", "122", origSendingTime())
		o.expects(2)
	})
	eachRole(t, "d", nil, func(o *official) {
		o.gapFill("1", "8")
		o.expect("5", "58", "MsgSeqNum too low, expecting 2 but received 1")
		o.loggedOut()
	})
	for name, next := range map[string]string{"e, equal": "2", "e, lower": "1"} {
		eachRole(t, name, nil, func(o *official) {
			o.gapFill("2", next)
			m := o.expect("3", "45", "2", "371", "36", "372", "4", "373", "5")
			if text := string(m.Get(58)); !strings.Contains(text, "NewSeqNo "+next) {
				o.t.Errorf("Reject Text %q", text)
			}
			o.expects(3)
		})
	}
}

// Case 11, receiving a SequenceReset in Reset mode, whatever its MsgSeqNum.
func TestOfficialCase11(t *testing.T) {
	spied := &adminSpy{}
	spy := func(c *session.Config) { *spied = adminSpy{Handler: c.Handler}; c.Handler = spied }
	for name, seq := range map[string]int{"MsgSeqNum expected": 2, "MsgSeqNum too low": 1, "MsgSeqNum too high": 9} {
		for flag, mode := range map[string][]string{"": nil, ", GapFillFlag N": {"123", "N"}} {
			reset := func(o *official, next string) { o.put(seq, "4", append(slices.Clone(mode), "36", next)...) }
			eachRole(t, "a, "+name+flag, nil, func(o *official) {
				reset(o, "8")
				o.expects(8)
			})
			eachRole(t, "b, "+name+flag, spy, func(o *official) {
				reset(o, "2")
				synctest.Wait()
				if got := spied.got(); !slices.Contains(got, "4/"+strconv.Itoa(seq)) {
					o.t.Errorf("FromAdmin got %q, not the SequenceReset", got)
				}
				o.expects(2)
			})
			eachRole(t, "c, "+name+flag, nil, func(o *official) {
				reset(o, "1")
				o.expect("3", "45", strconv.Itoa(seq), "372", "4", "373", "5")
				o.expects(2)
			})
		}
	}
}

// Case 12, initiating a logout.
func TestOfficialCase12(t *testing.T) {
	logout := func(o *official) {
		o.t.Helper()
		done := make(chan error, 1)
		go func() { done <- o.s.Logout(context.Background(), "bye") }() // returns once disconnected
		o.t.Cleanup(func() {
			if err := <-done; err != nil {
				o.t.Errorf("Logout: %v", err)
			}
		})
		o.expect("5", "34", "2", "58", "bye")
	}
	eachRole(t, "answered", func(c *session.Config) { c.LogoutTimeout = time.Minute }, func(o *official) {
		logout(o)
		// The peer may first ask for messages.
		o.put(2, "2", "7", "1", "16", "0")
		o.resent("4", "1", "123", "Y", "36", "3")
		o.put(3, "5")
		o.loggedOut() // 13a: disconnects at once, without sending a message
		o.next(4)
	})
	eachRole(t, "not answered", func(c *session.Config) { c.LogoutTimeout = 0 }, func(o *official) {
		logout(o)
		start := time.Now()
		got := msgTypes(o.untilEnd())
		if len(got) != 0 && !slices.Equal(got, []string{"0", "1"}) {
			o.t.Errorf("sent %q after our Logout", got)
		}
		gap(o.t, len(got) == 0, "nothing sent after our Logout but what is asked for (FIXT 1.1, Logout, a should): a Heartbeat and a TestRequest are")
		// Twice HeartBtInt, FIX Session Layer §4.6, rather than the case's 10s.
		if d := time.Since(start); d < 60*time.Second || d > 61*time.Second {
			o.t.Errorf("disconnected after %v, want 60s", d)
		}
	})
}

// Case 13, receiving a Logout: a, the answer to ours, is in case 12.
func TestOfficialCase13(t *testing.T) {
	var log *logBuffer
	logged := func(c *session.Config) {
		defaultLogoutTimeout(c)
		log = &logBuffer{}
		c.Logger = slog.New(slog.NewTextHandler(log, nil))
	}
	const warning = "counterparty still connected after our answer to its Logout"
	// told checks the handler is told once of the peer's Logout.
	told := func(o *official) {
		o.t.Helper()
		o.rec.wait(o.t, func() bool { return len(o.rec.logouts) == 1 })
		var le *session.LogoutError
		if !errors.As(o.rec.logouts[0], &le) || !le.ByCounterparty || le.Text != "bye" || le.Err != nil {
			o.t.Errorf("OnLogout got %v, want the peer's Logout", o.rec.logouts[0])
		}
	}
	eachRole(t, "b, the peer disconnects", logged, func(o *official) {
		o.put(2, "5", "58", "bye")
		o.expect("5", "34", "2")
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if len(o.frames) != 0 || o.s.State() != session.StateLoggingOut {
			o.t.Fatalf("%v, want the session waiting for the peer to disconnect", o.s.State())
		}
		o.conn.Close()
		synctest.Wait()
		told(o)
		if strings.Contains(log.String(), warning) {
			o.t.Error("warned of a peer that disconnected")
		}
		o.next(3)
	})
	eachRole(t, "b, it does not", logged, func(o *official) {
		o.put(2, "5", "58", "bye")
		o.expect("5", "34", "2")
		start := time.Now()
		if got := msgTypes(o.untilEnd()); len(got) != 0 {
			o.t.Errorf("sent %q after our Logout", got)
		}
		if d := time.Since(start); d != 10*time.Second {
			o.t.Errorf("disconnected after %v, want 10s", d)
		}
		told(o)
		if !strings.Contains(log.String(), warning) {
			o.t.Error("no warning")
		}
	})
	// The peer finds from our Logout it misses messages, asks for them, then
	// logs out again: Session Layer, state 15.
	eachRole(t, "b, it asks for messages", defaultLogoutTimeout, func(o *official) {
		if _, err := o.s.Send(context.Background(), order("O1")); err != nil {
			o.t.Fatal(err)
		}
		o.expect("D", "34", "2")
		o.put(2, "5", "58", "bye")
		o.expect("5", "34", "3")
		time.Sleep(5 * time.Second)
		o.put(3, "2", "7", "2", "16", "0")
		o.resent("D", "2", "11", "O1")
		o.resent("4", "3", "123", "Y", "36", "4")
		o.put(3, "5") // too low, not answered
		o.put(4, "5")
		o.expect("5", "34", "4")
		o.next(5)
		start := time.Now()
		if got := msgTypes(o.untilEnd()); len(got) != 0 {
			o.t.Errorf("sent %q after our Logout", got)
		}
		if d := time.Since(start); d != 10*time.Second {
			o.t.Errorf("disconnected after %v, want 10s", d)
		}
		told(o)
	})
}
