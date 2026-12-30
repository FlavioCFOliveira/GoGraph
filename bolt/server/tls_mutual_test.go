package server_test

// Mutual TLS and certificate chains with an intermediate CA. The other TLS tests
// use one self-signed server certificate and no client certificate.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// mutualTLS is the function of docs/bolt.md § TLS, copied: keep the two equal.
//
//nolint:gocritic // hugeParam: a test helper; a reader of the document has the certificate by value
func mutualTLS(cert tls.Certificate, clientCAs []byte) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(clientCAs) {
		return nil, errors.New("no CA certificate for clients")
	}
	cfg := server.DefaultTLSConfig()
	cfg.Certificates = []tls.Certificate{cert}
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = pool
	return cfg, nil
}

// testCA is a certificate authority that exists in memory only.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// issue signs template with ca, or with its own key when ca is nil.
func (ca *testCA) issue(t *testing.T, template *x509.Certificate) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	parent, signer := template, key
	if ca != nil {
		parent, signer = ca.cert, ca.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key}
}

// authority issues a CA named cn: a root when ca is nil, else an intermediate.
func (ca *testCA) authority(t *testing.T, cn string) *testCA {
	t.Helper()
	return ca.issue(t, &x509.Certificate{
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	})
}

// leaf issues a certificate for usage that ends at notAfter. The chain it is
// presented with is the leaf and then with.
func (ca *testCA) leaf(t *testing.T, usage x509.ExtKeyUsage, notAfter time.Time, with ...*testCA) tls.Certificate {
	t.Helper()
	l := ca.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "leaf"},
		NotBefore:   time.Now().Add(-12 * time.Hour),
		NotAfter:    notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage},
		DNSNames:    []string{"localhost"},
	})
	chain := tls.Certificate{Certificate: [][]byte{l.cert.Raw}, PrivateKey: l.key}
	for _, c := range with {
		chain.Certificate = append(chain.Certificate, c.cert.Raw)
	}
	return chain
}

func (ca *testCA) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

func (ca *testCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
}

// tlsVersions are the versions each case runs with. In TLS 1.3 the client ends its
// handshake before the server has looked at its certificate, so it learns of a
// refusal at its first read.
var tlsVersions = []uint16{tls.VersionTLS12, tls.VersionTLS13}

// mutualClient is a client configuration that verifies the server against roots
// and sends cert whatever the server asks for. With tls.Config.Certificates a Go
// client sends nothing when the CAs named by the server did not issue its
// certificate, and every refusal would be the one for no certificate.
//
//nolint:gocritic // hugeParam: a test helper, not a hot path
func mutualClient(version uint16, roots *x509.CertPool, cert tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion: version,
		MaxVersion: version,
		ServerName: "localhost",
		RootCAs:    roots,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cert, nil
		},
	}
}

func dialMutual(t *testing.T, addr string, cfg *tls.Config) *tls.Conn {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() }) // usually closed already
	_ = nc.SetDeadline(time.Now().Add(10 * time.Second))
	return tls.Client(nc, cfg)
}

// assertServed runs a whole session: TLS handshake, HELLO, one query.
func assertServed(t *testing.T, addr string, cfg *tls.Config) {
	t.Helper()
	conn := dialMutual(t, addr, cfg)
	if err := conn.Handshake(); err != nil {
		t.Fatalf("TLS handshake: %v", err)
	}
	if v := conn.ConnectionState().Version; v != cfg.MaxVersion {
		t.Fatalf("negotiated %s, want %s", tls.VersionName(v), tls.VersionName(cfg.MaxVersion))
	}
	c := &boltTestClient{conn: conn, cr: proto.NewChunkedReader(conn), cw: proto.NewChunkedWriter(conn)}
	c.negotiate(t)
	c.hello(t)
	c.run(t, "RETURN 1 AS n", nil)
	rows, _ := c.pullAll(t)
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != int64(1) {
		t.Fatalf("RETURN 1: rows %v, want [[1]]", rows)
	}
	c.goodbye(t)
	c.close(t)
}

