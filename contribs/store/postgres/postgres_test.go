package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sylr/fix2/fix/session/store"
	"github.com/sylr/fix2/fix/session/store/storetest"
)

// Sessions share a database, and do not see each other's messages; one
// connection is enough, none being held while a Range callback runs.
func TestConformance(t *testing.T) {
	for _, conns := range []int32{1, 4} {
		t.Run(fmt.Sprintf("MaxConns=%d", conns), func(t *testing.T) {
			t.Parallel()
			pool := newPool(t, newDatabase(t), maxConns(conns))
			n := 0
			storetest.Run(t, func(*testing.T) store.Store {
				n++
				return New(pool, fmt.Sprintf("session %d", n))
			})
		})
	}
}

func open(t testing.TB, pool *pgxpool.Pool, key string) (*Store, store.State) {
	t.Helper()
	s := New(pool, key)
	t.Cleanup(func() { s.Close() })
	st, err := s.Open(context.Background())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, st
}

func appendN(t testing.TB, s *Store, gen, begin, end uint64) {
	t.Helper()
	for seq := begin; seq <= end; seq++ {
		if err := s.Append(context.Background(), gen, seq, fmt.Appendf(nil, "m%d", seq)); err != nil {
			t.Fatalf("Append %d: %v", seq, err)
		}
	}
}

type record struct {
	seq  uint64
	raw  string
	hole store.Hole
}

func collect(t *testing.T, s store.Store, gen, begin, end uint64) []record {
	t.Helper()
	var out []record
	err := s.Range(context.Background(), gen, begin, end, func(seq uint64, raw []byte, hole store.Hole) error {
		out = append(out, record{seq, string(raw), hole})
		return nil
	})
	if err != nil {
		t.Fatalf("Range %d..%d: %v", begin, end, err)
	}
	return out
}

func checkRecords(t *testing.T, got, want []record) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("Range = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Range[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func count(t *testing.T, pool *pgxpool.Pool, query string, args ...any) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// What a store wrote is there once opened again.
func TestReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	s, st := open(t, pool, "S")
	g := st.Generation
	appendN(t, s, g, 1, 6)
	if err := s.SetNextSender(ctx, g, 10); err != nil {
		t.Fatal(err)
	}
	appendN(t, s, g, 10, 10)
	if err := s.Truncate(ctx, g, 3); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNextTarget(ctx, g, 42); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, st2 := open(t, pool, "S")
	if st2.Generation != g || st2.NextSender != 11 || st2.NextTarget != 42 || !st2.CreatedAt.Equal(st.CreatedAt) {
		t.Errorf("state reopened = %+v, want generation %d, NextSender 11, NextTarget 42, CreatedAt %v", st2, g, st.CreatedAt)
	}
	checkRecords(t, collect(t, s, g, 1, 10), []record{
		{1, "", store.HoleRetention}, {2, "", store.HoleRetention},
		{3, "m3", store.HoleNone}, {4, "m4", store.HoleNone}, {5, "m5", store.HoleNone}, {6, "m6", store.HoleNone},
		{7, "", store.HoleNotStored}, {8, "", store.HoleNotStored}, {9, "", store.HoleNotStored},
		{10, "m10", store.HoleNone},
	})
	// Retries of Appends made before the restart still succeed.
	appendN(t, s, g, 1, 1)
	appendN(t, s, g, 4, 4)
	if err := s.Append(ctx, g, 8, []byte("m8")); !errors.Is(err, store.ErrSeqMismatch) {
		t.Errorf("Append over a skipped number: err = %v, want ErrSeqMismatch", err)
	}
	// Finer than PostgreSQL keeps: the state is the same before and after.
	at := time.Date(2026, 10, 12, 17, 0, 0, 123456789, time.FixedZone("CEST", 2*3600))
	if err := s.Reset(ctx, g, at, "w2"); err != nil {
		t.Fatal(err)
	}
	st3, err := s.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, st4 := open(t, pool, "S")
	if st4.Generation != g+1 || st4.NextSender != 1 || st4.NextTarget != 1 || !st4.CreatedAt.Equal(st3.CreatedAt) || st4.WindowID != "w2" {
		t.Errorf("state reopened after a Reset = %+v, want %+v", st4, st3)
	}
	if n := count(t, pool, "SELECT count(*) FROM fix2_messages"); n != 0 {
		t.Errorf("%d messages left after a Reset", n)
	}
}

