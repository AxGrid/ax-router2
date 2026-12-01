package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// maxInformational bounds how many 1xx responses are skipped per request.
const maxInformational = 8

// forward proxies one request through a yamux stream to the target client.
// Bodies are streamed, nothing is fully buffered. A 101 response turns the
// connection into a raw byte pipe (WebSocket and friends); anything else is
// delivered as ordinary HTTP, including a refused upgrade.
func forward(w http.ResponseWriter, r *http.Request, sess *Session, trustForwarded bool) {
	start := time.Now()
	stream, err := sess.OpenStream()
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer abortStream(stream)
	// Without this an idle response (SSE, long poll) would pin the stream
	// after the caller has gone.
	stop := context.AfterFunc(r.Context(), func() { abortStream(stream) })
	defer stop()

	upgrade := isUpgrade(r)
	if !upgrade {
		sess.Stats.HTTPStreamStart()
		defer sess.Stats.HTTPStreamEnd()
	}

	out := r.Clone(r.Context())
	// net/http already answers 100-continue towards the caller.
	out.Header.Del("Expect")
	setForwardedHeaders(out, r, trustForwarded)

	cw := &counter{Conn: stream}
	// Write the request asynchronously so a slow upload doesn't block reading
	// the response (e.g. a service that 401s before the upload is finished).
	// If it is still running when we return, abortStream unblocks it.
	go func() { _ = out.Write(cw) }()

	br := bufio.NewReader(cw)
	resp, err := readFinalResponse(br, r)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusSwitchingProtocols {
		if !upgrade {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		stop()
		pipeUpgraded(w, resp, br, cw, sess)
		return
	}

	dst := w.Header()
	for k, vv := range resp.Header {
		dst[k] = vv
	}
	w.WriteHeader(resp.StatusCode)
	err = streamBody(w, resp.Body)
	sess.Stats.HTTPCompleted(time.Since(start), cw.written.Load(), cw.read.Load())
	if err != nil {
		// The response is truncated; returning normally would make it look
		// complete to the caller.
		panic(http.ErrAbortHandler)
	}
}

// readFinalResponse skips 1xx responses other than 101.
func readFinalResponse(br *bufio.Reader, r *http.Request) (*http.Response, error) {
	for i := 0; i <= maxInformational; i++ {
		resp, err := http.ReadResponse(br, r)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 || resp.StatusCode == http.StatusSwitchingProtocols {
			return resp, nil
		}
	}
	return nil, errors.New("too many informational responses")
}

func streamBody(w http.ResponseWriter, body io.Reader) error {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// pipeUpgraded relays a 101 response and then shuttles bytes both ways until
// either side closes.
func pipeUpgraded(w http.ResponseWriter, resp *http.Response, br *bufio.Reader, cw *counter, sess *Session) {
	hij, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacker not supported", http.StatusInternalServerError)
		return
	}
	pub, pubBuf, err := hij.Hijack()
	if err != nil {
		return
	}
	defer pub.Close()

	sess.Stats.WSStart()
	defer sess.Stats.WSEnd()
	report := func() { sess.Stats.AddWSBytes(cw.written.Swap(0), cw.read.Swap(0)) }
	defer report()

	fmt.Fprintf(pubBuf, "HTTP/1.1 %s\r\n", resp.Status)
	_ = resp.Header.Write(pubBuf)
	_, _ = pubBuf.WriteString("\r\n")
	if err := pubBuf.Flush(); err != nil {
		return
	}

	// Both copies read through their bufio.Reader, so bytes buffered during
	// the handshake are not lost.
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(cw, pubBuf.Reader); done <- struct{}{} }()
	go func() { _, _ = io.Copy(pub, br); done <- struct{}{} }()

	// Report periodically so the dashboard moves while the socket is open.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			report()
		case <-done:
			// One direction ended: tear down both and wait for the other.
			abortStream(cw.Conn)
			_ = pub.Close()
			<-done
			return
		}
	}
}

// abortStream closes a stream and unblocks any pending Read/Write on it;
// yamux's Close alone does not wake a local reader.
func abortStream(s net.Conn) {
	_ = s.SetDeadline(time.Unix(1, 0))
	_ = s.Close()
}

// setForwardedHeaders tells the service who called and how. Unless the router
// sits behind a trusted proxy, caller-supplied values are discarded.
func setForwardedHeaders(out, in *http.Request, trust bool) {
	h := out.Header
	if !trust {
		for _, k := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip"} {
			h.Del(k)
		}
	}
	if ip, _, err := net.SplitHostPort(in.RemoteAddr); err == nil {
		if prior := strings.Join(h.Values("X-Forwarded-For"), ", "); prior != "" {
			h.Set("X-Forwarded-For", prior+", "+ip)
		} else {
			h.Set("X-Forwarded-For", ip)
		}
	}
	if h.Get("X-Forwarded-Host") == "" {
		h.Set("X-Forwarded-Host", in.Host)
	}
	if h.Get("X-Forwarded-Proto") == "" {
		proto := "http"
		if in.TLS != nil {
			proto = "https"
		}
		h.Set("X-Forwarded-Proto", proto)
	}
}

// counter wraps a net.Conn and tracks bytes Read / Written for stats
// reporting. Safe for concurrent Read/Write because each direction has its
// own atomic counter.
type counter struct {
	net.Conn
	read    atomic.Uint64
	written atomic.Uint64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.read.Add(uint64(n))
	}
	return n, err
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.written.Add(uint64(n))
	}
	return n, err
}

// isUpgrade reports whether the request is an HTTP/1.1 protocol upgrade
// (WebSocket, h2c, etc.).
func isUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Connection"), "upgrade") {
		// Connection may be a comma-separated list (e.g. "keep-alive, Upgrade").
		conn := strings.ToLower(r.Header.Get("Connection"))
		hasUpgrade := false
		for _, tok := range strings.Split(conn, ",") {
			if strings.TrimSpace(tok) == "upgrade" {
				hasUpgrade = true
				break
			}
		}
		if !hasUpgrade {
			return false
		}
	}
	return r.Header.Get("Upgrade") != ""
}
