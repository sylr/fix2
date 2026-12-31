// Package postgres is a store.Store keeping sessions in a PostgreSQL
// database, through github.com/jackc/pgx/v5: a session using it resumes
// where it stopped when the process restarts, on another host if need be.
//
// A database holds any number of sessions, each under a key of its own,
// session.SessionID.String() for one. Its tables are prefixed with fix2_ and
// live in the first schema of the connections' search_path.
//
// One Store at a time writes a key: opening it takes it over from the Store
// that had it, in whatever process, whose next write or Sync fails with
// store.ErrSeqMismatch, which halts its session.
//
// Every write commits a transaction of its own, without waiting for the
// server's disk (synchronous_commit = off): a crash of the process does not
// lose it, one of the server may. It takes one round trip, and one more the
// first time a connection prepares it. Sync makes what was
// committed before it durable, with one commit that waits for the disk, and
// for the standbys synchronous_commit and synchronous_standby_names say (see
// docs/operations.md for what that is worth in a failover).
//
// A write whose connection breaks before its answer is settled: the store
// connects again, reads whether it was committed, and makes sure that it no
// longer can be if it was not, in which case it writes it again. Only when
// that takes longer than 15 seconds does the write fail with
// store.ErrUnknownOutcome, which halts the session unless it was a
// SetNextTarget or a Truncate. The next write settles it first, and carries
// on from whichever outcome it was.
//
// A server that crashes, or fails over to a standby lagging behind, may
// lose commits no Sync covered. The store's next write or Sync finds out and
// fails with store.ErrSeqMismatch: what was lost was not sent. The session
// halts, and carries on from the database once added again.
package postgres

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sylr/fix2/fix/session/store"
)

// schemaVersion is the version of the tables this package writes, kept in
// fix2_schema.
const schemaVersion = 1

const (
	// writeTimeout bounds how long a call that writes waits, in all, for the
	// writes before it, for connections, and to learn the outcome of a write
	// whose connection broke. The session waits for it under its lock, and
	// halts after its StoreTimeout, 30s by default. The time the server takes
	// to run a write is not bounded, but counts.
	writeTimeout = 15 * time.Second
	// tries is how many connections found broken a call goes through: the
	// pool may hold several after the server restarted.
	tries = 3
)

// rangeChunkRows and rangeChunkBytes bound the messages a Range reads in one
// query, before handing them to its callback.
const (
	rangeChunkRows  = 512
	rangeChunkBytes = 1 << 20
)

const schema = `
CREATE TABLE fix2_schema (
	id      integer PRIMARY KEY CHECK (id = 1),
	version integer NOT NULL
);
INSERT INTO fix2_schema (id, version) VALUES (1, 1);
-- Updated for every message: room is left in the pages for the new versions
-- of the rows.
CREATE TABLE fix2_sessions (
	session_id  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	session_key text NOT NULL UNIQUE,
	opener      bigint NOT NULL, -- the Store that opened the session last, drawn at random
	fence       bigint NOT NULL, -- drawn too, and again to settle a write: older writes fail
	revision    bigint NOT NULL, -- bumped by every write
	generation  bigint NOT NULL,
	next_sender bigint NOT NULL,
	next_target bigint NOT NULL,
	first_seq   bigint NOT NULL, -- the messages below were truncated away
	created_at  timestamptz NOT NULL,
	window_id   text NOT NULL
) WITH (fillfactor = 50);
CREATE TABLE fix2_messages (
	session_id bigint NOT NULL,
	seq        bigint NOT NULL,
	raw        bytea NOT NULL,
	PRIMARY KEY (session_id, seq)
);
-- The sequence numbers SetNextSender skipped, first_seq to last_seq.
CREATE TABLE fix2_skipped (
	session_id bigint NOT NULL,
	first_seq  bigint NOT NULL,
	last_seq   bigint NOT NULL,
	PRIMARY KEY (session_id, first_seq)
);
-- What Sync writes, for its commit to flush. Apart from fix2_sessions, whose
-- row it would lock against the writes until the disk answers. Its opener is
-- fix2_sessions', here for Sync to check on the row it locks.
CREATE TABLE fix2_syncs (
	session_id bigint PRIMARY KEY,
	opener     bigint NOT NULL,
	syncs      bigint NOT NULL
) WITH (fillfactor = 50);
`

