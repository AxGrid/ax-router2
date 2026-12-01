package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/axgrid/ax-router2/client"
	"github.com/axgrid/ax-router2/server"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func serve(t *testing.T, cfg *server.Config) context.Context {
	t.Helper()
	cfg.PublicAddr, cfg.ControlAddr = freeAddr(t), freeAddr(t)
	cfg.BaseDomain, cfg.ReconnectGrace = "router.test", 500*time.Millisecond
	srv, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() { _ = srv.Run(ctx) }()
	waitListen(t, cfg.PublicAddr)
	waitListen(t, cfg.ControlAddr)
	return ctx
}

func quiet(cfg client.Config) client.Config {
	cfg.ReconnectMin, cfg.ReconnectMax = 20*time.Millisecond, 100*time.Millisecond
	cfg.Logger = log.New(io.Discard, "", 0)
	return cfg
}

func request(ctx context.Context, pub, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+pub+path, body)
	if err != nil {
		return nil, err
	}
	req.Host = "foo.router.test"
	return http.DefaultClient.Do(req)
}

func state(t *testing.T, pub string) server.StatsSnapshot {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+pub+"/__router/api/state", nil)
	req.Host = "router.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st server.State
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil || len(st.Services) == 0 {
		t.Fatalf("state: %v %+v", err, st)
	}
	return st.Services[0]
}

func echoWS(w http.ResponseWriter, r *http.Request) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	c, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	for {
		mt, m, err := c.ReadMessage()
		if err != nil {
			return
		}
		if c.WriteMessage(mt, m) != nil {
			return
		}
	}
}

func checkWS(t *testing.T, pub string) {
	t.Helper()
	d := websocket.Dialer{HandshakeTimeout: 3 * time.Second, NetDial: func(_, _ string) (net.Conn, error) { return net.Dial("tcp", pub) }}
	for i := 0; i < 5; i++ {
		c, resp, err := d.Dial("ws://foo.router.test/ws", nil)
		if err != nil {
			t.Fatalf("dial: %v (%v)", err, resp)
		}
		_ = c.WriteMessage(websocket.TextMessage, []byte("hi"))
		if _, m, err := c.ReadMessage(); err != nil || string(m) != "hi" {
			t.Fatalf("echo: %q %v", m, err)
		}
		_ = c.Close()
	}
	eventually(t, "websockets released", func() bool { return state(t, pub).WSActive == 0 })
	if st := state(t, pub); st.WSUpgrades != 5 {
		t.Errorf("upgrades=%d", st.WSUpgrades)
	}
}

// startMode runs h behind the router in handler or proxy mode.
func startMode(t *testing.T, mode string, h http.Handler) string {
	t.Helper()
	cfg := &server.Config{Tokens: map[string]string{"tok": "foo"}}
	ctx := serve(t, cfg)
	cc := quiet(client.Config{ServerAddr: cfg.ControlAddr, Token: "tok"})
	var run func(context.Context) error
	if mode == "proxy" {
		up := httptest.NewServer(h)
		t.Cleanup(func() { up.CloseClientConnections(); up.Close() })
		c, err := client.NewProxy(cc, up.URL)
		if err != nil {
			t.Fatal(err)
		}
		run = c.Run
	} else {
		c, err := client.NewHandler(cc, h)
		if err != nil {
			t.Fatal(err)
		}
		run = c.Run
	}
	go func() { _ = run(ctx) }()
	eventually(t, "client registered", func() bool {
		resp, err := request(ctx, cfg.PublicAddr, "GET", "/ping", nil)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode != http.StatusBadGateway
	})
	return cfg.PublicAddr
}

func bothModes(t *testing.T, h http.HandlerFunc, f func(t *testing.T, pub string)) {
	for _, mode := range []string{"handler", "proxy"} {
		t.Run(mode, func(t *testing.T) { f(t, startMode(t, mode, h)) })
	}
}

func TestWebSocket(t *testing.T) { bothModes(t, echoWS, checkWS) }

func TestCallerDisconnectReleasesIdleStream(t *testing.T) {
	var mu sync.Mutex
	active := 0
	h := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sse" {
			return
		}
		mu.Lock()
		active++
		mu.Unlock()
		fmt.Fprint(w, "hi\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		mu.Lock()
		active--
		mu.Unlock()
	}
	bothModes(t, h, func(t *testing.T, pub string) {
		for i := 0; i < 5; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			resp, err := request(ctx, pub, "GET", "/sse", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = resp.Body.Read(make([]byte, 3))
			cancel()
			resp.Body.Close()
		}
		eventually(t, "router released streams", func() bool { return state(t, pub).HTTPActive == 0 })
		eventually(t, "service handlers cancelled", func() bool { mu.Lock(); defer mu.Unlock(); return active == 0 })
	})
}

func TestExpectContinueUpload(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprint(w, len(b))
	}
	bothModes(t, h, func(t *testing.T, pub string) {
		req, _ := http.NewRequest("POST", "http://"+pub+"/up", bytes.NewReader(make([]byte, 3<<20)))
		req.Host = "foo.router.test"
		req.Header.Set("Expect", "100-continue")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(b) != "3145728" {
			t.Fatalf("status=%d body=%q", resp.StatusCode, b)
		}
	})
}