// A message gone from the database is reported missing, not gap-filled; an
// empty one is not.
func TestMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	s, st := open(t, pool, "S")
	appendN(t, s, st.Generation, 1, 2)
	for range 2 { // appended, then retried
		if err := s.Append(ctx, st.Generation, 3, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, "DELETE FROM fix2_messages WHERE seq = 2"); err != nil {
		t.Fatal(err)
	}
	checkRecords(t, collect(t, s, st.Generation, 1, 3), []record{
		{1, "m1", store.HoleNone}, {2, "", store.HoleMissing}, {3, "", store.HoleNone},
	})
}

func ignore(uint64, []byte, store.Hole) error { return nil }

// A store opening a session takes it over: nothing the one before does
// changes it any more.
func TestTakeOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	a, st := open(t, pool, "S")
	g := st.Generation
	appendN(t, a, g, 1, 5)
	if err := a.Sync(ctx, g, 5); err != nil { // nothing left for the next one
		t.Fatal(err)
	}
	b, stb := open(t, pool, "S")
	if stb.NextSender != 6 {
		t.Errorf("NextSender taken over = %d, want 6", stb.NextSender)
	}
	for what, call := range map[string]func() error{
		"Append":        func() error { return a.Append(ctx, g, 6, []byte("from a")) },
		"SetNextTarget": func() error { return a.SetNextTarget(ctx, g, 9) },
		"SetNextSender": func() error { return a.SetNextSender(ctx, g, 9) },
		"Truncate":      func() error { return a.Truncate(ctx, g, 4) },
		"Reset":         func() error { return a.Reset(ctx, g, time.Now(), "") },
		"Sync":          func() error { return a.Sync(ctx, g, 5) },
		"Range":         func() error { return a.Range(ctx, g, 1, 5, ignore) },
	} {
		if err := call(); !errors.Is(err, store.ErrSeqMismatch) {
			t.Errorf("%s of a store taken over: err = %v, want ErrSeqMismatch", what, err)
		}
	}
	appendN(t, b, g, 6, 6)
	if got := collect(t, b, g, 1, 10); len(got) != 6 || got[0].raw != "m1" || got[5].raw != "m6" {
		t.Errorf("messages = %v, want m1 to m6", got)
	}
}

