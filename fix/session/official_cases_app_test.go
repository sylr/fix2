package session_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/fix/dictionary"
	"github.com/sylr/fix2/fix/dictionary/xmldict"
	"github.com/sylr/fix2/fix/session"
	"github.com/sylr/fix2/fix/tests/dicts/fix44"
	"github.com/sylr/fix2/transport/mem"
)

// answering is a handler that answers application messages with what judge
// returns, recording those it returns nil for.
type answering struct {
	*recorder
	judge func(*fix.Message, session.Inbound) error
}

func (a answering) FromApp(ctx context.Context, s *session.Session, m *fix.Message, in session.Inbound) error {
	if err := a.judge(m, in); err != nil {
		return err
	}
	return a.recorder.FromApp(ctx, s, m, in)
}

// without returns fields without tag.
func without(fields []string, tag string) []string {
	i := slices.Index(fields, tag)
	return slices.Delete(slices.Clone(fields), i, i+2)
}

// with returns fields with tag set to value.
func with(fields []string, tag, value string) []string {
	fields = slices.Clone(fields)
	fields[slices.Index(fields, tag)+1] = value
	return fields
}

// signedTrailer returns the FIX 4.4 dictionary with the signature fields of
// the standard trailer, which the trimmed test dictionary leaves out.
func signedTrailer(t *testing.T) *dictionary.Dict {
	t.Helper()
	xml, err := os.ReadFile("../dictionary/testdata/FIX44.xml")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(xml), "<trailer>", "<trailer><field name='SignatureLength' required='N'/><field name='Signature' required='N'/>", 1)
	s = strings.Replace(s, "<fields>", "<fields><field number='93' name='SignatureLength' type='LENGTH'/><field number='89' name='Signature' type='DATA'/>", 1)
	d, err := xmldict.Load(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Case 14, receiving a message: a to k, what the dictionary judges, on an
// order, rejected, counted and not delivered.
func TestOfficialCase14(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields func(*official) []string
		tag    string // RefTagID
		reason string
	}{
		// The case has 0, Invalid tag number, where FIX Session Layer has 3,
		// Undefined tag (see docs/conformance.md, Contradictions).
		{"a", func(o *official) []string { return append(o.order("O2"), "4999", "x") }, "4999", "3"},
		{"b", func(o *official) []string { return without(o.order("O2"), "54") }, "54", "1"},
		{"c", func(o *official) []string { return append(o.order("O2"), "112", "x") }, "112", "2"},
		{"d", func(o *official) []string { return with(o.order("O2"), "55", "") }, "55", "4"},
		{"e", func(o *official) []string { return with(o.order("O2"), "54", "z") }, "54", "5"},
		{"f", func(o *official) []string { return with(o.order("O2"), "38", "+200.00") }, "38", "6"},
		{"g, header field in the body", func(o *official) []string { return append(o.order("O2"), "97", "N") }, "97", "14"},
		{"h", func(o *official) []string { return append(o.order("O2"), "40", "1") }, "40", "13"},
		{"i, too few entries", func(o *official) []string { return append(o.order("O2"), "78", "2", "79", "A", "80", "1") }, "78", "16"},
		{"i, too many entries", func(o *official) []string {
			return append(o.order("O2"), "78", "1", "79", "A", "80", "1", "79", "B", "80", "1")
		}, "78", "16"},
		{"j", func(o *official) []string {
			return append(o.order("O2"), "78", "1", "79", "A", "467", "I", "80", "1")
		}, "80", "15"},
	} {
		eachRole(t, tc.name, nil, func(o *official) {
			o.put(2, "D", tc.fields(o)...)
			o.expect("3", "45", "2", "371", tc.tag, "372", "D", "373", tc.reason)
			o.expects(3)
			o.delivered()
		})
	}
	eachRole(t, "g, trailer field before the body", func(c *session.Config) { c.Dictionaries.Session = signedTrailer(t) }, func(o *official) {
		o.put(2, "D", append([]string{"93", "1", "89", "s"}, o.order("O2")...)...)
		o.expect("3", "45", "2", "371", "11", "372", "D", "373", "14") // the first body field after them
		o.put(3, "D", append(o.order("O3"), "93", "1", "89", "s")...)
		o.delivered("O3")
		o.expects(4)
	})
	// What follows the SOH is no field: rejected as a malformed tag, 0, or,
	// starting with digits, as the field it makes. The case has 17, or the
	// message garbled.
	eachRole(t, "k", nil, func(o *official) {
		o.put(2, "D", with(o.order("O2"), "55", "A\x01B")...)
		m := o.expect("3", "45", "2", "372", "D")
		gap(o.t, string(m.Get(373)) == "17", "SessionRejectReason 17, SOH within a value, or the message ignored as garbled: 0, Invalid tag number")
		if got := string(m.Get(373)); got != "0" && got != "17" {
			o.t.Errorf("SessionRejectReason %s", got)
		}
		o.expects(3)
		o.delivered()
	})
	// l and m: the application's to tell.
	eachRole(t, "l", func(c *session.Config) {
		c.Handler = answering{c.Handler.(*recorder), func(*fix.Message, session.Inbound) error {
			return &session.BusinessRejectError{Reason: session.BusinessRejectApplicationNotAvailable, RefID: "O2", Text: "closed"}
		}}
	}, func(o *official) {
		o.writeRaw(o.frame(2))
		o.expect("j", "45", "2", "372", "D", "379", "O2", "380", "4")
		o.expects(3)
	})
	eachRole(t, "m", func(c *session.Config) {
		c.Handler = answering{c.Handler.(*recorder), func(m *fix.Message, _ session.Inbound) error {
			if string(m.Get(40)) == "2" && m.Get(44) == nil {
				return &session.BusinessRejectError{Reason: session.BusinessRejectConditionallyRequiredMissing, RefID: string(m.Get(11)), Text: "Price (44) missing"}
			}
			return nil
		}}
	}, func(o *official) {
		o.put(2, "D", with(o.order("O2"), "40", "2")...) // a limit order without Price
		o.expect("j", "45", "2", "372", "D", "379", "O2", "380", "5", "58", "Price (44) missing")
		o.expects(3)
	})
}

