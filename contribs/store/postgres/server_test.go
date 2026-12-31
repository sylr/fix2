package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// server is a PostgreSQL server of the tests' own.
type server struct {
	bin, dir, password string
	port               int
}

// shared is the server of the tests that leave it running, nil if there is
// no PostgreSQL to run.
var shared *server

// The tests run a server of their own, from the PostgreSQL programs in
// FIX2_POSTGRES_BIN, or on the PATH; those that need it are skipped if
// neither is there.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		bin, required := os.LookupEnv("FIX2_POSTGRES_BIN")
		if !required {
			initdb, err := exec.LookPath("initdb")
			if err != nil {
				return m.Run()
			}
			bin = filepath.Dir(initdb)
		}
		dir, err := os.MkdirTemp("", "fix2-postgres")
		if err == nil {
			defer os.RemoveAll(dir)
			shared, err = newServer(bin, dir)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "running PostgreSQL:", err)
			return 1
		}
		defer func() { _ = shared.stop("immediate") }()
		return m.Run()
	}())
}

// newServer creates and starts a server, its data in dir.
func newServer(bin, dir string) (*server, error) {
	s := &server{bin: bin, dir: filepath.Join(dir, "data"), password: rand.Text()}
	pwfile := filepath.Join(dir, "password")
	if err := os.WriteFile(pwfile, []byte(s.password), 0o600); err != nil {
		return nil, err
	}
	if err := s.command("initdb", "-D", s.dir, "-U", "postgres", "-A", "scram-sha-256", "--pwfile", pwfile, "-E", "UTF8", "--locale", "C"); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s.port = l.Addr().(*net.TCPAddr).Port
	l.Close()
	// The WAL writer flushes commits that did not wait as late as it can:
	// a crash loses them. Syncs flush even where nothing waits by default.
	conf := fmt.Sprintf("port = %d\nlisten_addresses = '127.0.0.1'\nunix_socket_directories = ''\nwal_writer_delay = 10s\nsynchronous_commit = off\nmax_connections = 200\n", s.port)
	f, err := os.OpenFile(filepath.Join(s.dir, "postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(conf)
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return s, s.start()
}

func (s *server) command(name string, args ...string) error {
	out, err := exec.Command(filepath.Join(s.bin, name), args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, out)
	}
	return nil
}

func (s *server) start() error {
	// Its output goes to the log: a pipe would be held open by the server.
	return s.command("pg_ctl", "-D", s.dir, "-l", s.dir+".log", "-w", "start")
}

// stop stops the server: "fast", in order, or "immediate", as a crash.
func (s *server) stop(mode string) error {
	return s.command("pg_ctl", "-D", s.dir, "-m", mode, "-w", "stop")
}

func (s *server) url(database string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword("postgres", s.password), Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(s.port)), Path: database}
	return u.String()
}

var databases atomic.Int64

// newDatabase creates a database on the shared server and returns its URL.
func newDatabase(t testing.TB) string {
	t.Helper()
	if shared == nil {
		t.Skip("no PostgreSQL to run: set FIX2_POSTGRES_BIN to the directory of its programs")
	}
	return shared.newDatabase(t)
}

func (s *server) newDatabase(t testing.TB) string {
	t.Helper()
	name := fmt.Sprintf("test%d", databases.Add(1))
	if _, err := newPool(t, s.url("postgres")).Exec(context.Background(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	return s.url(name)
}

// ownServer starts a server for the test alone, to stop as it wants.
func ownServer(t *testing.T) *server {
	t.Helper()
	if shared == nil {
		t.Skip("no PostgreSQL to run")
	}
	s, err := newServer(shared.bin, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.stop("immediate") })
	return s
}

func newPool(t testing.TB, url string, options ...func(*pgxpool.Config)) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range options {
		o(cfg)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func maxConns(n int32) func(*pgxpool.Config) {
	return func(c *pgxpool.Config) { c.MaxConns = n }
}

// faultyNet loses what connections write or read, on request.
type faultyNet struct {
	loseWrite atomic.Bool // the next write never reaches the server
	loseReply atomic.Bool // the next write does, its answer is lost
	hangUp    atomic.Bool // the next write does, its answer not waited for
	down      atomic.Bool // no connection can be made
}

// dial has c's connections go through f, each statement in one write: not
// prepared first, which would be what is lost.
func (f *faultyNet) dial(c *pgxpool.Config) {
	c.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	c.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if f.down.Load() {
			return nil, errors.New("the network is down")
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		return &faultyConn{Conn: conn, net: f}, err
	}
}

type faultyConn struct {
	net.Conn
	net  *faultyNet
	dead atomic.Bool
}

func (c *faultyConn) Write(b []byte) (int, error) {
	if c.net.loseWrite.CompareAndSwap(true, false) {
		c.dead.Store(true)
		c.Close()
		return len(b), nil
	}
	if c.net.hangUp.CompareAndSwap(true, false) {
		n, err := c.Conn.Write(b)
		c.dead.Store(true)
		c.Close()
		return n, err
	}
	if c.net.loseReply.CompareAndSwap(true, false) {
		n, err := c.Conn.Write(b)
		// The whole answer, up to ReadyForQuery, out of a transaction: what
		// was written was committed.
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var answer []byte
		for buf := make([]byte, 4096); !bytes.HasSuffix(answer, []byte("Z\x00\x00\x00\x05I")); {
			n, err := c.Conn.Read(buf)
			if err != nil {
				return 0, fmt.Errorf("no answer to lose: %w", err)
			}
			answer = append(answer, buf[:n]...)
		}
		c.dead.Store(true)
		c.Close()
		return n, err
	}
	return c.Conn.Write(b)
}

func (c *faultyConn) Read(b []byte) (int, error) {
	if c.dead.Load() {
		return 0, net.ErrClosed
	}
	return c.Conn.Read(b)
}