// A Sync flushes the server's log up to what was committed, though the
// server is configured to wait for nothing.
func TestSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv := ownServer(t) // nothing else flushes its log
	pool := newPool(t, srv.newDatabase(t))
	s, st := open(t, pool, "S")
	g := st.Generation
	flushed := func(lsn string) bool {
		t.Helper()
		return count(t, pool, "SELECT (pg_current_wal_flush_lsn() >= $1::text::pg_lsn)::int", lsn) == 1
	}
	waited := 0 // Appends that left the flush to Sync
	syncs := func() int { t.Helper(); return count(t, pool, "SELECT syncs FROM fix2_syncs") }
	for seq := uint64(1); seq <= 10; seq++ {
		appendN(t, s, g, seq, seq)
		var lsn string
		if err := pool.QueryRow(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&lsn); err != nil {
			t.Fatal(err)
		}
		if !flushed(lsn) {
			waited++
		}
		if err := s.Sync(ctx, g, seq); err != nil {
			t.Fatal(err)
		}
		if !flushed(lsn) {
			t.Fatalf("message %d synced, not flushed", seq)
		}
	}
	if waited == 0 {
		t.Error("every Append was flushed before its Sync")
	}
	before := syncs()
	if err := s.Sync(ctx, g, 10); err != nil || syncs() != before {
		t.Errorf("Sync with nothing committed since the last one flushed again (%v)", err)
	}
	// As a failover to a standby lagging behind leaves it.
	if _, err := pool.Exec(ctx, "UPDATE fix2_sessions SET revision = revision - 1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx, g, 10); !errors.Is(err, store.ErrSeqMismatch) {
		t.Errorf("Sync of messages synced, then lost: %v, want ErrSeqMismatch", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE fix2_sessions SET revision = revision + 1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNextTarget(ctx, g, 9); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx, g, 10); err != nil || syncs() != before+1 {
		t.Errorf("Sync after SetNextTarget flushed nothing (%v)", err)
	}
	if err := s.Sync(ctx, g+1, 3); !errors.Is(err, store.ErrGenerationGone) {
		t.Errorf("Sync of another generation: err = %v, want ErrGenerationGone", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Append(cctx, g, 11, []byte("m")); !errors.Is(err, context.Canceled) {
		t.Errorf("Append with its context done: err = %v, want context.Canceled", err)
	}
	s.Close()
	if err := s.Sync(ctx, g, 3); !errors.Is(err, store.ErrClosed) {
		t.Errorf("Sync after Close: err = %v, want ErrClosed", err)
	}
}

// waitForLock waits until a query on the database waits for a lock.
func waitForLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); count(t, pool, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no query waits for a lock")
		}
		time.Sleep(time.Millisecond)
	}
}

// A Sync waiting for the server holds back no write, and gives up when its
// ctx is done, to be done again.
func TestSyncHoldsBackNoWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t), maxConns(4))
	s, st := open(t, pool, "S")
	appendN(t, s, st.Generation, 1, 1)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT FROM fix2_syncs FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	synced := make(chan error, 1)
	go func() { synced <- s.Sync(sctx, st.Generation, 1) }()
	waitForLock(t, pool)
	appended := make(chan struct{})
	go func() { defer close(appended); appendN(t, s, st.Generation, 2, 20) }()
	select {
	case <-appended:
	case <-time.After(10 * time.Second):
		t.Fatal("Append waited for the Sync")
	}
	select {
	case err := <-synced:
		t.Fatalf("Sync did not wait: %v", err)
	default:
	}
	cancel()
	if err := <-synced; !errors.Is(err, context.Canceled) {
		t.Errorf("Sync cancelled: %v", err)
	}
	_ = tx.Rollback(ctx)
	if err := s.Sync(ctx, st.Generation, 20); err != nil {
		t.Errorf("Sync after one cancelled: %v", err)
	}
}

// A Sync that waited for another store to open the session fails.
func TestSyncAcrossTakeOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	s, st := open(t, pool, "S")
	appendN(t, s, st.Generation, 1, 1)
	tx, err := pool.Begin(ctx) // as Open does
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE fix2_syncs SET opener = 1"); err != nil {
		t.Fatal(err)
	}
	synced := make(chan error, 1)
	go func() { synced <- s.Sync(ctx, st.Generation, 1) }()
	waitForLock(t, pool)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-synced; !errors.Is(err, store.ErrSeqMismatch) {
		t.Errorf("Sync: %v, want ErrSeqMismatch", err)
	}
	// A store opening the session changes the opener the Sync checks.
	b, _ := open(t, pool, "S")
	if err := b.Sync(ctx, st.Generation, 1); err != nil {
		t.Errorf("Sync of the store that took over: %v", err)
	}
}

