package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"

	"github.com/axgrid/ax-router2/client"
	"github.com/axgrid/ax-router2/internal/protocol"
)

// fakeCA is an in-process certmagic issuer that records what it signed.
type fakeCA struct {
	mu     sync.Mutex
	issued []string
	key    *ecdsa.PrivateKey
	cert   *x509.Certificate
}

func newFakeCA(t *testing.T) *fakeCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &fakeCA{key: key, cert: cert}
}

func (f *fakeCA) IssuerKey() string { return "fake" }

func (f *fakeCA) sign(names []string, pub any) ([]byte, error) {
	return x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(80 * 24 * time.Hour),
	}, f.cert, pub, f.key)
}

func (f *fakeCA) Issue(_ context.Context, csr *x509.CertificateRequest) (*certmagic.IssuedCertificate, error) {
	f.mu.Lock()
	f.issued = append(f.issued, csr.DNSNames...)
	f.mu.Unlock()
	der, err := f.sign(csr.DNSNames, csr.PublicKey)
	if err != nil {
		return nil, err
	}
	return &certmagic.IssuedCertificate{
		Certificate: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}, nil
}

func wildcardConfig(t *testing.T) *Config {
	return &Config{
		BaseDomain:     "router.test",
		PublicAddr:     "127.0.0.1:0",
		ReconnectGrace: 200 * time.Millisecond,
		Tokens:         map[string]string{"any": "*", "bound": "foo"},
		TLS: TLSConfig{
			Wildcard: true, WildcardDomain: "wc.router.test",
			DNSProvider: "digitalocean", DigitalOceanToken: "unused", DNSCache: t.TempDir(),
		},
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWildcardEndToEnd(t *testing.T) {
	ca := newFakeCA(t)

	// Regular hosts use mode=file with a cert for foo.router.test only.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := ca.sign([]string{"foo.router.test"}, &key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := wildcardConfig(t)
	cfg.PublicAddr, cfg.PublicTLSAddr, cfg.ControlAddr = freePort(t), freePort(t), freePort(t)
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.tls = srv.wildcard.wrapTLS(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"h2", "http/1.1"},
	})
	srv.wildcard.cfg.Issuers = []certmagic.Issuer{ca}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()

	start := func(reply string, wildcard bool) {
		c, err := client.NewHandler(client.Config{
			ServerAddr: cfg.ControlAddr, Token: "any", Service: "foo", Wildcard: wildcard,
			ReconnectMin: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond,
			Logger: log.New(io.Discard, "", 0),
		}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, reply) }))
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = c.Run(ctx) }()
	}
	start("regular", false)
	start("wildcard", true)
	eventually(t, "both clients registered side by side", func() bool {
		return srv.registry.HasService("foo") && srv.registry.HasService("foo.wc.router.test")
	})
	eventually(t, "wildcard cert", func() bool {
		return srv.wildcard.certs.Status("*.wc.router.test").Status == IssuanceReady
	})

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", cfg.PublicTLSAddr)
		},
	}}
	for host, want := range map[string]string{"foo.router.test": "regular", "foo.wc.router.test": "wildcard"} {
		resp, err := hc.Get("https://" + host + "/")
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != want {
			t.Errorf("%s: got %q want %q", host, body, want)
		}
		if resp.ProtoMajor != 2 {
			t.Errorf("%s: negotiated %s, want HTTP/2", host, resp.Proto)
		}
	}
	// A wildcard spans one label only.
	if resp, err := hc.Get("https://api.foo.wc.router.test/"); err == nil {
		resp.Body.Close()
		t.Error("deeper subdomain must not get a certificate")
	}
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if got := strings.Join(ca.issued, ","); got != "*.wc.router.test" {
		t.Errorf("issued %q, want only the wildcard", got)
	}
}

// handshake runs handleControl against an in-memory client.
func handshake(t *testing.T, srv *Server, h protocol.Hello) (byte, protocol.Ack) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close() })
	go srv.handleControl(b)
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	if err := protocol.WriteHello(a, h); err != nil {
		t.Fatal(err)
	}
	st, ack, err := protocol.ReadAck(a)
	if err != nil {
		t.Fatal(err)
	}
	return st, ack
}

