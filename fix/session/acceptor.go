package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/sylr/fix2/fix"
	"github.com/sylr/fix2/transport"
)

// AcceptorOptions configures an Acceptor. The zero value is valid.
type AcceptorOptions struct {
	// Logger receives the acceptor's events; nothing is logged if nil.
	Logger *slog.Logger
	// LogonTimeout bounds the wait for a connection's first message, and
	// for a TLS handshake, 10s if 0.
	LogonTimeout time.Duration
	// MaxPreLogonBytes bounds the first message of a connection, 16 KiB if
	// 0: a Logon is small, and nothing is known of the peer yet.
	MaxPreLogonBytes int
	// MaxPendingConnections bounds the connections waiting for their first
	// message, 1024 if 0: others are closed at once.
	MaxPendingConnections int
	// Resolve, if set, creates a session for a Logon no session matches,
	// returning its configuration, or an error or nil to refuse it. The
	// session stays until removed. A Logon arriving while another resolves
	// the same wire identity waits for it: Resolve is never called twice
	// at once for one wire identity, nor for one that has a session. A
	// configuration refused, as when Add added its session meanwhile, is
	// dropped with its store closed only if the acceptor opened it, as for
	// Add.
	Resolve func(ctx context.Context, req *LogonRequest) (*Config, error)
	// Route, if set, picks among sessions whose wire identity is the same,
	// told apart by their Qualifier, using what the transport knows of the
	// peer (address, TLS certificate, principal). It is asked even of a
	// single candidate, one Resolve has just created too.
	Route func(ctx context.Context, req *LogonRequest, candidates []SessionID) (SessionID, error)
}

// Acceptor serves sessions on listeners: each connection is routed to a
// session by the identities its Logon carries.
type Acceptor struct {
	opts AcceptorOptions
	log  *slog.Logger

	mu        sync.Mutex
	sessions  map[SessionID]*Session
	adding    map[SessionID]chan struct{} // reserved by an Add opening the store, closed once done
	stopping  stoppingSessions            // removed, not yet done
	byWire    map[SessionID][]*Session    // keyed by the counterparty's view of the wire identity
	listeners []transport.Listener
	ctx       context.Context    // set while running
	cancel    context.CancelFunc // ends Run, set while running
	ran       chan struct{}      // closed once Run returned, set while running
	closing   bool               // Run is shutting down: no session added
	logout    *LogoutOptions     // the Logout Shutdown asked for, nil for Run's own
	wg        sync.WaitGroup
	pending   chan struct{}               // semaphore of connections before their Logon
	resolving map[SessionID]chan struct{} // wire identities Resolve is creating, closed once done
}

// NewAcceptor returns an Acceptor.
func NewAcceptor(opts AcceptorOptions) *Acceptor {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.LogonTimeout <= 0 {
		opts.LogonTimeout = 10 * time.Second
	}
	if opts.MaxPreLogonBytes <= 0 {
		opts.MaxPreLogonBytes = 16 << 10
	}
	if opts.MaxPendingConnections <= 0 {
		opts.MaxPendingConnections = 1024
	}
	return &Acceptor{
		opts:      opts,
		log:       opts.Logger,
		sessions:  make(map[SessionID]*Session),
		adding:    make(map[SessionID]chan struct{}),
		stopping:  make(stoppingSessions),
		byWire:    make(map[SessionID][]*Session),
		pending:   make(chan struct{}, opts.MaxPendingConnections),
		resolving: make(map[SessionID]chan struct{}),
	}
}

// Add creates a session from cfg, served once its counterparty connects.
// The ID of a session added, being added, or removed until that session's
// Done is closed, is refused without opening cfg.Store: it may be in use.
// If Add fails, cfg.Store is closed only if Add opened it.
func (a *Acceptor) Add(cfg Config) (*Session, error) {
	if err := a.reserve(cfg.ID); err != nil {
		return nil, err
	}
	// Once added, or not, New panicking included.
	defer a.release(cfg.ID)
	s, err := New(cfg)
	if err != nil {
		return nil, err
	}
	if err := a.add(s); err != nil {
		s.store.Close()
		return nil, err
	}
	return s, nil
}

// errBeingAdded refuses an Add of an ID another Add reserved.
var errBeingAdded = errors.New("being added")