// An outage longer than the store waits leaves the outcome of a write
// unknown: the calls after it fail with nothing written, which keeps the
// session reconnecting, and the first once it ends settles it.
func TestLongOutage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, lose := range map[string]func(*faultyNet){
		"write": func(f *faultyNet) { f.loseWrite.Store(true) },
		"reply": func(f *faultyNet) { f.loseReply.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var f faultyNet
			s, st := open(t, newPool(t, newDatabase(t), f.dial, maxConns(1)), "S")
			g := st.Generation
			appendN(t, s, g, 1, 3)
			outage := func(what string, fn func() error) {
				t.Helper()
				lose(&f)
				f.down.Store(true)
				s.patience = 50 * time.Millisecond
				if err := fn(); !errors.Is(err, store.ErrUnknownOutcome) || errors.Is(err, store.ErrSeqMismatch) {
					t.Errorf("%s as the network goes down: %v, want ErrUnknownOutcome", what, err)
				}
				for range 2 {
					if err := s.SetNextTarget(ctx, g, 8); err == nil || errors.Is(err, store.ErrUnknownOutcome) || errors.Is(err, store.ErrSeqMismatch) {
						t.Errorf("SetNextTarget while the network is down: %v, want a failure with nothing in doubt", err)
					}
				}
				f.down.Store(false)
				s.patience = writeTimeout
			}
			outage("SetNextTarget", func() error { return s.SetNextTarget(ctx, g, 7) })
			if err := s.SetNextTarget(ctx, g, 8); err != nil {
				t.Errorf("SetNextTarget after the outage: %v", err)
			}
			outage("Truncate", func() error { return s.Truncate(ctx, g, 3) })
			if err := s.Truncate(ctx, g, 3); err != nil {
				t.Errorf("Truncate after the outage: %v", err)
			}
			outage("Append", func() error { return s.Append(ctx, g, 4, []byte("m4")) })
			st, err := s.Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := uint64(4)
			if name == "reply" {
				want = 5
			}
			if st.NextSender != want || st.NextTarget != 8 {
				t.Errorf("state after the outages = %+v, want NextSender %d, NextTarget 8", st, want)
			}
			appendN(t, s, g, 4, 5) // a retry, if it was committed
			if err := s.Sync(ctx, g, 5); err != nil {
				t.Error(err)
			}
			checkRecords(t, collect(t, s, g, 1, 5), []record{
				{1, "", store.HoleRetention}, {2, "", store.HoleRetention},
				{3, "m3", store.HoleNone}, {4, "m4", store.HoleNone}, {5, "m5", store.HoleNone},
			})
		})
	}
}