// The writes. Each is one statement, so one transaction, which writes
// nothing unless the session's row is at the fence and revision the store
// last left it: its command tag counts one row if it was. set_config, local
// to the transaction, keeps its commit from waiting for the disk.
const (
	where   = ` WHERE session_id = $1 AND fence = $2 AND revision = $3 RETURNING session_id, set_config('synchronous_commit', 'off', true)`
	written = `EXISTS (SELECT FROM written)`

	appendQuery = `WITH written AS (UPDATE fix2_sessions SET revision = revision + 1, next_sender = $4::bigint + 1` + where + `)
		INSERT INTO fix2_messages (session_id, seq, raw) SELECT session_id, $4::bigint, $5::bytea FROM written`

	setNextTargetQuery = `UPDATE fix2_sessions SET revision = revision + 1, next_target = $4` + where

	setNextSenderQuery = `WITH written AS (UPDATE fix2_sessions SET revision = revision + 1, next_sender = $4::bigint` + where + `)
		INSERT INTO fix2_skipped (session_id, first_seq, last_seq) SELECT session_id, $5::bigint, $4::bigint - 1 FROM written`

	resetQuery = `WITH written AS (UPDATE fix2_sessions SET revision = revision + 1, generation = generation + 1,
			next_sender = 1, next_target = 1, first_seq = 1, created_at = $4, window_id = $5` + where + `),
		messages AS (DELETE FROM fix2_messages WHERE session_id = $1 AND ` + written + `),
		skipped AS (DELETE FROM fix2_skipped WHERE session_id = $1 AND ` + written + `)
		SELECT FROM written`

	// $5 to $6: the messages to delete. Those below $5 already were, and
	// may still be there for the server to go through until it vacuums.
	truncateQuery = `WITH written AS (UPDATE fix2_sessions SET revision = revision + 1, first_seq = $4` + where + `),
		messages AS (DELETE FROM fix2_messages WHERE session_id = $1 AND seq >= $5 AND seq < $6 AND ` + written + `),
		skipped AS (DELETE FROM fix2_skipped WHERE session_id = $1 AND last_seq < $6 AND ` + written + `)
		SELECT FROM written`
)

// syncQuery commits a change with the disk flushed, provided the database
// holds every write up to the revision $3 of the opener $2. The level of synchronous_commit
// is the one configured, unless it waits for nothing. The opener is that of
// the row updated: read again if the Sync waited for an Open to commit.
const syncQuery = `UPDATE fix2_syncs y SET syncs = syncs + 1 FROM fix2_sessions s
	WHERE y.session_id = $1 AND y.opener = $2 AND s.session_id = $1 AND s.revision >= $3
	RETURNING set_config('synchronous_commit',
		CASE current_setting('synchronous_commit') WHEN 'off' THEN 'on' ELSE current_setting('synchronous_commit') END, true)`

// chunkQuery reads messages $2 to $3, $4 of them at most, and none after
// $5 bytes, with the session's generation and opener in the same snapshot: one row
// without a message if there is none.
const chunkQuery = `SELECT s.generation, s.opener, m.seq, m.raw FROM fix2_sessions s LEFT JOIN (
		SELECT seq, raw, sum(octet_length(raw)) OVER (ORDER BY seq ROWS UNBOUNDED PRECEDING) - octet_length(raw) AS before
		FROM fix2_messages WHERE session_id = $1 AND seq BETWEEN $2 AND $3 ORDER BY seq LIMIT $4
	) m ON m.before < $5
	WHERE s.session_id = $1 ORDER BY m.seq`

// errConflict reports the database's state not being the one the store
// last wrote.
var errConflict = fmt.Errorf("%w: the database changed under the store: another store opened the session, or the server lost commits", store.ErrSeqMismatch)