// reserve reserves id for an Add, which releases it once done. It fails if
// the acceptor shuts down, or a session has id, is being added with it, or
// was removed and is still stopping.
func (a *Acceptor) reserve(id SessionID) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, adding := a.adding[id]
	switch {
	case a.closing:
		return fmt.Errorf("session %s: acceptor shutting down", id)
	case a.sessions[id] != nil:
		return fmt.Errorf("session %s: already added", id)
	case adding:
		return fmt.Errorf("session %s: %w", id, errBeingAdded)
	}
	if err := a.stopping.check(id); err != nil {
		return err
	}
	a.adding[id] = make(chan struct{})
	return nil
}

// release releases id, reserved by an Add, waking the Logons waiting for
// it.
func (a *Acceptor) release(id SessionID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	close(a.adding[id])
	delete(a.adding, id)
}

// addingLocked returns the channel release closes of an Add's reservation
// for wire identity wire, or nil if there is none.
func (a *Acceptor) addingLocked(wire SessionID) chan struct{} {
	for id, done := range a.adding {
		if id.reversed() == wire {
			return done
		}
	}
	return nil
}

// add adds s, whose ID the caller reserved.
func (a *Acceptor) add(s *Session) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return fmt.Errorf("session %s: acceptor shutting down", s.id)
	}
	wire := s.id.reversed()
	if others := a.byWire[wire]; len(others) > 0 && a.opts.Route == nil {
		return fmt.Errorf("session %s: same wire identity as session %s: set AcceptorOptions.Route to tell them apart", s.id, others[0].id)
	}
	s.initiator = false
	s.acceptor = a
	a.sessions[s.id] = s
	a.byWire[wire] = append(a.byWire[wire], s)
	if a.ctx != nil {
		s.startSchedule(a.ctx)
	}
	return nil
}

// Remove logs session id out, if connected, stops it and removes it. Its ID
// can be added again once the session's Done is closed. It waits as Stop
// does, bounded by ctx: called from one of the session's callbacks, or with
// the ctx of a callback that returned while one of the same kind runs, it
// returns at once, and a worker needing the session stopped uses a ctx of
// its own, or waits for Done.
func (a *Acceptor) Remove(ctx context.Context, id SessionID) error {
	a.mu.Lock()
	s := a.sessions[id]
	if s == nil {
		a.mu.Unlock()
		return fmt.Errorf("session %s: not found", id)
	}
	delete(a.sessions, id)
	a.stopping[id] = s.Done()
	wire := id.reversed()
	list := a.byWire[wire]
	for i, o := range list {
		if o == s {
			a.byWire[wire] = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(a.byWire[wire]) == 0 {
		delete(a.byWire, wire)
	}
	a.mu.Unlock()
	return s.Stop(ctx)
}

// resolve creates the session of a Logon with AcceptorOptions.Resolve, the
// caller having claimed wire in a.resolving.
func (a *Acceptor) resolve(ctx context.Context, wire SessionID, req *LogonRequest) error {
	defer func() {
		a.mu.Lock()
		close(a.resolving[wire])
		delete(a.resolving, wire)
		a.mu.Unlock()
	}()
	cfg, err := a.opts.Resolve(ctx, req)
	if err != nil {
		return fmt.Errorf("dynamic session refused: %w", err)
	}
	if cfg == nil {
		return errors.New("no session for this Logon")
	}
	if cfg.ID.reversed() != wire {
		return fmt.Errorf("dynamic session %s does not match the Logon's identities", cfg.ID)
	}
	if err := a.reserve(cfg.ID); err != nil {
		// Added, or being added, meanwhile with Add: route finds it, or
		// waits for it.
		if errors.Is(err, errBeingAdded) || a.Session(cfg.ID) != nil {
			return nil
		}
		return err
	}
	defer a.release(cfg.ID)
	s, err := New(*cfg)
	if err != nil {
		return err
	}
	if err := a.add(s); err != nil {
		s.store.Close()
		return err
	}
	return nil
}

// Session returns session id, or nil.
func (a *Acceptor) Session(id SessionID) *Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id]
}

// Sessions returns the acceptor's sessions.
func (a *Acceptor) Sessions() []*Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*Session, 0, len(a.sessions))
	for _, s := range a.sessions {
		out = append(out, s)
	}
	return out
}

// Listen serves connections from l, now if the acceptor runs, else once it
// does. While Run shuts down, l is closed at once, as Run closes the
// listeners it served.
func (a *Acceptor) Listen(l transport.Listener) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.listeners = append(a.listeners, l)
	if a.closing || (a.ctx != nil && a.ctx.Err() != nil) {
		l.Close()
		return
	}
	if a.ctx != nil {
		a.wg.Add(1)
		go a.acceptLoop(a.ctx, l)
	}
}

