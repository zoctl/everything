package rpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An authority signs certificates for a test, and keeps them in files.
type authority struct {
	t    *testing.T
	dir  string
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	n    int64
	File string // its own certificate
}

func newAuthority(t *testing.T, name string) *authority {
	t.Helper()
	a := &authority{t: t, dir: t.TempDir()}
	a.File, _ = a.issue(name, nil)
	return a
}

// issue writes a certificate for name and its key, and returns their
// files. The first is the authority's own; hosts make one a server's.
func (a *authority) issue(name string, hosts []net.IP) (cert, key string) {
	a.t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	a.n++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(a.n),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		IPAddresses:  hosts,
	}
	parent, signer := a.cert, a.key
	switch {
	case parent == nil:
		tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
		tmpl.ExtKeyUsage = nil
		parent, signer = tmpl, k
	case hosts != nil:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &k.PublicKey, signer)
	if err != nil {
		a.t.Fatal(err)
	}
	if a.cert == nil {
		if a.cert, err = x509.ParseCertificate(der); err != nil {
			a.t.Fatal(err)
		}
		a.key = k
	}
	kder, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		a.t.Fatal(err)
	}
	cert, key = filepath.Join(a.dir, name+".pem"), filepath.Join(a.dir, name+".key")
	for file, b := range map[string]*pem.Block{cert: {Type: "CERTIFICATE", Bytes: der}, key: {Type: "EC PRIVATE KEY", Bytes: kder}} {
		if err := os.WriteFile(file, pem.EncodeToMemory(b), 0o600); err != nil {
			a.t.Fatal(err)
		}
	}
	return cert, key
}

// TestClientCertificates serves with a client CA: a connection has to
// bring a certificate it signed, and the handler hears whose it is.
func TestClientCertificates(t *testing.T) {
	ours, theirs := newAuthority(t, "ours"), newAuthority(t, "theirs")
	scert, skey := ours.issue("server", []net.IP{net.IPv4(127, 0, 0, 1)})
	acert, akey := ours.issue("alice", nil)
	mcert, mkey := theirs.issue("mallory", nil)

	s := &Server{ClientCA: ours.File}
	type who struct{}
	s.Auth = func(ctx context.Context, method string, c Caller) (context.Context, error) {
		if c.Cert == nil {
			return nil, Errorf(Unauthenticated, "no certificate")
		}
		return context.WithValue(ctx, who{}, c.Cert.Subject.CommonName+" "+c.Token), nil
	}
	s.Unary("/t.T/Who", func(ctx context.Context, req []byte) ([]byte, error) {
		name, _ := ctx.Value(who{}).(string)
		return []byte(name), nil
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, l, scert, skey) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	addr := "grpcs://" + l.Addr().String()
	call := func(o Options) (string, error) {
		t.Helper()
		o.CA = ours.File
		c, err := Dial(addr, o)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		short, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		b, err := c.Unary(short, "/t.T/Who", nil)
		return string(b), err
	}
	if got, err := call(Options{Cert: acert, Key: akey, Token: "tok"}); err != nil || got != "alice tok" {
		t.Errorf("with a certificate = %q, %v", got, err)
	}
	if got, err := call(Options{}); err == nil || Code(err) != Unavailable {
		t.Errorf("without a certificate = %q, %v", got, err)
	}
	if got, err := call(Options{Cert: mcert, Key: mkey}); err == nil || Code(err) != Unavailable {
		t.Errorf("with another authority's certificate = %q, %v", got, err)
	}

	// What can't work says so before anything connects or listens.
	if _, err := Dial(addr, Options{Cert: acert}); err == nil || !strings.Contains(err.Error(), "go together") {
		t.Errorf("a certificate without its key: %v", err)
	}
	if _, err := Dial(addr, Options{Cert: acert, Key: mkey}); err == nil || !strings.Contains(err.Error(), "the client certificate") {
		t.Errorf("a certificate with another's key: %v", err)
	}
	if _, err := Dial(addr, Options{CA: akey}); err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
		t.Errorf("a key as the CA: %v", err)
	}
	l2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if err := (&Server{ClientCA: ours.File}).Serve(ctx, l2, "", ""); err == nil || !strings.Contains(err.Error(), "take TLS") {
		t.Errorf("a client CA without TLS: %v", err)
	}
	if err := (&Server{ClientCA: akey}).Serve(ctx, l2, scert, skey); err == nil || !strings.Contains(err.Error(), "holds no PEM certificate") {
		t.Errorf("a key as the client CA: %v", err)
	}
}
