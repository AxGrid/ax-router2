package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"runtime/debug"
	"sync"
	"time"
)

// HandlerClient runs in Handler mode: each forwarded request is dispatched to
// the supplied http.Handler. WebSocket / Upgrade flows work via the standard
// http.Hijacker interface.
type HandlerClient struct {
	*Client
	handler http.Handler
}

// NewHandler builds a Client that calls h for every forwarded request.
func NewHandler(cfg Config, h http.Handler) (*HandlerClient, error) {
	if h == nil {
		return nil, errors.New("handler required")
	}
	hc := &HandlerClient{handler: h}
	c, err := newClient(cfg, hc)
	if err != nil {
		return nil, err
	}
	hc.Client = c
	return hc, nil
}

func (hc *HandlerClient) Serve(stream net.Conn) {
	defer stream.Close()
	br := bufio.NewReader(stream)
	req, err := http.ReadRequest(br)
	if err != nil {
		if err != io.EOF {
			hc.log.Printf("read request: %v", err)
		}
		return
	}
	// The immediate peer is the router; the real caller is in X-Forwarded-For.
	req.RemoteAddr = stream.RemoteAddr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req = req.WithContext(ctx)

	rw := newStreamRW(stream, br)
	rw.head = req.Method == http.MethodHead
	rw.watch = newCloseWatcher(stream, br, func() {
		cancel()
		_ = stream.SetWriteDeadline(time.Unix(1, 0))
	})
	// The watcher may only touch br once the body has been consumed.
	if req.Body == nil || req.Body == http.NoBody {
		rw.watch.start()
	} else {
		req.Body = &watchedBody{ReadCloser: req.Body, onEOF: rw.watch.start}
	}

	// As in net/http, a panicking handler must not take the process down.
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				hc.log.Printf("ax-router-client: panic serving %s: %v\n%s", req.URL.Path, p, debug.Stack())
			}
			if !rw.wroteHeader && !rw.hijacked {
				http.Error(rw, "internal server error", http.StatusInternalServerError)
				rw.finish()
			}
			// Otherwise leave the response unterminated so it reads as broken.
		}
	}()
	hc.handler.ServeHTTP(rw, req)
	rw.finish()
}

// closeWatcher notices the router closing the stream while a handler runs, by
// waiting for a byte that never comes on a one-request stream.
type closeWatcher struct {
	stream  net.Conn
	br      *bufio.Reader
	onClose func()

	mu      sync.Mutex
	stopped bool
	done    chan struct{} // nil until started
}

func newCloseWatcher(stream net.Conn, br *bufio.Reader, onClose func()) *closeWatcher {
	return &closeWatcher{stream: stream, br: br, onClose: onClose}
}

func (w *closeWatcher) start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.done != nil {
		return
	}
	done := make(chan struct{})
	w.done = done
	go func() {
		defer close(done)
		_, err := w.br.Peek(1)
		w.mu.Lock()
		stopped := w.stopped
		w.mu.Unlock()
		if err != nil && !stopped {
			w.onClose()
		}
	}()
}

// stop hands exclusive use of br back to the caller (for Hijack).
func (w *closeWatcher) stop() {
	w.mu.Lock()
	w.stopped = true
	done := w.done
	w.mu.Unlock()
	if done == nil {
		return
	}
	_ = w.stream.SetReadDeadline(time.Unix(1, 0))
	<-done
	_ = w.stream.SetReadDeadline(time.Time{})
}

type watchedBody struct {
	io.ReadCloser
	onEOF func()
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.onEOF()
	}
	return n, err
}

// streamRW is an http.ResponseWriter that writes an HTTP/1.1 response onto a
// raw stream. It supports http.Flusher and http.Hijacker (for WebSocket).
type streamRW struct {
	stream net.Conn
	br     *bufio.Reader
	bw     *bufio.Writer

	header http.Header
	status int

	wroteHeader bool
	chunked     bool
	chunkedW    io.WriteCloser // when chunked, writes go through this
	hijacked    bool
	noBody      bool
	head        bool // HEAD request: headers only
	watch       *closeWatcher
}

func newStreamRW(stream net.Conn, br *bufio.Reader) *streamRW {
	return &streamRW{
		stream: stream,
		br:     br,
		bw:     bufio.NewWriter(stream),
		header: make(http.Header),
	}
}

func (s *streamRW) Header() http.Header { return s.header }

func (s *streamRW) WriteHeader(code int) {
	if s.wroteHeader || s.hijacked {
		return
	}
	// 1xx (other than 101) precedes the real response, which has its own
	// headers; the router drops it anyway.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		return
	}
	s.wroteHeader = true
	s.status = code

	// Decide framing. If the handler set Content-Length or
	// Transfer-Encoding, trust it. Otherwise default to chunked so streaming
	// (SSE etc.) works without buffering.
	switch code {
	case http.StatusSwitchingProtocols, http.StatusNoContent, http.StatusNotModified:
		s.noBody = true
	default:
		if s.head {
			s.noBody = true
			break
		}
		if s.header.Get("Content-Length") == "" && s.header.Get("Transfer-Encoding") == "" {
			s.header.Set("Transfer-Encoding", "chunked")
			s.chunked = true
		}
	}
	// One stream = one request. Tell the peer we won't reuse it.
	s.header.Set("Connection", "close")

	fmt.Fprintf(s.bw, "HTTP/1.1 %d %s\r\n", code, http.StatusText(code))
	_ = s.header.Write(s.bw)
	_, _ = s.bw.WriteString("\r\n")

	if s.chunked {
		s.chunkedW = httputil.NewChunkedWriter(s.bw)
	}
}

func (s *streamRW) Write(p []byte) (int, error) {
	if s.hijacked {
		return 0, errors.New("Write after Hijack")
	}
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	if s.noBody {
		return len(p), nil
	}
	if s.chunked {
		n, err := s.chunkedW.Write(p)
		if err != nil {
			return n, err
		}
		// Flush so chunks go out promptly (SSE-friendly).
		if err := s.bw.Flush(); err != nil {
			return n, err
		}
		return n, nil
	}
	n, err := s.bw.Write(p)
	if err != nil {
		return n, err
	}
	return n, s.bw.Flush()
}

// Flush implements http.Flusher.
func (s *streamRW) Flush() {
	if s.hijacked {
		return
	}
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	_ = s.bw.Flush()
}

// Hijack implements http.Hijacker so handlers (e.g. gorilla/websocket) can
// take over the connection for a protocol upgrade.
func (s *streamRW) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if s.hijacked {
		return nil, nil, errors.New("already hijacked")
	}
	if s.wroteHeader {
		return nil, nil, errors.New("Hijack after WriteHeader")
	}
	s.watch.stop()
	s.hijacked = true
	if err := s.bw.Flush(); err != nil {
		return nil, nil, err
	}
	rw := bufio.NewReadWriter(s.br, s.bw)
	return s.stream, rw, nil
}

// finish writes any pending framing bits (e.g. chunked terminator) and flushes.
func (s *streamRW) finish() {
	if s.hijacked {
		return
	}
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	if s.chunked && s.chunkedW != nil {
		_ = s.chunkedW.Close() // writes "0\r\n"
		_, _ = s.bw.WriteString("\r\n")
	}
	_ = s.bw.Flush()
}

// Compile-time interface checks.
var (
	_ http.ResponseWriter = (*streamRW)(nil)
	_ http.Flusher        = (*streamRW)(nil)
	_ http.Hijacker       = (*streamRW)(nil)
)