// Run serves the listeners until ctx is done or Shutdown is called, then
// closes them and the connections not yet logged on, and stops every
// session (see Session.Stop), logging it out with the text "shutting down"
// or the one Shutdown gives: the sessions cannot be run again. What it
// waits for before returning is as for Initiator.Run: not for a stuck
// callback of a session's delivery goroutine, which its Done tells the end
// of.
func (a *Acceptor) Run(ctx context.Context) error {
	a.mu.Lock()
	if a.ctx != nil {
		a.mu.Unlock()
		return errors.New("session: acceptor already running")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ran := make(chan struct{})
	defer close(ran)
	a.ctx, a.cancel, a.ran = runCtx, cancel, ran
	for _, s := range a.sessions {
		s.startSchedule(runCtx)
	}
	for _, l := range a.listeners {
		a.wg.Add(1)
		go a.acceptLoop(runCtx, l)
	}
	a.mu.Unlock()

	<-runCtx.Done()
	a.mu.Lock()
	a.closing = true
	for _, l := range a.listeners {
		l.Close()
	}
	sessions := make([]*Session, 0, len(a.sessions))
	for _, s := range a.sessions {
		sessions = append(sessions, s)
	}
	o := a.logout
	a.mu.Unlock()
	shutdown(sessions, o)
	a.wg.Wait()
	a.mu.Lock()
	a.ctx, a.cancel, a.ran, a.closing, a.logout = nil, nil, nil, false, nil
	a.mu.Unlock()
	return nil
}

// Shutdown ends Run, as its ctx ending does, the sessions' Logouts saying
// text: Run first closes the listeners and the connections not yet logged
// on, one whose Logon a ToAdmin is answering once it returned, then logs
// every session out and stops it, so that no counterparty logs on again
// meanwhile. It is for a venue restarting its acceptor: the
// counterparties' initiators reconnect once it listens again, as after any
// Logout. Shutdown waits for Run to return until ctx is done; called with
// the ctx of one of the sessions' handler callbacks, or one derived from
// it, it returns at once, as Session.Stop does. Called again, or once Run's
// ctx ended, it waits as well, the Logouts saying what the first asked for.
// It fails if the acceptor is not running.
func (a *Acceptor) Shutdown(ctx context.Context, text string) error {
	return a.ShutdownWithOptions(ctx, LogoutOptions{Text: text})
}

// ShutdownWithOptions is Shutdown, the sessions' Logouts saying what o
// says (see Session.LogoutWithOptions). It fails, shutting nothing down, if
// o's Fields could not be sent on one of the sessions.
func (a *Acceptor) ShutdownWithOptions(ctx context.Context, o LogoutOptions) error {
	a.mu.Lock()
	if a.ctx == nil {
		a.mu.Unlock()
		return errors.New("session: acceptor not running")
	}
	if a.logout == nil && a.ctx.Err() == nil && !a.closing {
		for _, s := range a.sessions {
			if _, err := s.logoutReq(o); err != nil {
				a.mu.Unlock()
				return err
			}
		}
		// The caller's values may change once it returned.
		o.Fields = slices.Clone(o.Fields)
		for i := range o.Fields {
			o.Fields[i].Value = bytes.Clone(o.Fields[i].Value)
		}
		a.logout = &o
		// No session added from now on: each was checked.
		a.closing = true
	}
	cancel, ran := a.cancel, a.ran
	// A session removed since included: its callback may run on a
	// connection's goroutine, which Run waits for.
	cb := callbackSession(ctx)
	own := cb != nil && cb.acceptor == a
	a.mu.Unlock()
	cancel()
	if own {
		// Run waits for the callback calling Shutdown, or stops its
		// session once the callback returned: waiting here would wait for
		// itself.
		return nil
	}
	select {
	case <-ran:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shutdown stops sessions, in parallel: each refuses new connections, logs
// out with o, Run's own Logout if nil, within its LogoutTimeout plus a
// margin, delivers what it received and closes its store, or leaves the
// last two to finish once a stuck callback returns (see Session.Done).
func shutdown(sessions []*Session, o *LogoutOptions) {
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := logoutReq{text: "shutting down"}
			if o != nil {
				var err error
				if r, err = s.logoutReq(*o); err != nil {
					// Checked by Shutdown, which no session was added after.
					s.log.LogAttrs(context.Background(), slog.LevelError, "the Logout Shutdown asked for cannot be sent: its Text only is", slog.Any("error", err))
					r = logoutReq{text: o.Text}
				}
			}
			// Read without the lock, which a store write that hangs holds:
			// stop knows how not to wait for it.
			ctx, cancel := context.WithTimeout(context.Background(), s.logoutTimeout()+time.Second)
			defer cancel()
			s.stop(ctx, r)
		}()
	}
	wg.Wait()
}

func (a *Acceptor) acceptLoop(ctx context.Context, l transport.Listener) {
	defer a.wg.Done()
	for {
		tc, err := l.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			a.log.LogAttrs(ctx, slog.LevelWarn, "accept failed", slog.String("listener", l.Addr().String()), slog.Any("error", err))
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return
			}
			continue
		}
		select {
		case a.pending <- struct{}{}:
		default:
			a.log.LogAttrs(ctx, slog.LevelWarn, "too many connections waiting for their Logon: closed", slog.String("remote", tc.RemoteAddr().String()))
			tc.Close()
			continue
		}
		a.wg.Add(1)
		go a.serve(ctx, tc)
	}
}