// A Truncate the server is still running, its connection lost and the store
// having given up on it, deletes nothing from under a Range started since.
func TestRangeAfterUnsettledTruncate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := newDatabase(t)
	var f faultyNet
	s, st := open(t, newPool(t, url, f.dial), "S")
	g := st.Generation
	const n = 1200 // several chunks
	appendN(t, s, g, 1, n)
	tx, err := newPool(t, url).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT FROM fix2_sessions FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	s.patience = 200 * time.Millisecond
	f.hangUp.Store(true)
	f.down.Store(true) // pgx cannot have the server cancel it either
	if err := s.Truncate(ctx, g, n+1); !errors.Is(err, store.ErrUnknownOutcome) {
		t.Fatalf("Truncate: %v, want ErrUnknownOutcome", err)
	}
	f.down.Store(false)
	s.patience = writeTimeout
	started := make(chan struct{})
	ranged := make(chan error, 1)
	go func() {
		ranged <- s.Range(ctx, g, 1, n, func(seq uint64, _ []byte, hole store.Hole) error {
			if seq == 1 {
				close(started)
				time.Sleep(300 * time.Millisecond) // for the Truncate to be committed
			}
			if hole == store.HoleMissing {
				return fmt.Errorf("message %d missing", seq)
			}
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(300 * time.Millisecond):
	}
	_ = tx.Rollback(ctx)
	if err := <-ranged; err != nil {
		t.Error(err)
	}
}

// The time a write waits for the one before it counts in what it waits in
// all: the session's lock is held meanwhile.
func TestWriteTimeoutCoversTheCall(t *testing.T) {
	t.Parallel()
	s, st := open(t, newPool(t, newDatabase(t)), "S")
	s.patience = 50 * time.Millisecond
	s.wmu <- struct{}{}
	time.AfterFunc(100*time.Millisecond, func() { unlock(s.wmu) })
	if err := s.Append(context.Background(), st.Generation, 1, []byte("m1")); !errors.Is(err, errNotSent) {
		t.Errorf("Append: %v, want it to have waited long enough", err)
	}
	s.patience = writeTimeout
	appendN(t, s, st.Generation, 1, 1)
}

// A newer schema is refused.
func TestSchemaVersion(t *testing.T) {
	t.Parallel()
	pool := newPool(t, newDatabase(t))
	open(t, pool, "S")
	if _, err := pool.Exec(context.Background(), "UPDATE fix2_schema SET version = 99"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(pool, "S").Open(context.Background()); err == nil || !strings.Contains(err.Error(), "version 99") {
		t.Errorf("Open of a database with a newer schema: %v, want version 99 refused", err)
	}
}

// Stores opening an empty database together all get their tables.
func TestOpenTogether(t *testing.T) {
	t.Parallel()
	pool := newPool(t, newDatabase(t), maxConns(8))
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if _, err := New(pool, fmt.Sprint("S", i%8)).Open(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := count(t, pool, "SELECT count(*) FROM fix2_sessions"); n != 8 {
		t.Errorf("%d sessions, want 8", n)
	}
}

// A role that may not create tables uses those there are.
func TestUnprivilegedRole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := newDatabase(t)
	pool := newPool(t, url)
	open(t, pool, "other")
	role := fmt.Sprint("app", databases.Add(1))
	for _, q := range []string{
		"CREATE ROLE " + role,
		"GRANT SELECT ON fix2_schema TO " + role,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON fix2_sessions, fix2_messages, fix2_skipped, fix2_syncs TO " + role,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s, st := open(t, newPool(t, url, func(c *pgxpool.Config) { c.ConnConfig.RuntimeParams["role"] = role }), "S")
	appendN(t, s, st.Generation, 1, 3)
	if err := errors.Join(s.Sync(ctx, st.Generation, 3), s.Truncate(ctx, st.Generation, 2), s.Reset(ctx, st.Generation, time.Now(), "")); err != nil {
		t.Error(err)
	}
}

// Messages, numbers skipped and truncated ones are told apart across the
// chunks a Range reads, bounded by rows or by bytes.
func TestRangeChunks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := open(t, newPool(t, newDatabase(t)), "S")
	g := st.Generation
	big := strings.Repeat("0123456789abcdef", 300<<10/16)
	want := func(seq uint64) record {
		switch {
		case seq <= 100:
			return record{seq: seq, hole: store.HoleRetention}
		case seq > 700 && seq <= 1300:
			return record{seq: seq, hole: store.HoleNotStored}
		case seq > 2100:
			return record{seq: seq, raw: fmt.Sprint(big, seq)}
		}
		return record{seq: seq, raw: fmt.Sprint("m", seq)}
	}
	appendN(t, s, g, 1, 700)
	if err := s.SetNextSender(ctx, g, 1301); err != nil {
		t.Fatal(err)
	}
	appendN(t, s, g, 1301, 2100)
	const n = 2110
	for seq := uint64(2101); seq <= n; seq++ {
		if err := s.Append(ctx, g, seq, []byte(want(seq).raw)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Truncate(ctx, g, 101); err != nil {
		t.Fatal(err)
	}
	got := collect(t, s, g, 1, n)
	if len(got) != n {
		t.Fatalf("Range: %d records, want %d", len(got), n)
	}
	for i, r := range got {
		if r != want(uint64(i+1)) {
			t.Fatalf("record %d: seq %d, %d bytes, %v", i+1, r.seq, len(r.raw), r.hole)
		}
	}
	var c chunk
	if err := s.read(ctx, g, 2101, n, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.rows) != 4 { // 4 × 300 KiB passes 1 MiB
		t.Errorf("a chunk of %d messages of 300 KiB, want 4", len(c.rows))
	}
}

// A Range keeps its snapshot across a Truncate its callback makes, in the
// chunks it reads after it too; the messages kept for it are deleted by the
// next Truncate, or when the store opens.
func TestTruncateDuringRange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	s, st := open(t, pool, "S")
	g := st.Generation
	const n = 1200 // several chunks
	appendN(t, s, g, 1, 1000)
	if err := s.SetNextSender(ctx, g, n+1); err != nil {
		t.Fatal(err)
	}
	truncatingRange := func() {
		t.Helper()
		err := s.Range(ctx, g, 1, n, func(seq uint64, raw []byte, hole store.Hole) error {
			if seq == 1 {
				if err := s.Truncate(ctx, g, n+1); err != nil {
					return err
				}
			}
			if seq <= 1000 && string(raw) != fmt.Sprint("m", seq) || seq > 1000 && hole != store.HoleNotStored {
				return fmt.Errorf("message %d: %q, %v", seq, raw, hole)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	left := func() int {
		t.Helper()
		return count(t, pool, "SELECT (SELECT count(*) FROM fix2_messages) + (SELECT count(*) FROM fix2_skipped)")
	}
	truncatingRange()
	if c := left(); c != 1001 {
		t.Fatalf("%d rows after the Range, want the 1001 it read", c)
	}
	for _, r := range collect(t, s, g, 1, n) {
		if r.hole != store.HoleRetention {
			t.Fatalf("after the Range, message %d: %v, want truncated", r.seq, r.hole)
		}
	}
	reopened := New(pool, "S")
	if _, err := reopened.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if c := left(); c != 0 {
		t.Errorf("%d rows left once opened, want 0", c)
	}
	// By the next Truncate, at the same first_seq.
	if err := reopened.Reset(ctx, g, time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	s, g = reopened, g+1
	appendN(t, s, g, 1, 1000)
	if err := s.SetNextSender(ctx, g, n+1); err != nil {
		t.Fatal(err)
	}
	truncatingRange()
	if err := s.Truncate(ctx, g, n+1); err != nil {
		t.Fatal(err)
	}
	if c := left(); c != 0 {
		t.Errorf("%d rows left after a second Truncate, want 0", c)
	}
}

// A Reset by another store while a Range reads stops it at its next chunk,
// rather than have it report the messages deleted missing.
func TestRangeAcrossReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	a, st := open(t, pool, "S")
	appendN(t, a, st.Generation, 1, 1200)
	err := a.Range(ctx, st.Generation, 1, 1200, func(seq uint64, _ []byte, hole store.Hole) error {
		if hole == store.HoleMissing {
			return fmt.Errorf("message %d missing", seq)
		}
		if seq == 1 {
			b, _ := open(t, pool, "S")
			return b.Reset(ctx, st.Generation, time.Now(), "")
		}
		return nil
	})
	if !errors.Is(err, store.ErrGenerationGone) {
		t.Errorf("Range: %v, want %v", err, store.ErrGenerationGone)
	}
}

// A Range during which another store takes the session over, or resets it,
// does not succeed: neither when the other deleted messages it was to read,
// nor when that happens in its last callback.
func TestRangeAcrossTakeOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	for _, n := range []uint64{1, 1200} {
		for _, reset := range []bool{false, true} {
			key := fmt.Sprint(n, reset)
			a, st := open(t, pool, key)
			appendN(t, a, st.Generation, 1, n)
			want := store.ErrSeqMismatch
			if reset {
				want = store.ErrGenerationGone
			}
			err := a.Range(ctx, st.Generation, 1, n, func(seq uint64, _ []byte, hole store.Hole) error {
				if hole != store.HoleNone {
					return fmt.Errorf("message %d: %v", seq, hole)
				}
				if seq != 1 {
					return nil
				}
				// Kept for this Range, then deleted by b as it opens.
				if err := a.Truncate(ctx, st.Generation, n+1); err != nil {
					return err
				}
				b, _ := open(t, pool, key)
				if reset {
					return b.Reset(ctx, st.Generation, time.Now(), "")
				}
				return nil
			})
			if !errors.Is(err, want) {
				t.Errorf("Range of %d messages, reset %v: %v, want %v", n, reset, err, want)
			}
		}
	}
}

// A write whose answer is lost, in a session taken over before the store
// could settle it, may have been committed: the store says so.
func TestTakenOverBeforeSettling(t *testing.T) {
	t.Parallel()
	pool := newPool(t, newDatabase(t))
	a, _ := open(t, pool, "S")
	a.deadline = time.Now().Add(10 * time.Second)
	open(t, pool, "S")
	if _, err := a.settle(context.Background(), errors.New("connection lost")); !errors.Is(err, store.ErrUnknownOutcome) || !errors.Is(err, store.ErrSeqMismatch) {
		t.Errorf("settle = %v, want ErrUnknownOutcome and ErrSeqMismatch", err)
	}
}

// Calls waiting for a connection of the pool, all held by the application,
// return once their ctx is done, and the store carries on.
func TestWaitingForPool(t *testing.T) {
	t.Parallel()
	pool := newPool(t, newDatabase(t), maxConns(1))
	s, st := open(t, pool, "S")
	g := st.Generation
	appendN(t, s, g, 1, 1)
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for what, call := range map[string]func(ctx context.Context) error{
		"Append": func(ctx context.Context) error { return s.Append(ctx, g, 2, []byte("m2")) },
		"Sync":   func(ctx context.Context) error { return s.Sync(ctx, g, 1) },
		"Range": func(ctx context.Context) error {
			return s.Range(ctx, g, 1, 1, func(uint64, []byte, store.Hole) error { return nil })
		},
		"Open": func(ctx context.Context) error { _, err := New(pool, "T").Open(ctx); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		if err := call(ctx); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, store.ErrUnknownOutcome) {
			t.Errorf("%s: %v, want %v", what, err, context.DeadlineExceeded)
		}
		cancel()
	}
	conn.Release()
	appendN(t, s, g, 2, 2)
}

// A write whose connection breaks is written once, whether the server got it
// or not.
func TestConnectionLost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, lose := range map[string]func(*faultyNet){
		"write": func(f *faultyNet) { f.loseWrite.Store(true) },
		"reply": func(f *faultyNet) { f.loseReply.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var f faultyNet
			pool := newPool(t, newDatabase(t), f.dial, maxConns(1))
			s, st := open(t, pool, "S")
			g := st.Generation
			call := func(what string, fn func() error) {
				t.Helper()
				lose(&f)
				if err := fn(); err != nil {
					t.Errorf("%s: %v", what, err)
				}
				if f.loseWrite.Load() || f.loseReply.Load() {
					t.Errorf("%s: no connection lost", what)
				}
			}
			appendN(t, s, g, 1, 1)
			call("Append", func() error { return s.Append(ctx, g, 2, []byte("m2")) })
			call("SetNextSender", func() error { return s.SetNextSender(ctx, g, 4) })
			call("SetNextTarget", func() error { return s.SetNextTarget(ctx, g, 7) })
			call("Sync", func() error { return s.Sync(ctx, g, 3) })
			call("Truncate", func() error { return s.Truncate(ctx, g, 2) })
			appendN(t, s, g, 4, 4)
			call("Range", func() error {
				return s.Range(ctx, g, 1, 4, func(uint64, []byte, store.Hole) error { return nil })
			})
			checkRecords(t, collect(t, s, g, 1, 4), []record{
				{1, "", store.HoleRetention}, {2, "m2", store.HoleNone}, {3, "", store.HoleNotStored}, {4, "m4", store.HoleNone},
			})
			_, st = open(t, pool, "S")
			if st.NextSender != 5 || st.NextTarget != 7 {
				t.Errorf("state = %+v, want NextSender 5, NextTarget 7", st)
			}
			s, _ = open(t, pool, "S")
			call("Reset", func() error { return s.Reset(ctx, g, time.Now(), "w") })
			appendN(t, s, g+1, 1, 1)
		})
	}
}

// A write the server gets to after the store settled it writes nothing.
func TestSettledWriteIsFenced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := newPool(t, newDatabase(t))
	s, st := open(t, pool, "S")
	fence, revision := s.fence, s.revision
	s.deadline = time.Now().Add(10 * time.Second)
	if r, err := s.settle(ctx, errors.New("connection lost")); err != nil || r.revision != revision {
		t.Fatalf("settle = %+v, %v, want revision %d", r, err, revision)
	}
	tag, err := pool.Exec(ctx, appendQuery, s.sessionID, fence, revision, 1, []byte("late"))
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("late write: %v, %v", tag, err)
	}
	appendN(t, s, st.Generation, 1, 1)
}

// A server restarted in order loses nothing: the store carries on.
func TestServerRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv := ownServer(t)
	s, st := open(t, newPool(t, srv.newDatabase(t)), "S")
	g := st.Generation
	appendN(t, s, g, 1, 3)
	restart := func(down func()) {
		t.Helper()
		if err := srv.stop("fast"); err != nil {
			t.Fatal(err)
		}
		down()
		if err := srv.start(); err != nil {
			t.Fatal(err)
		}
	}
	// The pool does not know yet that its connections are gone.
	restart(func() {})
	appendN(t, s, g, 4, 4)
	// It checks those idle for a second: a write while the server is down is
	// not sent, and leaves nothing in doubt.
	time.Sleep(1100 * time.Millisecond)
	restart(func() {
		err := s.Append(ctx, g, 5, []byte("m5"))
		if err == nil || errors.Is(err, store.ErrUnknownOutcome) || errors.Is(err, store.ErrSeqMismatch) {
			t.Errorf("Append with the server down: %v", err)
		}
	})
	appendN(t, s, g, 5, 5)
	if err := s.Sync(ctx, g, 5); err != nil {
		t.Error(err)
	}
	if got := collect(t, s, g, 1, 5); len(got) != 5 || got[4].raw != "m5" {
		t.Errorf("messages = %v", got)
	}
}

// A server that crashes loses no message synced; the store finds out that
// it lost others, and carries on from the database once opened again.
func TestServerCrash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv := ownServer(t)
	pool := newPool(t, srv.newDatabase(t))
	s, st := open(t, pool, "S")
	g := st.Generation
	appendN(t, s, g, 1, 3)
	if err := s.Sync(ctx, g, 3); err != nil {
		t.Fatal(err)
	}
	appendN(t, s, g, 4, 5)
	if err := srv.stop("immediate"); err != nil {
		t.Fatal(err)
	}
	if err := srv.start(); err != nil {
		t.Fatal(err)
	}
	pool.Reset()
	kept := uint64(count(t, pool, "SELECT count(*) FROM fix2_messages"))
	if kept < 3 {
		t.Fatalf("%d messages after the crash, 3 were synced", kept)
	}
	if kept == 5 {
		t.Skip("the server had flushed every message")
	}
	if err := s.Sync(ctx, g, 5); !errors.Is(err, store.ErrSeqMismatch) {
		t.Errorf("Sync of messages lost: %v, want ErrSeqMismatch", err)
	}
	if err := s.Append(ctx, g, 6, []byte("m6")); !errors.Is(err, store.ErrSeqMismatch) {
		t.Errorf("Append after messages lost: %v, want ErrSeqMismatch", err)
	}
	s, st = open(t, pool, "S")
	if st.NextSender != kept+1 {
		t.Errorf("NextSender = %d, want %d", st.NextSender, kept+1)
	}
	appendN(t, s, g, kept+1, kept+1)
}