// earlyHello is all a client sends before it needs an answer: the offer of Bolt
// 5.0 and HELLO.
func earlyHello(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	offer := make([]byte, 20)
	binary.BigEndian.PutUint32(offer, proto.Magic)
	offer[7] = 5
	b.Write(offer)
	c := &boltTestClient{cw: proto.NewChunkedWriter(&b)}
	c.sendRequest(t, &proto.Hello{Extra: map[string]any{
		"scheme": "none", "principal": "test", "credentials": "", "agent": "test/1.0",
	}})
	return b.Bytes()
}

// refusal does the TLS handshake, sends hello without waiting, and returns the
// error that ended the connection. inHandshake is whether the handshake failed. A
// nil error means that the server answered.
func refusal(conn *tls.Conn, hello []byte) (inHandshake bool, err error) {
	if err := conn.Handshake(); err != nil {
		return true, err
	}
	_, _ = conn.Write(hello) // the server may have closed already; the read tells
	_, err = conn.Read(make([]byte, 1))
	return false, err
}

// assertRefusal checks a result of refusal.
func assertRefusal(t *testing.T, version uint16, inHandshake bool, err error) {
	t.Helper()
	switch {
	case err == nil:
		t.Fatal("the server answered a client that it must refuse")
	case isTimeoutErr(err):
		t.Fatalf("the server left the client waiting: %v", err)
	case version == tls.VersionTLS12 && !inHandshake:
		t.Fatalf("the TLS 1.2 handshake succeeded; the connection then ended with %v", err)
	}
}

// countingAuth admits every client and counts them.
type countingAuth struct{ calls atomic.Int64 }

func (a *countingAuth) Authenticate(_, principal, _ string) (server.Identity, error) {
	a.calls.Add(1)
	return server.Identity{Principal: principal}, nil
}

// watchedServer is a server whose log, metrics and logins a test can read.
type watchedServer struct {
	addr  string
	auth  countingAuth
	log   syncBuffer
	probe *labelledServerProbe
}