// Store is a store.Store in a PostgreSQL database. It holds a connection of
// the pool only for the time of a query, never while a Range callback runs.
type Store struct {
	pool *pgxpool.Pool
	key  string

	// wmu is held while writing. A channel, so that a call stops waiting
	// for it when its ctx is done.
	wmu       chan struct{}
	patience  time.Duration // writeTimeout, but in tests
	deadline  time.Time     // when the call holding wmu stops waiting
	sessionID int64         // the session's row in fix2_sessions, set by Open

	// mu guards what follows, which only calls holding wmu change, but for
	// synced and pins.
	mu       sync.RWMutex
	state    store.State
	opener   int64  // what the session's row holds
	fence    int64  // while the store has it open,
	revision int64  // and as it last left it
	settling int64  // the fence settling a write whose outcome is unknown, 0 if there is none
	synced   int64  // the last revision a Sync made durable
	first    uint64 // the messages below were truncated away
	// deleted is how far they were deleted: Truncate keeps those a Range
	// reads (see pins), deleting them later.
	deleted uint64
	failed  error // why the store can do nothing more
	opened  bool
	closed  bool
	// pins counts the Ranges running by generation and first sequence
	// number read: Truncate deletes no message of the current generation at
	// or after the lowest, which a Range must still see. Changed holding tmu
	// too.
	pins map[pinned]int
	// tmu, held by Truncate and by a Range pinning, orders them: a Truncate
	// is in a Range's snapshot, or sees its pin.
	tmu chan struct{}
}

// pinned is a generation and the first sequence number a Range reads in it.
type pinned struct{ gen, seq uint64 }

var (
	_ store.Store     = (*Store)(nil)
	_ store.Syncer    = (*Store)(nil)
	_ store.Truncater = (*Store)(nil)
)

// New returns the Store of the session key in the database of pool. Open
// creates the tables if need be. pool stays the caller's, to share between
// the stores of any number of sessions: Close leaves it open.
func New(pool *pgxpool.Pool, key string) *Store {
	return &Store{pool: pool, key: key, patience: writeTimeout, wmu: make(chan struct{}, 1), tmu: make(chan struct{}, 1)}
}

