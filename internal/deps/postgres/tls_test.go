package postgres

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T, cn string) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// serverCert is a leaf with only the DNS name san (no IP), like a managed instance's.
func (ca *testCA) serverCert(t *testing.T, san string) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "instance"}, DNSNames: []string{san},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// pgTLSServer speaks just enough of the PostgreSQL protocol to negotiate TLS:
// it answers the SSLRequest with 'S' and handshakes. The channel reports each
// handshake's outcome.
func pgTLSServer(t *testing.T, cert tls.Certificate) (addr string, results <-chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	out := make(chan error, 8)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := c.Read(make([]byte, 8)); err != nil { // SSLRequest
					out <- err
					return
				}
				_, _ = c.Write([]byte("S"))
				tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
				out <- tc.Handshake()
			}()
		}
	}()
	return l.Addr().String(), out
}

// TestDialVerifiesCertificate runs real handshakes: verify-full checks the
// chain and a name (tlsServerName when given), verify-ca only the chain.
func TestDialVerifiesCertificate(t *testing.T) {
	ca, other := newCA(t, "good"), newCA(t, "other")
	addr, results := pgTLSServer(t, ca.serverCert(t, "db.internal"))
	host, port, _ := net.SplitHostPort(addr)
	dsn := func(mode string) string {
		return "postgres://u:p@" + net.JoinHostPort(host, port) + "/postgres?sslmode=" + mode + "&connect_timeout=3"
	}
	for _, tc := range []struct {
		name, mode, serverName string
		ca                     []byte
		wantTLS                bool
	}{
		{"verify-full, name from tlsServerName", "verify-full", "db.internal", ca.pem, true},
		{"verify-full, IP is not in the certificate", "verify-full", "", ca.pem, false},
		{"verify-full, wrong name", "verify-full", "evil.example", ca.pem, false},
		{"verify-full, wrong CA", "verify-full", "db.internal", other.pem, false},
		{"verify-ca, connecting by IP", "verify-ca", "", ca.pem, true},
		{"verify-ca ignores tlsServerName", "verify-ca", "evil.example", ca.pem, true},
		{"verify-ca, wrong CA", "verify-ca", "", other.pem, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := dial(t.Context(), dsn(tc.mode), tc.ca, tc.serverName)
			if c != nil {
				closeConn(c)
			}
			if err == nil {
				t.Fatal("the fake server never completes the PostgreSQL startup, so dial must end in an error")
			}
			if hs := <-results; (hs == nil) != tc.wantTLS {
				t.Errorf("TLS handshake error = %v, want success=%t (dial error: %v)", hs, tc.wantTLS, err)
			}
		})
	}
}