// Case 15, fields ordered differently from one message to the next.
func TestOfficialCase15(t *testing.T) {
	eachRole(t, "15", nil, func(o *official) {
		o.writeRaw(o.frame(2))
		f := o.order("O3")
		b := fix.NewBuilder(session.FIX44, "D").SetString(52, sendingTime()).SetInt(34, 3).SetString(56, o.us).SetString(49, o.them)
		for i := len(f) - 2; i >= 0; i -= 2 {
			b.Append(atoi(f[i]), []byte(f[i+1]))
		}
		o.writeRaw(b.Build())
		o.delivered("O2", "O3")
		o.expects(4)
	})
}

// Case 16, messages to send while disconnected: the application's to queue,
// without regard to MsgSeqNum, the session telling it is not logged on, and
// to send once logged on again, the sequence recovered.
func TestOfficialCase16(t *testing.T) {
	run := func(o *official, reconnect func() *peer) {
		t := o.t
		o.conn.Close()
		o.rec.wait(t, func() bool { return len(o.rec.logouts) == 1 })
		sender := o.s.NextSenderSeqNum()
		queue := [][]string{o.order("Q1"), o.order("Q2")}
		for _, f := range queue {
			if err := o.submit(f); !errors.Is(err, session.ErrNotLoggedOn) {
				t.Fatalf("Send while disconnected: %v, want ErrNotLoggedOn", err)
			}
		}
		if got := o.s.NextSenderSeqNum(); got != sender {
			t.Errorf("NextSenderSeqNum = %d, want %d, nothing sent", got, sender)
		}
		time.Sleep(time.Second)
		o.peer = reconnect() // its Logon 4, 2 and 3 lost
		o.expect("2", "34", "3", "7", "2", "16", "0")
		o.gapFill("2", "4", "43", "Y", "122", origSendingTime())
		o.expects(5) // 4 sent
		for i, f := range queue {
			if err := o.submit(f); err != nil {
				t.Fatal(err)
			}
			m := o.expect("D", "34", strconv.Itoa(5+i), "11", f[1], "60", f[7], "52", sendingTime())
			if m.Get(43) != nil {
				t.Error("a message queued sent as PossDup")
			}
		}
	}
	strict := func(c *session.Config) { c.Dictionaries.Session = fix44.Dictionary() }
	t.Run("a and b/initiator", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := mem.Listen("acceptor")
			s, rec := startInitiator(t, l, strict)
			logon := func(ours, theirs string) *peer {
				p := acceptPeer(t, l)
				p.expect("A", "34", ours)
				p.write(from(session.FIX44, atoi(theirs)), "A", "98", "0", "108", "30")
				return p
			}
			p := logon("1", "1")
			rec.wait(t, func() bool { return rec.logons == 1 })
			run(&official{p, t, s, rec, "INI", "ACC"}, func() *peer { return logon("2", "4") })
		})
	})
	t.Run("a and b/acceptor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, rec, l := acceptorAt(t, strict)
			logon := func(ours, theirs string) *peer {
				p := dialPeer(t, l)
				p.write(fromInitiator(atoi(theirs)), "A", "98", "0", "108", "30")
				p.expect("A", "34", ours)
				return p
			}
			p := logon("1", "1")
			rec.wait(t, func() bool { return rec.logons == 1 })
			run(&official{p, t, s, rec, "ACC", "INI"}, func() *peer { return logon("2", "4") })
		})
	})
}