// lock takes mu, wmu or tmu, unless ctx is done first.
func lock(ctx context.Context, mu chan struct{}) error {
	select {
	case mu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func unlock(mu chan struct{}) { <-mu }

// Open implements store.Store. It takes the session over from the Store
// that had it open, if any.
func (s *Store) Open(ctx context.Context) (store.State, error) {
	if err := s.lockWrites(ctx); err != nil {
		return store.State{}, err
	}
	defer unlock(s.wmu)
	switch {
	case s.closed:
		return store.State{}, store.ErrClosed
	case s.failed != nil:
		return store.State{}, s.failed
	case s.opened:
		return s.state, nil
	}
	if err := s.createSchema(ctx); err != nil {
		return store.State{}, fmt.Errorf("postgres: preparing the tables: %w", err)
	}
	var (
		st       store.State
		first    uint64
		revision int64
		opener   = rand.Int64()
	)
	err := s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO fix2_sessions
			(session_key, opener, fence, revision, generation, next_sender, next_target, first_seq, created_at, window_id)
			SELECT $1::text, $2::bigint, $2::bigint, 0, 1, 1, 1, 1, $3::timestamptz, '' WHERE NOT EXISTS (SELECT FROM fix2_sessions WHERE session_key = $1)
			ON CONFLICT (session_key) DO NOTHING`, s.key, opener, time.Now()); err != nil {
			return err
		}
		// Waits for a write of the previous opener still running, and keeps
		// those that did not start from ever writing.
		if err := tx.QueryRow(ctx, `UPDATE fix2_sessions SET opener = $2, fence = $2, revision = revision + 1 WHERE session_key = $1
			RETURNING session_id, revision, generation, next_sender, next_target, first_seq, created_at, window_id`, s.key, opener).Scan(
			&s.sessionID, &revision, &st.Generation, &st.NextSender, &st.NextTarget, &first, &st.CreatedAt, &st.WindowID); err != nil {
			return err
		}
		// Waits for a Sync of the previous opener, and fails those after.
		if _, err := tx.Exec(ctx, `INSERT INTO fix2_syncs (session_id, opener, syncs) VALUES ($1, $2, 0)
			ON CONFLICT (session_id) DO UPDATE SET opener = excluded.opener`, s.sessionID, opener); err != nil {
			return err
		}
		// What a Truncate kept for a Range that never ended.
		if _, err := tx.Exec(ctx, "DELETE FROM fix2_messages WHERE session_id = $1 AND seq < $2", s.sessionID, first); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM fix2_skipped WHERE session_id = $1 AND last_seq < $2", s.sessionID, first)
		return err
	})
	if err != nil {
		return store.State{}, fmt.Errorf("postgres: loading session %q: %w", s.key, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.opener, s.fence, s.revision, s.first, s.deleted, s.opened = st, opener, opener, revision, first, first, true
	return st, nil
}

// tx runs fn in a transaction, whatever the isolation level configured.
func (s *Store) tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}, fn)
}

// createSchema creates the tables if the database has none. A role that may
// not create tables can use those another created.
func (s *Store) createSchema(ctx context.Context) error {
	version, err := s.schemaVersion(ctx)
	if err != nil {
		return err
	}
	if version == 0 {
		cerr := s.tx(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, schema)
			return err
		})
		if cerr == nil {
			return nil
		}
		// Another store may have created them meanwhile.
		if version, err = s.schemaVersion(ctx); err != nil || version == 0 {
			return cerr
		}
	}
	if version != schemaVersion {
		return fmt.Errorf("the database's fix2 tables are version %d, this store knows version %d", version, schemaVersion)
	}
	return nil
}

// schemaVersion returns the version of the fix2 tables of the database, 0 if
// it has none.
func (s *Store) schemaVersion(ctx context.Context) (version int, err error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, "SELECT to_regclass('fix2_schema') IS NOT NULL").Scan(&exists); err != nil || !exists {
		return 0, err
	}
	err = s.pool.QueryRow(ctx, "SELECT version FROM fix2_schema WHERE id = 1").Scan(&version)
	return version, err
}

// refused reports whether err is the server's answer that it did not run a
// statement, on a connection it carries on with. Any other error leaves the
// outcome of a statement sent unknown: one ending the connection may follow
// a commit.
func refused(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.SeverityUnlocalized != "FATAL" && pgErr.SeverityUnlocalized != "PANIC"
}

// write runs query, one of the writes above, with the session's row and args
// as its arguments. Once it returns nil, the query was committed, once; an
// error other than store.ErrUnknownOutcome, and it was not and will not be.
// A ctx done before it starts stops it; once started, it is not interrupted,
// which would leave its outcome to settle. The caller holds wmu.
func (s *Store) write(ctx context.Context, query string, args ...any) error {
	for try := 1; ; try++ {
		applied, err := s.tryWrite(ctx, query, args)
		if err != nil {
			if try < tries && !refused(err) && !errors.Is(err, errNotSent) && !errors.Is(err, store.ErrUnknownOutcome) && !errors.Is(err, store.ErrSeqMismatch) {
				continue
			}
			return err
		}
		if !applied {
			return errConflict
		}
		s.mu.Lock()
		s.revision++
		s.mu.Unlock()
		return nil
	}
}

// errNotSent reports a write that got no connection.
var errNotSent = errors.New("postgres: connecting")

// tryWrite runs a write on one connection. It returns whether it found the
// session's row as the store left it, and so was committed; or an error, and
// it was not, unless it is store.ErrUnknownOutcome.
func (s *Store) tryWrite(ctx context.Context, query string, args []any) (applied bool, err error) {
	actx, cancel := context.WithDeadline(ctx, s.deadline)
	defer cancel()
	conn, err := s.pool.Acquire(actx)
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("%w: %w", errNotSent, ctx.Err())
		}
		return false, fmt.Errorf("%w: %v", errNotSent, err)
	}
	tag, err := conn.Exec(context.WithoutCancel(ctx), query, append([]any{s.sessionID, s.fence, s.revision}, args...)...)
	conn.Release() // settle may need it
	switch {
	case err == nil:
		return tag.RowsAffected() == 1, nil
	case refused(err):
		if pgErr, _ := errors.AsType[*pgconn.PgError](err); pgErr.Code == "23505" { // unique_violation
			return false, errConflict
		}
		return false, fmt.Errorf("postgres: writing: %w", err)
	case pgconn.SafeToRetry(err):
		return false, fmt.Errorf("postgres: writing: %w", err) // nothing was sent
	}
	r, serr := s.settle(context.Background(), err)
	switch {
	case errors.Is(serr, store.ErrSeqMismatch):
		return false, serr
	case serr != nil:
		return false, fmt.Errorf("%w: %w", store.ErrUnknownOutcome, serr)
	case r.revision == s.revision+1:
		return true, nil
	}
	return false, fmt.Errorf("postgres: writing: %w", err)
}

// row is a session's row, but for its fence.
type row struct {
	revision int64
	state    store.State
	first    uint64
}

// settle returns the session's row once the write that failed with cause can
// change it no more: at the store's revision if it was not committed, at the
// next one if it was. It changes the fence of the row: that waits for the
// write if the server is still running it, and keeps it from being committed
// later if the server has yet to. If it cannot before ctx is done, the write
// stays to be settled (see resume).
func (s *Store) settle(ctx context.Context, cause error) (r row, err error) {
	ctx, cancel := context.WithDeadline(ctx, s.deadline)
	defer cancel()
	if s.settling == 0 {
		s.mu.Lock()
		s.settling = rand.Int64() | 1
		s.mu.Unlock()
	}
	for wait := 10 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		// $3: an earlier try may have been committed.
		err = s.pool.QueryRow(ctx, `UPDATE fix2_sessions SET fence = $3 WHERE session_id = $1 AND fence IN ($2, $3)
			RETURNING revision, generation, next_sender, next_target, first_seq, created_at, window_id`,
			s.sessionID, s.fence, s.settling).Scan(
			&r.revision, &r.state.Generation, &r.state.NextSender, &r.state.NextTarget, &r.first, &r.state.CreatedAt, &r.state.WindowID)
		if err == nil {
			break
		}
		if errors.Is(err, pgx.ErrNoRows) {
			// Taken over, before the write or after it.
			return r, s.fail(fmt.Errorf("%w: %w", store.ErrUnknownOutcome, errConflict))
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("postgres: settling a write that failed (%v): %v", cause, err)
		case <-time.After(wait):
		}
	}
	if r.revision != s.revision && r.revision != s.revision+1 {
		return r, s.fail(errConflict) // the server lost commits, the write with them
	}
	s.mu.Lock()
	s.fence, s.settling = s.settling, 0
	s.mu.Unlock()
	return r, nil
}

// resume settles the write whose outcome is unknown, if there is one, and
// takes the session's state from the database, whichever it was. If it fails,
// the call it is for wrote nothing.
func (s *Store) resume(ctx context.Context) error {
	if s.settling == 0 {
		return nil
	}
	s.mu.RLock()
	err := s.failed
	if s.closed {
		err = store.ErrClosed
	}
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	r, err := s.settle(ctx, errors.New("in an earlier call"))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// What a Truncate deleted is not known: no further than before it, or
	// than first, which a Reset may have brought back to 1, is safe.
	s.revision, s.state, s.first, s.deleted = r.revision, r.state, r.first, min(s.deleted, r.first)
	return nil
}

// fail makes every call from now on fail with err.
func (s *Store) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = err
	return err
}

// retry runs fn, which changes nothing it cannot do again, until it gets an
// answer from the server, a few times at most.
func retry(ctx context.Context, fn func() error) error {
	for try := 1; ; try++ {
		err := fn()
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case try == tries, refused(err), errors.Is(err, pgx.ErrNoRows), errors.Is(err, store.ErrGenerationGone), errors.Is(err, store.ErrSeqMismatch):
			return err
		}
	}
}

// check returns an error if the store cannot act on generation gen. The
// caller holds mu.
func (s *Store) check(gen uint64) error {
	switch {
	case s.closed:
		return store.ErrClosed
	case !s.opened:
		return errors.New("postgres: not opened")
	case s.failed != nil:
		return s.failed
	case gen != s.state.Generation:
		return goneError(gen, s.state.Generation)
	}
	return nil
}

func goneError(gen, current uint64) error {
	return fmt.Errorf("%w: generation %d, current is %d", store.ErrGenerationGone, gen, current)
}

// current returns an error if gen is not the current generation.
func (s *Store) current(gen uint64) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.check(gen)
}

// lockWrites takes wmu, with no write left to settle. The caller releases it
// if it returns nil.
func (s *Store) lockWrites(ctx context.Context) error {
	deadline := time.Now().Add(s.patience)
	if err := lock(ctx, s.wmu); err != nil {
		return err
	}
	s.deadline = deadline
	if err := s.resume(ctx); err != nil {
		unlock(s.wmu)
		return err
	}
	return nil
}

// begin is lockWrites for a write to generation gen.
func (s *Store) begin(ctx context.Context, gen uint64) error {
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	if err := cmp.Or(s.current(gen), ctx.Err()); err != nil {
		unlock(s.wmu)
		return err
	}
	return nil
}

// Append implements store.Store.
func (s *Store) Append(ctx context.Context, gen, seq uint64, raw []byte) error {
	if err := s.begin(ctx, gen); err != nil {
		return err
	}
	defer unlock(s.wmu)
	switch next := s.state.NextSender; {
	case seq < next:
		return s.appended(ctx, seq, raw)
	case seq > next:
		return fmt.Errorf("%w: appending %d, next is %d", store.ErrSeqMismatch, seq, next)
	}
	if raw == nil {
		raw = []byte{} // not NULL
	}
	if err := s.write(ctx, appendQuery, seq, raw); err != nil {
		return err
	}
	s.mu.Lock()
	s.state.NextSender = seq + 1
	s.mu.Unlock()
	return nil
}

// appended returns nil if the message seq, already appended, is raw: a retry
// of an Append that succeeded. A message truncated away cannot be compared.
func (s *Store) appended(ctx context.Context, seq uint64, raw []byte) error {
	if seq < s.first {
		return nil
	}
	var stored []byte
	err := retry(ctx, func() error {
		return s.pool.QueryRow(ctx, "SELECT raw FROM fix2_messages WHERE session_id = $1 AND seq = $2", s.sessionID, seq).Scan(&stored)
	})
	switch {
	case err == nil && bytes.Equal(stored, raw):
		return nil
	case err == nil, errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%w: message %d is already stored", store.ErrSeqMismatch, seq)
	}
	return fmt.Errorf("postgres: reading message %d: %w", seq, err)
}

// SetNextTarget implements store.Store.
func (s *Store) SetNextTarget(ctx context.Context, gen, next uint64) error {
	if err := s.begin(ctx, gen); err != nil {
		return err
	}
	defer unlock(s.wmu)
	if err := s.write(ctx, setNextTargetQuery, next); err != nil {
		return err
	}
	s.mu.Lock()
	s.state.NextTarget = next
	s.mu.Unlock()
	return nil
}

// SetNextSender implements store.Store. The numbers skipped are recorded
// as one range.
func (s *Store) SetNextSender(ctx context.Context, gen, next uint64) error {
	if err := s.begin(ctx, gen); err != nil {
		return err
	}
	defer unlock(s.wmu)
	switch cur := s.state.NextSender; {
	case next < cur:
		return fmt.Errorf("%w: NextSender %d after %d", store.ErrBackwards, next, cur)
	case next == cur:
		return nil
	}
	if err := s.write(ctx, setNextSenderQuery, next, s.state.NextSender); err != nil {
		return err
	}
	s.mu.Lock()
	s.state.NextSender = next
	s.mu.Unlock()
	return nil
}

// Reset implements store.Store. The messages of the previous generation are
// deleted. createdAt is kept to the microsecond, as PostgreSQL does.
func (s *Store) Reset(ctx context.Context, expectGen uint64, createdAt time.Time, windowID string) error {
	if err := s.lockWrites(ctx); err != nil {
		return err
	}
	defer unlock(s.wmu)
	switch err := s.current(expectGen + 1); {
	case err == nil:
		return nil // already done
	case !errors.Is(err, store.ErrGenerationGone):
		return err
	case s.state.Generation != expectGen:
		return fmt.Errorf("%w: resetting generation %d, current is %d", store.ErrGenerationGone, expectGen, s.state.Generation)
	}
	createdAt = createdAt.Truncate(time.Microsecond)
	if err := s.write(ctx, resetQuery, createdAt, windowID); err != nil {
		return err
	}
	s.mu.Lock()
	s.state = store.State{Generation: expectGen + 1, NextSender: 1, NextTarget: 1, CreatedAt: createdAt, WindowID: windowID}
	s.first, s.deleted = 1, 1
	s.mu.Unlock()
	return nil
}

// Truncate implements store.Truncater. A Range already started keeps seeing
// the messages: they are deleted by a Truncate after it.
func (s *Store) Truncate(ctx context.Context, gen, before uint64) error {
	if err := lock(ctx, s.tmu); err != nil {
		return err
	}
	defer unlock(s.tmu)
	if err := s.begin(ctx, gen); err != nil {
		return err
	}
	defer unlock(s.wmu)
	first := max(s.first, min(before, s.state.NextSender))
	deleteBefore := first
	s.mu.RLock()
	for p := range s.pins {
		// A Range of an earlier generation reads nothing more.
		if p.gen == gen {
			deleteBefore = min(deleteBefore, p.seq)
		}
	}
	s.mu.RUnlock()
	deleteBefore = max(deleteBefore, s.deleted)
	if first == s.first && deleteBefore == s.deleted {
		return nil
	}
	if err := s.write(ctx, truncateQuery, first, s.deleted, deleteBefore); err != nil {
		return err
	}
	s.mu.Lock()
	s.first, s.deleted = first, deleteBefore
	s.mu.Unlock()
	return nil
}

// Sync implements store.Syncer. Its commit makes every commit before it
// durable too, the messages up to upToSeq and whatever else. If nothing was
// committed since the last one, it only checks that the database still holds
// it, and that no other store took the session over. Writes do not wait for it. One that fails wrote nothing the
// store counts on, and can be done again.
func (s *Store) Sync(ctx context.Context, gen, _ uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	err, revision, synced := s.check(gen), s.revision, s.synced
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	if revision <= synced {
		_, dbRevision, err := s.reread(ctx)
		if err == nil && dbRevision < revision {
			return errConflict // lost since, by a failover
		}
		return err
	}
	var tag pgconn.CommandTag
	if err := retry(ctx, func() (err error) {
		tag, err = s.pool.Exec(ctx, syncQuery, s.sessionID, s.opener, revision)
		return err
	}); err != nil {
		return fmt.Errorf("postgres: making messages durable: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errConflict
	}
	s.mu.Lock()
	s.synced = max(s.synced, revision)
	s.mu.Unlock()
	return nil
}

// reread returns the session's generation and revision in the database, with
// an error if another store took the session over.
func (s *Store) reread(ctx context.Context) (gen uint64, revision int64, err error) {
	var opener int64
	if err := retry(ctx, func() error {
		return s.pool.QueryRow(ctx, "SELECT generation, revision, opener FROM fix2_sessions WHERE session_id = $1", s.sessionID).Scan(&gen, &revision, &opener)
	}); err != nil {
		return 0, 0, fmt.Errorf("postgres: reading session %q: %w", s.key, err)
	}
	if opener != s.opener {
		return gen, revision, errConflict
	}
	return gen, revision, nil
}

// unchanged returns an error if gen, which a Range read, is not the current
// generation, or if another store took the session over, which may have
// deleted what the Range was to read.
func (s *Store) unchanged(gen, dbGen uint64, dbOpener int64) error {
	switch {
	case dbGen != gen:
		return goneError(gen, dbGen)
	case dbOpener != s.opener:
		return errConflict
	}
	return nil
}

// Range implements store.Store. It reads the messages a chunk at a time
// (rangeChunkRows or rangeChunkBytes), each in one query: neither a
// connection nor a snapshot, which would hold back the server's vacuum, is
// held while fn runs, however long a resend to a slow counterparty takes.
// The snapshot it reports is NextSender and first_seq read when it starts,
// and the messages Truncate keeps for it (see pin). It checks the generation
// against the store's before each message, and against the database's, with
// the session not being taken over, with each chunk and before it returns.
func (s *Store) Range(ctx context.Context, gen, begin, end uint64, fn func(seq uint64, raw []byte, hole store.Hole) error) error {
	if err := s.current(gen); err != nil {
		return err
	}
	begin = max(begin, 1)
	// Pinned before the snapshot is read: a Truncate is either in it, or
	// deletes nothing this Range reads.
	unpin, err := s.pin(ctx, gen, begin)
	if err != nil {
		return err
	}
	defer unpin()
	// A Truncate whose outcome is unknown may still delete messages, not
	// knowing of this pin.
	s.mu.RLock()
	settling := s.settling != 0
	s.mu.RUnlock()
	if settling {
		if err := s.lockWrites(ctx); err != nil {
			return err
		}
		unlock(s.wmu)
	}
	var dbGen, next, first uint64
	var dbOpener int64
	if err := retry(ctx, func() error {
		return s.pool.QueryRow(ctx, "SELECT generation, opener, next_sender, first_seq FROM fix2_sessions WHERE session_id = $1", s.sessionID).Scan(&dbGen, &dbOpener, &next, &first)
	}); err != nil {
		return fmt.Errorf("postgres: reading session %q: %w", s.key, err)
	}
	if err := s.unchanged(gen, dbGen, dbOpener); err != nil {
		return err
	}
	if end = min(end, next-1); begin > end {
		return s.current(gen)
	}
	// A Reset may delete them before they are read: the generation, read
	// with each chunk after them, tells.
	skipped, err := s.skipped(ctx, begin, end)
	if err != nil {
		return err
	}
	var c chunk
	for seq := begin; seq <= end; {
		hi, ri := end, 0 // ri: the row of c.rows seq may be
		c.rows = c.rows[:0]
		// Those below first, a Truncate deferred may have left, are not read.
		if lo := max(seq, first); lo <= end {
			if err := s.read(ctx, gen, lo, end, &c); err != nil {
				return err
			}
			if len(c.rows) == rangeChunkRows || len(c.buf) >= rangeChunkBytes {
				// Read on from the message after the chunk's last.
				hi = c.rows[len(c.rows)-1].seq
			}
		}
		for ; seq <= hi; seq++ {
			if err := cmp.Or(ctx.Err(), s.current(gen)); err != nil {
				return err
			}
			for len(skipped) > 0 && skipped[0].Last < seq {
				skipped = skipped[1:]
			}
			var err error
			switch {
			case seq < first:
				err = fn(seq, nil, store.HoleRetention)
			case ri < len(c.rows) && c.rows[ri].seq == seq:
				r := c.rows[ri]
				err = fn(seq, c.buf[r.start:r.end:r.end], store.HoleNone)
				ri++
			case len(skipped) > 0 && skipped[0].First <= seq:
				err = fn(seq, nil, store.HoleNotStored)
			default:
				err = fn(seq, nil, store.HoleMissing)
			}
			if err != nil {
				return err
			}
		}
	}
	// A callback, or another store meanwhile, may have reset the session.
	if err := s.current(gen); err != nil {
		return err
	}
	dbGen, _, err = s.reread(ctx)
	if dbGen != 0 && dbGen != gen {
		return goneError(gen, dbGen)
	}
	return err
}

// chunk is messages a Range read, in order, each at buf[start:end].
type chunk struct {
	rows []chunkRow
	buf  []byte
}

type chunkRow struct {
	seq        uint64
	start, end int
}

// read reads the first messages from lo to end into c.
func (s *Store) read(ctx context.Context, gen, lo, end uint64, c *chunk) error {
	err := retry(ctx, func() error {
		c.rows, c.buf = c.rows[:0], c.buf[:0]
		rows, err := s.pool.Query(ctx, chunkQuery, s.sessionID, lo, end, rangeChunkRows, rangeChunkBytes)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var dbGen uint64
			var dbOpener int64
			var seq pgtype.Int8
			var raw pgtype.DriverBytes // valid until the next row
			if err := rows.Scan(&dbGen, &dbOpener, &seq, &raw); err != nil {
				return err
			}
			if err := s.unchanged(gen, dbGen, dbOpener); err != nil {
				return err
			}
			if !seq.Valid {
				break // no message
			}
			start := len(c.buf)
			c.buf = append(c.buf, raw...)
			c.rows = append(c.rows, chunkRow{seq: uint64(seq.Int64), start: start, end: len(c.buf)})
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil && !errors.Is(err, store.ErrGenerationGone) && !errors.Is(err, store.ErrSeqMismatch) {
		return fmt.Errorf("postgres: reading messages %d to %d: %w", lo, end, err)
	}
	return err
}

// span is a range of sequence numbers SetNextSender skipped.
type span struct{ First, Last uint64 }

// skipped returns the spans that overlap begin..end, in order.
func (s *Store) skipped(ctx context.Context, begin, end uint64) (spans []span, err error) {
	err = retry(ctx, func() error {
		rows, err := s.pool.Query(ctx, "SELECT first_seq, last_seq FROM fix2_skipped WHERE session_id = $1 AND last_seq >= $2 AND first_seq <= $3 ORDER BY first_seq", s.sessionID, begin, end)
		if err != nil {
			return err
		}
		spans, err = pgx.CollectRows(rows, pgx.RowToStructByPos[span])
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: reading the numbers skipped: %w", err)
	}
	return spans, nil
}

// pin keeps Truncate from deleting the messages of generation gen from seq
// on until the returned function is called. It waits for a Truncate
// running, not for another write.
func (s *Store) pin(ctx context.Context, gen, seq uint64) (func(), error) {
	if err := lock(ctx, s.tmu); err != nil {
		return nil, err
	}
	defer unlock(s.tmu)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pins == nil {
		s.pins = make(map[pinned]int)
	}
	p := pinned{gen, seq}
	s.pins[p]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pins[p]--; s.pins[p] == 0 {
			delete(s.pins, p)
		}
	}, nil
}

// Close implements store.Store. It waits for a write running to finish, and
// leaves the pool open.
func (s *Store) Close() error {
	s.wmu <- struct{}{}
	defer unlock(s.wmu)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
