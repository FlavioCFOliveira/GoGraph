package boltserver

// TLS: CertReloader hot reload while sessions are open.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// testCA issues leaf certificates for localhost / 127.0.0.1.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "boltserver battery CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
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
	return &testCA{cert: cert, key: key, pool: pool}
}

// leaf returns the PEM certificate and key of a leaf with the given serial and
// validity window.
func (ca *testCA) leaf(t *testing.T, serial int64, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
}

// writeAtomic replaces path with data through a rename, so a reader never
// sees a partial file.
func writeAtomic(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// peerSerial returns the serial of the certificate the server presented.
func peerSerial(t *testing.T, c *client) int64 {
	t.Helper()
	tc, ok := c.nc.(*tls.Conn)
	if !ok {
		t.Fatalf("connection is %T, not TLS", c.nc)
	}
	return tc.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

// TestTLSCertReloadHot serves TLS through CertReloader.GetCertificate
// (docs/bolt.md, TLS) and rotates the certificate while a session is open:
// new connections present the new certificate, the open session keeps working
// on the old one. Refused reloads (an expired leaf, an unparsable file, a
// mismatched key) leave the working certificate in service and report the
// error; Watch picks a rotation up on its own and stops when told.
func TestTLSCertReloadHot(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	ca := newTestCA(t)
	dir := env.TempDir()
	certPath, keyPath := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	now := time.Now()
	install := func(serial int64, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
		certPEM, keyPEM = ca.leaf(t, serial, notBefore, notAfter)
		writeAtomic(t, keyPath, keyPEM)
		writeAtomic(t, certPath, certPEM)
		return certPEM, keyPEM
	}
	install(1001, now.Add(-time.Minute), now.Add(time.Hour))
	var (
		mu       sync.Mutex
		reported []error
	)
	reloader, err := server.NewCertReloader(certPath, keyPath, func(err error) {
		mu.Lock()
		reported = append(reported, err)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := server.DefaultTLSConfig()
	cfg.GetCertificate = reloader.GetCertificate
	srv := startServer(t, f.eng, &server.Options{TLSConfig: cfg})
	clientCfg := &tls.Config{RootCAs: ca.pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}

	open := func(want int64, what string) *client {
		t.Helper()
		c := dial(t, srv.addr, ver, clientCfg)
		if got := peerSerial(t, c); got != want {
			t.Fatalf("%s: the server presented serial %d, want %d", what, got, want)
		}
		c.mustAuth(principal, credentials)
		c.alive(what)
		return c
	}
	first := open(1001, "a session on the initial certificate")

	install(1002, now.Add(-time.Minute), now.Add(time.Hour))
	if err := reloader.Reload(); err != nil {
		t.Fatalf("Reload of a valid pair: %v", err)
	}
	open(1002, "a session after the reload")
	first.alive("the session opened before the reload")
	if got := peerSerial(t, first); got != 1001 {
		t.Fatalf("the open session's certificate changed to serial %d", got)
	}

	_, key2 := ca.leaf(t, 1009, now.Add(-time.Minute), now.Add(time.Hour))
	refusals := []struct {
		name    string
		prepare func()
		is      error
	}{
		{"expired leaf", func() { install(1003, now.Add(-2*time.Hour), now.Add(-time.Minute)) }, server.ErrCertOutsideValidity},
		{"unparsable certificate", func() { writeAtomic(t, certPath, []byte("not a certificate")) }, nil},
		{"mismatched key", func() { install(1004, now.Add(-time.Minute), now.Add(time.Hour)); writeAtomic(t, keyPath, key2) }, nil},
	}
	for _, r := range refusals {
		r.prepare()
		err := reloader.Reload()
		if err == nil || r.is != nil && !errors.Is(err, r.is) {
			t.Fatalf("Reload of an %s: %v, want a refusal (%v)", r.name, err, r.is)
		}
		open(1002, "a session after the refused reload of an "+r.name)
	}

	install(1005, now.Add(-time.Minute), now.Add(time.Hour))
	stop := make(chan struct{})
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		reloader.Watch(20*time.Millisecond, stop)
	}()
	deadline := time.Now().Add(boundWithin)
	for {
		c := dial(t, srv.addr, ver, clientCfg)
		got := peerSerial(t, c)
		c.close()
		if got == 1005 {
			break
		}
		if time.Now().After(deadline) {
			close(stop)
			<-watching
			t.Fatalf("Watch did not pick up the rotation within %v (serving %d)", boundWithin, got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	select {
	case <-watching:
	case <-time.After(boundWithin):
		t.Fatal("Watch did not return after stop was closed")
	}
	mu.Lock()
	n := len(reported)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("Watch reported %d errors for a valid rotation: %v", n, reported)
	}
	first.alive("the session opened before every reload")
	if _, err := dialBolt(srv.addr, ver, nil); err == nil {
		t.Fatal("a plaintext client negotiated Bolt with a TLS server")
	}
}
