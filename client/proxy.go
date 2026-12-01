package client

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// ProxyClient runs in Proxy mode: each forwarded request is dialed onward to
// TargetURL byte-for-byte. Both regular HTTP and Upgrade flows (WebSocket) go
// through the same code path.
type ProxyClient struct {
	*Client
	target *url.URL

	// HostRewrite, if true, rewrites Host: to the target's host. Default
	// false — keeps the original Host so apps can inspect the public name.
	HostRewrite bool

	// DialTimeout for the local target connection.
	DialTimeout time.Duration

	// TLSConfig used when target.Scheme == "https" / "wss".
	TLSConfig *tls.Config
}

// NewProxy builds a Client that forwards each incoming request to targetURL.
func NewProxy(cfg Config, targetURL string) (*ProxyClient, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return nil, fmt.Errorf("parse target: %w", err)
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("target URL is missing host")
	}
	pc := &ProxyClient{target: u, DialTimeout: 5 * time.Second}
	c, err := newClient(cfg, pc)
	if err != nil {
		return nil, err
	}
	pc.Client = c
	return pc, nil
}

func (pc *ProxyClient) Serve(stream net.Conn) {
	defer stream.Close()
	br := bufio.NewReader(stream)
	req, err := http.ReadRequest(br)
	if err != nil {
		if err != io.EOF {
			pc.log.Printf("proxy: read request: %v", err)
		}
		return
	}

	addr := pc.target.Host
	if pc.target.Port() == "" {
		addr = net.JoinHostPort(pc.target.Hostname(), defaultPort(pc.target.Scheme))
	}

	var conn net.Conn
	useTLS := pc.target.Scheme == "https" || pc.target.Scheme == "wss"
	d := net.Dialer{Timeout: pc.DialTimeout}
	if useTLS {
		conn, err = tls.DialWithDialer(&d, "tcp", addr, pc.TLSConfig)
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		pc.log.Printf("proxy: dial %s: %v", addr, err)
		writeBadGateway(stream)
		return
	}
	defer conn.Close()

	if pc.HostRewrite {
		req.Host = pc.target.Host
	}
	// The router already answered 100-continue.
	req.Header.Del("Expect")
	// One stream per request, so no keep-alive upstream. An upgrade needs its
	// Connection header intact.
	if req.Header.Get("Upgrade") == "" {
		req.Header.Set("Connection", "close")
		req.Close = true
	}

	// Request runs concurrently with the response: the upstream may answer
	// before consuming the whole upload.
	go func() {
		if err := req.Write(conn); err != nil {
			// The upstream may still have sent a response worth relaying.
			return
		}
		// Upgraded traffic, plus whatever br buffered. EOF means the router is
		// done with this stream (e.g. the caller left): release the upstream.
		_, _ = io.Copy(conn, br)
		_ = conn.Close()
		_ = stream.SetWriteDeadline(time.Unix(1, 0))
	}()
	_, _ = io.Copy(stream, conn)
}

func defaultPort(scheme string) string {
	switch scheme {
	case "https", "wss":
		return "443"
	default:
		return "80"
	}
}

func writeBadGateway(w io.Writer) {
	const body = "bad gateway: upstream unreachable\n"
	fmt.Fprintf(w, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: %d\r\nContent-Type: text/plain; charset=utf-8\r\nConnection: close\r\n\r\n%s",
		len(body), body)
}