func TestWildcardHandshake(t *testing.T) {
	srv, err := New(wildcardConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if st, ack := handshake(t, srv, protocol.Hello{Token: "bound", Wildcard: true}); st != protocol.StatusOK ||
		!ack.Wildcard || ack.Host != "foo.wc.router.test" {
		t.Errorf("wildcard: status=%d ack=%+v", st, ack)
	}
	if st, ack := handshake(t, srv, protocol.Hello{Token: "bound"}); st != protocol.StatusOK ||
		ack.Wildcard || ack.Host != "foo.router.test" {
		t.Errorf("regular: status=%d ack=%+v", st, ack)
	}
	if st, _ := handshake(t, srv, protocol.Hello{Token: "any", Service: "wc"}); st != protocol.StatusBadRequest {
		t.Errorf("zone label must be reserved, status=%d", st)
	}
	off := newServerForTest(t, "router.test", "any", "*")
	if st, _ := handshake(t, off, protocol.Hello{Token: "any", Service: "foo", Wildcard: true}); st != protocol.StatusBadRequest {
		t.Errorf("wildcard must be rejected when disabled, status=%d", st)
	}
	if st, _ := handshake(t, off, protocol.Hello{Token: "any", Service: "wc"}); st != protocol.StatusOK {
		t.Errorf("wc is an ordinary name when disabled, status=%d", st)
	}
}

// A server predating the flag acks without echoing it; Run must stop.
func TestWildcardOldServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_, _ = protocol.ReadHello(c)
		_ = protocol.WriteAck(c, protocol.StatusOK, protocol.Ack{Service: "foo"})
	}()
	c, _ := client.NewHandler(client.Config{ServerAddr: ln.Addr().String(), Token: "t", Wildcard: true}, http.NotFoundHandler())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Run(ctx); !errors.Is(err, client.ErrWildcardUnsupported) {
		t.Fatalf("got %v", err)
	}
}

func TestWildcardPendingPageAndStates(t *testing.T) {
	srv, err := New(wildcardConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	get := func(h http.Handler, host string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		h.ServeHTTP(rec, r)
		return rec
	}
	redir := srv.httpsRedirector(srv.publicHandler())
	if rec := get(redir, "foo.wc.router.test"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("pending zone: %d", rec.Code)
	}
	if rec := get(redir, "foo.router.test"); rec.Code != http.StatusMovedPermanently {
		t.Errorf("regular host must be unaffected: %d", rec.Code)
	}
	if rec := get(srv.publicHandler(), "wc.router.test"); rec.Code != http.StatusNotFound {
		t.Errorf("zone apex: %d", rec.Code)
	}
	ev := func(name string, d map[string]any) { _ = srv.wildcard.onCertEvent(context.Background(), name, d) }
	status := func() IssuanceStatus { return srv.wildcard.certs.Status("*.wc.router.test").Status }
	ev("cert_failed", map[string]any{"error": errors.New("dns")})
	if status() != IssuanceError {
		t.Error("want error")
	}
	ev("cached_managed_cert", nil)
	ev("cert_failed", map[string]any{"renewal": true, "error": errors.New("dns")})
	if status() != IssuanceReady {
		t.Error("failed renewal must keep ready")
	}
	if rec := get(redir, "foo.wc.router.test"); rec.Code != http.StatusMovedPermanently {
		t.Errorf("ready zone: %d", rec.Code)
	}
}

func TestWildcardConfig(t *testing.T) {
	base := func() *Config {
		return &Config{BaseDomain: "r.axgrid.com", PublicTLSAddr: ":443", TLS: TLSConfig{
			Mode: TLSAutocert, Wildcard: true, DNSProvider: "digitalocean", DigitalOceanToken: "x"}}
	}
	for in, want := range map[string]string{
		"": "wc.r.axgrid.com", "wc.axgrid.com": "wc.axgrid.com", "*.WC.axgrid.com.": "wc.axgrid.com",
	} {
		c := base()
		c.TLS.WildcardDomain = in
		if err := c.validateWildcard(); err != nil || c.TLS.WildcardDomain != want {
			t.Errorf("%q: got %q err=%v", in, c.TLS.WildcardDomain, err)
		}
	}
	for name, mut := range map[string]func(*Config){
		"zone contains base": func(c *Config) { c.TLS.WildcardDomain = "axgrid.com" },
		"zone equals base":   func(c *Config) { c.TLS.WildcardDomain = "r.axgrid.com" },
		"tls off":            func(c *Config) { c.TLS.Mode = TLSOff },
		"no tls addr":        func(c *Config) { c.PublicTLSAddr = "" },
		"no provider":        func(c *Config) { c.TLS.DNSProvider = "" },
		"no token":           func(c *Config) { c.TLS.DigitalOceanToken = "" },
	} {
		c := base()
		mut(c)
		if c.validateWildcard() == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