func TestEarlyResponseToUpload(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	bothModes(t, h, func(t *testing.T, pub string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if resp, err := request(ctx, pub, "POST", "/", bytes.NewReader(make([]byte, 5<<20))); err == nil {
			resp.Body.Close()
		}
		eventually(t, "stream released", func() bool { return state(t, pub).HTTPActive == 0 })
	})
}

func TestForwardedHeaders(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s", r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-Host"))
	}
	bothModes(t, h, func(t *testing.T, pub string) {
		req, _ := http.NewRequest("GET", "http://"+pub+"/", nil)
		req.Host = "foo.router.test"
		req.Header.Set("X-Forwarded-For", "6.6.6.6") // spoofed
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "127.0.0.1|http|foo.router.test" {
			t.Fatalf("got %q", b)
		}
	})
}

func TestHandlerPanicAndTruncation(t *testing.T) {
	pub := startMode(t, "handler", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/early":
			panic("boom")
		case "/late":
			fmt.Fprint(w, "partial")
			panic("boom")
		}
		fmt.Fprint(w, "ok")
	}))
	resp, err := request(context.Background(), pub, "GET", "/early", nil)
	if err != nil || resp.StatusCode != 500 {
		t.Fatalf("early: %v %v", resp, err)
	}
	resp.Body.Close()
	resp, err = request(context.Background(), pub, "GET", "/late", nil)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Error("truncated response must not look complete")
	}
	resp, err = request(context.Background(), pub, "GET", "/", nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("client died: %v %v", resp, err)
	}
	resp.Body.Close()
}

func TestControlTLS(t *testing.T) {
	tmp := httptest.NewTLSServer(nil)
	defer tmp.Close()
	dir := t.TempDir()
	key, err := x509.MarshalPKCS8PrivateKey(tmp.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tmp.Certificate().Raw}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600)

	cfg := &server.Config{
		Tokens: map[string]string{"t1": "foo", "t2": "bar", "t3": "bad"},
		TLS:    server.TLSConfig{Mode: server.TLSFile, CertFile: certFile, KeyFile: keyFile},
	}
	ctx := serve(t, cfg)
	roots := x509.NewCertPool()
	roots.AddCert(tmp.Certificate())
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	for _, cc := range []client.Config{
		{Token: "t1", TLS: true, TLSConfig: &tls.Config{RootCAs: roots}},
		{Token: "t2"},            // plaintext clients keep working
		{Token: "t3", TLS: true}, // untrusted certificate
	} {
		cc.ServerAddr = cfg.ControlAddr
		c, err := client.NewHandler(quiet(cc), ok)
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = c.Run(ctx) }()
	}
	status := func(svc string) int {
		req, _ := http.NewRequest("GET", "http://"+cfg.PublicAddr+"/", nil)
		req.Host = svc + ".router.test"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, svc := range []string{"foo", "bar"} {
		eventually(t, svc+" reachable", func() bool { return status(svc) == 200 })
	}
	if status("bad") != http.StatusBadGateway {
		t.Error("client accepted an untrusted certificate")
	}
}

func TestTokenRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	// Replace by rename, as editors and deploy tools do.
	write := func(s string) {
		if err := os.WriteFile(path+".tmp", []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"tok":"foo"}`)
	t.Setenv("AXR_BASE_DOMAIN", "router.test")
	t.Setenv("AXR_TOKENS", "")
	t.Setenv("AXR_TOKENS_FILE", path)
	cfg, err := server.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := serve(t, cfg)
	c, _ := client.NewHandler(quiet(client.Config{ServerAddr: cfg.ControlAddr, Token: "tok"}),
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") }))
	go func() { _ = c.Run(ctx) }()
	status := func() int {
		resp, err := request(ctx, cfg.PublicAddr, "GET", "/", nil)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	eventually(t, "connected", func() bool { return status() == 200 })
	time.Sleep(200 * time.Millisecond)
	write(`{"other":"bar"}`)
	eventually(t, "revoked client dropped", func() bool { return status() == http.StatusBadGateway })
	write(`{"tok":"foo"}`)
	eventually(t, "second rename noticed", func() bool { return status() == 200 })
}

func TestBackoffResets(t *testing.T) {
	cfg := &server.Config{Tokens: map[string]string{"tok": "foo"}}
	ctx := serve(t, cfg)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conns := make(chan net.Conn, 16)
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", cfg.ControlAddr)
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(a, b) }()
			go func() { _, _ = io.Copy(b, a) }()
			conns <- a
		}
	}()
	pr, pw := io.Pipe()
	var mu sync.Mutex
	var logs strings.Builder
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := pr.Read(buf)
			mu.Lock()
			logs.Write(buf[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	c, _ := client.NewHandler(client.Config{
		ServerAddr: ln.Addr().String(), Token: "tok",
		ReconnectMin: 20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond, Logger: log.New(pw, "", 0),
	}, http.NotFoundHandler())
	go func() { _ = c.Run(ctx) }()
	for i := 0; i < 4; i++ {
		conn := <-conns
		time.Sleep(150 * time.Millisecond) // a healthy session
		conn.Close()
	}
	eventually(t, "4 reconnects at the floor", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(logs.String(), "reconnect in 20ms") >= 4
	})
}