// serve reads a connection's first message, routes it to a session and runs
// the session on it.
func (a *Acceptor) serve(ctx context.Context, tc transport.Conn) {
	defer a.wg.Done()
	remote := tc.RemoteAddr().String()
	released := false
	release := func() {
		if !released {
			released = true
			<-a.pending
		}
	}
	defer release()
	// m is the first message, once parsed: what is said of the connection
	// then, its reason, identities and errors, may quote its fields, a
	// credential among them perhaps, and is withheld if it does.
	var m fix.Message
	parsed := false
	refuse := func(why string, args ...slog.Attr) {
		if parsed {
			why = withhold(&m, noTag, why, "Logon refused, reason withheld")
			withholdAttrs(&m, args)
		}
		a.log.LogAttrs(ctx, slog.LevelWarn, "connection refused: "+why, append([]slog.Attr{slog.String("remote", remote)}, args...)...)
		tc.Close()
	}

	// A connection still waiting for its Logon when the acceptor stops is
	// closed, not left to its deadline.
	unwatch := context.AfterFunc(ctx, func() { tc.Close() })
	defer unwatch()
	deadline := time.Now().Add(a.opts.LogonTimeout)
	tc.SetReadDeadline(deadline)
	if tlsConn, ok := tc.(transport.TLSConn); ok {
		hctx, cancel := context.WithDeadline(ctx, deadline)
		err := tlsConn.HandshakeContext(hctx)
		cancel()
		if err != nil {
			refuse("TLS handshake failed", slog.Any("error", err))
			return
		}
	}
	framer := fix.NewFramer(tc, fix.FramerOptions{MaxBodyLength: a.opts.MaxPreLogonBytes})
	frame, err := framer.Next()
	if err != nil {
		if ctx.Err() != nil {
			refuse("acceptor stopping")
			return
		}
		refuse("no valid first message", slog.Any("error", err))
		return
	}
	// Parsed to find its session, leading zeros in tag numbers tolerated:
	// the session parses the frame again, as its Tolerations say.
	if err := (fix.ParseOptions{TolerateTagLeadingZeros: true}).ParseInto(&m, frame, fix.DefaultProfile()); err != nil {
		refuse("first message does not parse", slog.Any("error", err))
		return
	}
	parsed = true
	if string(m.MsgType()) != "A" {
		refuse("first message is not a Logon", slog.String("msg_type", withhold(&m, tagMsgType, string(m.MsgType()), "withheld")))
		return
	}
	// The identities as the counterparty sends them: its Sender is our
	// Target.
	wire := SessionID{
		BeginString:      string(m.BeginString()),
		SenderCompID:     string(m.Get(tagSenderCompID)),
		SenderSubID:      string(m.Get(tagSenderSubID)),
		SenderLocationID: string(m.Get(tagSenderLocationID)),
		TargetCompID:     string(m.Get(tagTargetCompID)),
		TargetSubID:      string(m.Get(tagTargetSubID)),
		TargetLocationID: string(m.Get(tagTargetLocationID)),
	}
	req := &LogonRequest{ID: wire.reversed(), Logon: &m, RemoteAddr: tc.RemoteAddr()}
	if t, ok := tc.(transport.TLSConn); ok {
		st := t.ConnectionState()
		req.TLS = &st
	}
	if p, ok := tc.(transport.PrincipalConn); ok {
		req.Principal = p.Principal()
	}
	s, err := a.route(ctx, wire, req, deadline)
	if err != nil {
		refuse(err.Error(), slog.String("logon_for", withhold(&m, noTag, wire.reversed().String(), "withheld")))
		return
	}
	// A first message the session's own Tolerations do not let parse is no
	// valid Logon: the connection is closed (FIX Session Layer §4.3.1).
	var strict fix.Message
	if err := s.cfg.parseOptions().ParseInto(&strict, frame, fix.DefaultProfile()); err != nil {
		refuse("first message does not parse for session "+s.id.String(), slog.String("session", s.id.String()), slog.Any("error", err))
		return
	}
	// The session owns the connection from here: it closes it when stopped.
	if !unwatch() {
		refuse("acceptor stopping")
		return
	}
	tc.SetReadDeadline(time.Time{})
	framer.SetMaxBodyLength(fix.MaxBodyLength)
	// Stop waits for this ToAdmin, which runs before the connection is the
	// session's.
	if !s.startDetached() {
		refuse("session "+s.id.String()+": "+ErrStopped.Error(), slog.String("session", s.id.String()))
		return
	}
	extra, logoutExtra, err := s.adminExtras()
	s.detached.Done()
	if err != nil {
		refuse("Logon answer cancelled by the handler", slog.String("session", s.id.String()), slog.Any("error", err))
		return
	}
	if ctx.Err() != nil {
		refuse("acceptor stopping")
		return
	}
	c, err := s.attach(tc, framer)
	if err != nil {
		// A second connection for a logged on session is closed without a
		// word, as FIX requires: a Logout would take a sequence number.
		refuse("session "+s.id.String()+": "+err.Error(), slog.String("session", s.id.String()))
		return
	}
	s.mu.Lock()
	c.acceptDone = ctx.Done()
	c.logonExtra, c.logoutExtra = extra, logoutExtra
	s.mu.Unlock()
	release()
	c.handleFrame(frame)
	s.notifyRejects()
	reason := c.run()
	s.log.LogAttrs(ctx, slog.LevelDebug, "connection ended", slog.Any("reason", reason))
}

