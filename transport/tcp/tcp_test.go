package tcp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sylr/fix2/transport"
)

func listen(t *testing.T, cfg *tls.Config) *Listener {
	t.Helper()
	l, err := Listen("127.0.0.1:0", cfg)
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("cannot listen in this environment: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// echo accepts one connection and echoes what it reads.
func echo(t *testing.T, l *Listener) <-chan transport.Conn {
	t.Helper()
	ch := make(chan transport.Conn, 1)
	go func() {
		c, err := l.Accept(context.Background())
		if err != nil {
			t.Errorf("Accept: %v", err)
			close(ch)
			return
		}
		ch <- c
		io.Copy(c, c)
	}()
	return ch
}

func roundTrip(t *testing.T, c transport.Conn) {
	t.Helper()
	if _, err := c.Write([]byte("8=FIX.4.4\x01")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 10)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "8=FIX.4.4\x01" {
		t.Fatalf("read %q, %v", buf, err)
	}
}

func TestPlain(t *testing.T) {
	l := listen(t, nil)
	echo(t, l)
	c, err := (&Dialer{Addresses: []string{l.Addr().String()}}).Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c)
}

// closedAddr returns an address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("cannot listen in this environment: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func TestDialerFailover(t *testing.T) {
	l := listen(t, nil)
	go func() {
		for {
			c, err := l.Accept(context.Background())
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	dead := closedAddr(t)
	d := &Dialer{Addresses: []string{dead, l.Addr().String()}}
	c, err := d.Dial(context.Background())
	if err != nil {
		t.Fatalf("Dial with a dead first address: %v", err)
	}
	c.Close()
	if d.next != 1 {
		t.Errorf("next = %d, want the address that answered", d.next)
	}
	// All dead: the error names every address.
	d = &Dialer{Addresses: []string{dead, dead}}
	if _, err := d.Dial(context.Background()); err == nil {
		t.Fatal("Dial to dead addresses succeeded")
	}
	if _, err := (&Dialer{}).Dial(context.Background()); err == nil {
		t.Error("Dial without addresses succeeded")
	}
}

func TestAcceptContext(t *testing.T) {
	l := listen(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := l.Accept(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Accept = %v, want the context's error", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Accept returned after %v", d)
	}
	// The listener still works after a cancelled Accept.
	echo(t, l)
	c, err := (&Dialer{Addresses: []string{l.Addr().String()}}).Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c)
}

// acceptAfterCancel checks that the listener accepts a fresh connection, after
// those already waiting.
func acceptAfterCancel(t *testing.T, l *Listener) {
	t.Helper()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for {
		a, err := l.Accept(ctx)
		if err != nil {
			t.Fatalf("Accept after a canceled Accept = %v, want success", err)
		}
		a.Close()
		if a.RemoteAddr().String() == c.LocalAddr().String() {
			return
		}
	}
}

// A canceled Accept must not leave its deadline behind: the cancellation
// callback can still be running when Accept clears the deadline. One P makes
// the callback run after Accept returns when Accept does not wait for it.
func TestAcceptCanceledReuse(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 100 {
		l := listen(t, nil)
		// A pending connection and an already canceled context.
		pending, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := l.Accept(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Accept = %v, want context.Canceled", err)
		}
		pending.Close()
		acceptAfterCancel(t, l)
		l.Close()
	}
}

// Same, with the cancellation arriving while Accept blocks.
func TestAcceptConcurrentCancelReuse(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for range 100 {
		l := listen(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			c, err := l.Accept(ctx)
			if c != nil {
				c.Close()
			}
			errc <- err
		}()
		time.Sleep(time.Millisecond)
		// A connection arrives as the context is canceled.
		racing, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := <-errc; err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Accept = %v, want nil or context.Canceled", err)
		}
		racing.Close()
		acceptAfterCancel(t, l)
		l.Close()
	}
}

// testCert returns a self-signed certificate for 127.0.0.1 and localhost.
func testCert(t *testing.T, cn string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}, pool
}

func TestMutualTLS(t *testing.T) {
	serverCert, serverPool := testCert(t, "acceptor")
	clientCert, clientPool := testCert(t, "INITIATOR-1")
	l := listen(t, &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientPool,
		MinVersion:   tls.VersionTLS12,
	})
	accepted := echo(t, l)
	d := &Dialer{
		Addresses: []string{l.Addr().String()},
		TLS:       &tls.Config{RootCAs: serverPool, Certificates: []tls.Certificate{clientCert}, MinVersion: tls.VersionTLS12},
	}
	c, err := d.Dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c)
	sc, ok := (<-accepted).(transport.TLSConn)
	if !ok {
		t.Fatal("accepted connection is not a TLSConn")
	}
	if err := sc.HandshakeContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if certs := sc.ConnectionState().PeerCertificates; len(certs) == 0 || certs[0].Subject.CommonName != "INITIATOR-1" {
		t.Errorf("peer certificates = %v, want the initiator's", certs)
	}
	// A client without the server's CA is refused.
	go func() {
		c, err := l.Accept(context.Background())
		if err != nil {
			return
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.(transport.TLSConn).HandshakeContext(ctx)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bad := &Dialer{Addresses: []string{l.Addr().String()}, TLS: &tls.Config{MinVersion: tls.VersionTLS12}}
	if _, err := bad.Dial(ctx); err == nil {
		t.Error("TLS dial without trusting the server succeeded")
	}
}

// An Accept waiting for its turn behind another gives up once its own
// context is done, and leaves the listener to the other.
func TestAcceptCanceledBehindAnother(t *testing.T) {
	l := listen(t, nil)
	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := l.Accept(ctx)
		if c != nil {
			c.Close()
		}
		first <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); len(l.accepting) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first Accept did not start")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := l.Accept(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Accept behind another = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Accept behind another returned after %v", d)
	}
	select {
	case err := <-first:
		t.Fatalf("the first Accept ended with the second: %v", err)
	default:
	}
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := <-first; err != nil {
		t.Errorf("the first Accept = %v, want the connection", err)
	}
	acceptAfterCancel(t, l)
}

// noticedContext tells when Done is first called.
type noticedContext struct {
	context.Context
	once   sync.Once
	called chan struct{}
}

func (c *noticedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.called) })
	return c.Context.Done()
}

// Closing the listener ends the Accept running, then the one waiting for its
// turn.
func TestCloseEndsAccepts(t *testing.T) {
	l := listen(t, nil)
	errs := make(chan error, 2)
	for i := range 2 {
		ctx := &noticedContext{Context: context.Background(), called: make(chan struct{})}
		go func() {
			_, err := l.Accept(ctx)
			errs <- err
		}()
		select {
		case <-ctx.called: // in Accept, taking its turn
		case <-time.After(5 * time.Second):
			t.Fatal("Accept not called")
		}
		for deadline := time.Now().Add(5 * time.Second); i == 0 && len(l.accepting) == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the first Accept did not start")
			}
		}
	}
	l.Close()
	for range 2 {
		select {
		case err := <-errs:
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("Accept = %v, want net.ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Accept still waits on a closed listener")
		}
	}
}