func startWatchedServer(t *testing.T, cfg *tls.Config, maxConns int) *watchedServer {
	t.Helper()
	w := &watchedServer{probe: &labelledServerProbe{c: map[string]uint64{}, gauges: map[string]float64{}}}
	metrics.SetBackend(w.probe)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	w.addr = startTestServer(t, server.Options{
		TLSConfig:      cfg,
		MaxConnections: maxConns,
		Auth:           &w.auth,
		Logger:         slog.New(slog.NewTextHandler(&w.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	return w
}

func (w *watchedServer) closures(reason string) uint64 {
	return w.probe.counter(`bolt.server.conn.closures{reason="` + reason + `"}`)
}

// awaitClosed waits until n connections have ended for reason and no connection
// slot is taken.
func (w *watchedServer) awaitClosed(t *testing.T, reason string, n uint64) {
	t.Helper()
	var slots float64
	if !waitFor(func() bool {
		slots, _ = w.probe.gauge("bolt.server.conn.slots.in_use")
		return w.closures(reason) == n && slots == 0
	}, 10*time.Second) {
		t.Fatalf("%d connections ended as %q, want %d; %v slots in use, want 0\n%s",
			w.closures(reason), reason, n, slots, w.log.String())
	}
}

// TestTLSChain_ServerIntermediate: a client that trusts only the root needs the
// intermediate from the server.
func TestTLSChain_ServerIntermediate(t *testing.T) {
	testfw.Begin(t)
	root := (*testCA)(nil).authority(t, "server root")
	inter := root.authority(t, "server intermediate")
	later := time.Now().Add(time.Hour)

	for _, tc := range []struct {
		name  string
		cert  tls.Certificate
		works bool
	}{
		{"leaf and intermediate", inter.leaf(t, x509.ExtKeyUsageServerAuth, later, inter), true},
		{"leaf only", inter.leaf(t, x509.ExtKeyUsageServerAuth, later), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := server.DefaultTLSConfig()
			cfg.Certificates = []tls.Certificate{tc.cert}
			addr := startTestServer(t, server.Options{TLSConfig: cfg})
			for _, v := range tlsVersions {
				t.Run(tls.VersionName(v), func(t *testing.T) {
					client := mutualClient(v, root.pool(), tls.Certificate{})
					if tc.works {
						assertServed(t, addr, client)
						return
					}
					assertUnknownServer(t, addr, client)
				})
			}
		})
	}
}

// assertUnknownServer requires that the client refuses the server's chain.
func assertUnknownServer(t *testing.T, addr string, cfg *tls.Config) {
	t.Helper()
	conn := dialMutual(t, addr, cfg)
	defer conn.Close()
	err := conn.Handshake()
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Fatalf("TLS handshake: %v, want x509.UnknownAuthorityError", err)
	}
}

// TestMutualTLS_ClientCertificates: the server serves a client with a valid chain
// and refuses each other one for its own reason, without a session, and with its
// only connection slot free again.
func TestMutualTLS_ClientCertificates(t *testing.T) {
	testfw.Begin(t)
	const client = x509.ExtKeyUsageClientAuth
	later := time.Now().Add(time.Hour)
	serverRoot := (*testCA)(nil).authority(t, "server root")
	root := (*testCA)(nil).authority(t, "client root")
	inter := root.authority(t, "client intermediate")
	// The same names as the trusted CAs, with other keys.
	forgedRoot := (*testCA)(nil).authority(t, "client root")
	forged := forgedRoot.authority(t, "client intermediate")

	good := inter.leaf(t, client, later, inter)
	const unknown = "certificate signed by unknown authority"
	refused := []struct {
		name, cause string
		cert        tls.Certificate
	}{
		{"no intermediate", unknown, inter.leaf(t, client, later)},
		{"unknown CA", unknown, forged.leaf(t, client, later, forged)},
		{"expired", "certificate has expired", inter.leaf(t, client, time.Now().Add(-time.Hour), inter)},
		{"server usage only", "incompatible key usage", inter.leaf(t, x509.ExtKeyUsageServerAuth, later, inter)},
		{"no certificate", "client didn't provide a certificate", tls.Certificate{}},
	}

	cfg, err := mutualTLS(serverRoot.leaf(t, x509.ExtKeyUsageServerAuth, later), root.pem())
	if err != nil {
		t.Fatal(err)
	}
	w := startWatchedServer(t, cfg, 1)
	hello := earlyHello(t)

	served, dropped := uint64(0), uint64(0)
	serve := func(t *testing.T, version uint16) {
		t.Helper()
		assertServed(t, w.addr, mutualClient(version, serverRoot.pool(), good))
		served++
		w.awaitClosed(t, "client", served)
		if n := w.auth.calls.Load(); n != int64(served) {
			t.Fatalf("%d logins, want %d: one for each client served", n, served)
		}
	}
	for _, v := range tlsVersions {
		serve(t, v)
	}
	idle := goleak.IgnoreCurrent() // the server, with no connection

	for _, v := range tlsVersions {
		for _, tc := range refused {
			t.Run(tls.VersionName(v)+"/"+tc.name, func(t *testing.T) {
				before := len(w.log.String())
				conn := dialMutual(t, w.addr, mutualClient(v, serverRoot.pool(), tc.cert))
				inHandshake, err := refusal(conn, hello)
				_ = conn.Close() // the server has closed it
				assertRefusal(t, v, inHandshake, err)
				dropped++
				w.awaitClosed(t, "handshake", dropped)

				log := w.log.String()[before:]
				if !strings.Contains(log, tc.cause) {
					t.Errorf("the server refused for another reason than %q:\n%s", tc.cause, log)
				}
				if strings.Contains(log, "bolt: negotiated") {
					t.Errorf("Bolt was spoken with a refused client:\n%s", log)
				}
				// The only slot is free, and no login was counted for the refused client.
				serve(t, v)
			})
		}
	}
	if err := goleak.Find(idle); err != nil {
		t.Errorf("the running server keeps goroutines of refused clients: %v", err)
	}
}

// TestMutualTLS_CertReloader rotates the server's certificate to a chain of another
// root with an intermediate. The new chain is served whole, and ClientCAs, which the
// reloader does not know of, stays as it was.
func TestMutualTLS_CertReloader(t *testing.T) {
	testfw.Begin(t)
	later := time.Now().Add(time.Hour)
	oldRoot := (*testCA)(nil).authority(t, "old server root")
	newRoot := (*testCA)(nil).authority(t, "new server root")
	newInter := newRoot.authority(t, "new server intermediate")
	clientRoot := (*testCA)(nil).authority(t, "client root")
	clientInter := clientRoot.authority(t, "client intermediate")
	client := clientInter.leaf(t, x509.ExtKeyUsageClientAuth, later, clientInter)
	// What a server that took its client CAs from the new chain would accept.
	stranger := newInter.leaf(t, x509.ExtKeyUsageClientAuth, later, newInter)

	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	write := func(c tls.Certificate) {
		t.Helper()
		var chain bytes.Buffer
		for _, der := range c.Certificate {
			chain.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		}
		key, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(
			os.WriteFile(certPath, chain.Bytes(), 0o600),
			os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600),
		); err != nil {
			t.Fatal(err)
		}
	}
	write(oldRoot.leaf(t, x509.ExtKeyUsageServerAuth, later))
	reloader, err := server.NewCertReloader(certPath, keyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mutualTLS(tls.Certificate{}, clientRoot.pem())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Certificates, cfg.GetCertificate = nil, reloader.GetCertificate
	w := startWatchedServer(t, cfg, 4)
	hello := earlyHello(t)

	// check requires that the server presents the chain of current, and accepts the
	// client's certificate and not the stranger's.
	refusals := uint64(0)
	check := func(current, other *testCA) {
		t.Helper()
		for _, v := range tlsVersions {
			assertServed(t, w.addr, mutualClient(v, current.pool(), client))
			assertUnknownServer(t, w.addr, mutualClient(v, other.pool(), client))
			conn := dialMutual(t, w.addr, mutualClient(v, current.pool(), stranger))
			inHandshake, err := refusal(conn, hello)
			_ = conn.Close() // the server has closed it
			assertRefusal(t, v, inHandshake, err)
			refusals += 2
		}
		w.awaitClosed(t, "handshake", refusals)
	}
	check(oldRoot, newRoot)
	write(newInter.leaf(t, x509.ExtKeyUsageServerAuth, later, newInter))
	if err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	check(newRoot, oldRoot)
	if n := w.auth.calls.Load(); n != 4 {
		t.Errorf("%d logins, want 4: one for each client served", n)
	}
}

// TestMutualTLS_StalledClientIsCut: clients that stop when the server asks for their
// certificate take every slot. The handshake deadline cuts them, a certificate sent
// after it comes too late, and the next client is served.
func TestMutualTLS_StalledClientIsCut(t *testing.T) {
	testfw.Begin(t)
	restore := server.SetHandshakeTimeoutForTest(time.Second)
	defer restore()
	later := time.Now().Add(time.Hour)
	serverRoot := (*testCA)(nil).authority(t, "server root")
	root := (*testCA)(nil).authority(t, "client root")
	good := root.leaf(t, x509.ExtKeyUsageClientAuth, later)
	cfg, err := mutualTLS(serverRoot.leaf(t, x509.ExtKeyUsageServerAuth, later), root.pem())
	if err != nil {
		t.Fatal(err)
	}
	stalled := len(tlsVersions)
	w := startWatchedServer(t, cfg, stalled)
	hello := earlyHello(t)

	type result struct {
		version     uint16
		inHandshake bool
		err         error
	}
	asked := make(chan struct{}, stalled)
	results := make(chan result, stalled)
	resume := make(chan struct{})
	goOn := sync.OnceFunc(func() { close(resume) })
	defer goOn()
	for _, v := range tlsVersions {
		client := mutualClient(v, serverRoot.pool(), good)
		client.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked <- struct{}{}
			<-resume
			return &good, nil
		}
		conn := dialMutual(t, w.addr, client)
		go func() {
			inHandshake, err := refusal(conn, hello)
			_ = conn.Close() // the server has closed it
			results <- result{v, inHandshake, err}
		}()
	}
	w.awaitClosed(t, "handshaketimeout", uint64(stalled))
	if n := len(asked); n != stalled {
		t.Fatalf("%d clients were asked for a certificate before the cut, want %d", n, stalled)
	}
	goOn()
	for range stalled {
		r := <-results
		assertRefusal(t, r.version, r.inHandshake, r.err)
	}
	if n := w.auth.calls.Load(); n != 0 {
		t.Errorf("%d logins of stalled clients, want 0", n)
	}
	restore()
	for _, v := range tlsVersions {
		assertServed(t, w.addr, mutualClient(v, serverRoot.pool(), good))
	}
}