// route returns the session a Logon is for. A session Add is adding is
// waited for, until deadline.
func (a *Acceptor) route(ctx context.Context, wire SessionID, req *LogonRequest, deadline time.Time) (*Session, error) {
	var candidates []*Session
	for {
		a.mu.Lock()
		candidates = append(candidates[:0], a.byWire[wire]...)
		var adding chan struct{}
		if len(candidates) == 0 {
			adding = a.addingLocked(wire)
		}
		resolving, busy := a.resolving[wire]
		if len(candidates) == 0 && adding == nil && !busy && a.opts.Resolve != nil {
			a.resolving[wire] = make(chan struct{})
		}
		a.mu.Unlock()
		if len(candidates) > 0 {
			break
		}
		if adding != nil {
			a.log.LogAttrs(ctx, slog.LevelDebug, "Logon waiting for its session being added", slog.String("logon_for", withhold(req.Logon, noTag, req.ID.String(), "withheld")))
			select {
			case <-adding:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Until(deadline)):
				return nil, errors.New("session being added not ready within LogonTimeout")
			}
		}
		if a.opts.Resolve == nil {
			return nil, errors.New("no session for this Logon")
		}
		if busy {
			a.log.LogAttrs(ctx, slog.LevelDebug, "Logon waiting for another connection's dynamic session", slog.String("logon_for", withhold(req.Logon, noTag, req.ID.String(), "withheld")))
			select {
			case <-resolving:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := a.resolve(ctx, wire, req); err != nil {
			return nil, err
		}
	}
	if a.opts.Route == nil {
		if len(candidates) == 1 {
			return candidates[0], nil
		}
		return nil, errors.New("several sessions match this Logon")
	}
	ids := make([]SessionID, len(candidates))
	for i, s := range candidates {
		ids[i] = s.id
	}
	id, err := a.opts.Route(ctx, req, ids)
	if err != nil {
		return nil, fmt.Errorf("routing refused: %w", err)
	}
	for _, s := range candidates {
		if s.id == id {
			return s, nil
		}
	}
	return nil, fmt.Errorf("routing chose %s, not a candidate", id)
}