// Case 18, third party addressing: the session delivers the routing fields,
// which the application, having the testing profile, judges.
func TestOfficialCase18(t *testing.T) {
	change := func(c *session.Config) {
		c.Handler = answering{c.Handler.(*recorder), func(m *fix.Message, _ session.Inbound) error {
			for tag, want := range map[int]string{115: "ORIGIN", 128: "DEST"} {
				if got := string(m.Get(tag)); got != want {
					return &session.RejectError{Reason: dictionary.ReasonCompIDProblem, Tag: tag, Text: got}
				}
			}
			return nil
		}}
	}
	for _, tc := range []struct{ name, origin, dest, tag string }{
		{"a", "ORIGIN", "DEST", ""},
		{"b, OnBehalfOfCompID", "OTHER", "DEST", "115"},
		{"b, DeliverToCompID", "ORIGIN", "OTHER", "128"},
	} {
		eachRole(t, tc.name, change, func(o *official) {
			o.put(2, "D", append([]string{"115", tc.origin, "128", tc.dest}, o.order("O2")...)...)
			if tc.tag == "" {
				o.delivered("O2")
				o.expects(3)
				return
			}
			// Its addressing is reversed.
			o.expect("3", "45", "2", "371", tc.tag, "372", "D", "373", "9", "115", tc.dest, "128", tc.origin)
			o.expects(3)
			o.delivered()
		})
	}
}

// Case 19, PossResend, told to the application, which knows its IDs and is
// to drop those it has seen: the session delivers both.
func TestOfficialCase19(t *testing.T) {
	var flags []bool // PossResend of each message delivered; one connection at a time
	var mu sync.Mutex
	change := func(c *session.Config) {
		flags = nil
		c.Handler = answering{c.Handler.(*recorder), func(m *fix.Message, in session.Inbound) error {
			mu.Lock()
			defer mu.Unlock()
			flags = append(flags, in.PossResend)
			return nil
		}}
	}
	told := func(o *official, want ...bool) {
		o.t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(flags, want) {
			o.t.Errorf("Inbound.PossResend %v, want %v", flags, want)
		}
	}
	eachRole(t, "a", change, func(o *official) {
		o.writeRaw(o.frame(2))
		o.put(3, "D", append([]string{"97", "Y"}, o.order("O2")...)...)
		o.expects(4)
		o.delivered("O2", "O2")
		told(o, false, true)
	})
	eachRole(t, "b", change, func(o *official) {
		o.put(2, "D", append([]string{"97", "Y"}, o.order("O2")...)...)
		o.delivered("O2")
		o.expects(3)
		told(o, true)
	})
}

// Case 20, a ResendRequest while ours awaits its messages: served, ours
// completed.
func TestOfficialCase20(t *testing.T) {
	dup := func() []string { return []string{"43", "Y", "122", origSendingTime()} }
	eachRole(t, "ours first", nil, func(o *official) {
		out := o.sendOrder("OUT2")
		o.writeRaw(o.frame(4))
		o.expect("2", "34", "3", "7", "2", "16", "0")
		o.put(5, "2", "7", "2", "16", "2")
		o.again(out)
		synctest.Wait()
		gap(o.t, len(o.frames) > 0, "a ResendRequest again after the replay: ours, still outstanding, is not repeated")
		o.put(2, "D", append(dup(), o.order("O2")...)...)
		o.delivered("O2") // 3 still missing
		o.next(3)
		o.gapFill("3", "4", dup()...)
		o.delivered("O2", "O4")
		o.expects(6)
	})
	eachRole(t, "theirs, ahead of a gap", nil, func(o *official) {
		out := o.sendOrder("OUT2")
		o.put(5, "2", "7", "2", "16", "2")
		o.again(out)
		o.expect("2", "7", "2", "16", "0") // after the replay
		o.put(2, "D", append(dup(), o.order("O2")...)...)
		o.gapFill("3", "5", dup()...)
		o.delivered("O2")
		o.expects(6)
	})
}
