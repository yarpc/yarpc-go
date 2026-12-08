// Copyright (c) 2026 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package http

import (
	"bufio"
	"io"
	"net"
	"net/http"

	intneth2 "go.uber.org/yarpc/internal/net/http2"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

// newBufferedH2CHandler keeps a read buffer on hijacked cleartext HTTP/2
// connections. h2c's own buffer only drains bytes left by the HTTP/1 parser;
// after that, the HTTP/2 framer reads frame headers and payloads separately
// from the socket. A persistent buffer combines those small reads.
// It serves h2c with prior knowledge itself, as h2c would, so that
// http.Server.ConnState gets the connections it serves: see h2cConnState.
// Those that the HTTP/2 shutdown helper closes once idle, it serves with
// noIdleCloseServer, if not nil, rather than server: x/net/http2 must not
// close them once idle itself.
func newBufferedH2CHandler(handler http.Handler, server, noIdleCloseServer *http2.Server) http.Handler {
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ordinary HTTP/1 handlers must retain the original writer's optional
		// interfaces, including Flusher and Hijacker.
		if buffered, ok := w.(*h2cReadBufferWriter); ok {
			w = buffered.ResponseWriter
		}
		handler.ServeHTTP(w, r)
	})
	h2cHandler := h2c.NewHandler(fallback, server)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Leave TLS connections and their connection state untouched. TLS
		// already buffers records; this buffer targets cleartext framing.
		// Ordinary HTTP/1 requests do not need a writer wrapper either.
		if r.TLS == nil && isH2CPriorKnowledge(r) {
			serveH2CPriorKnowledge(w, r, server, noIdleCloseServer, handler)
			return
		}
		if r.TLS == nil && len(r.Header["Upgrade"]) > 0 {
			if hijacker, ok := w.(http.Hijacker); ok {
				w = &h2cReadBufferWriter{ResponseWriter: w, Hijacker: hijacker}
			}
		}
		h2cHandler.ServeHTTP(w, r)
	})
}

// isH2CPriorKnowledge reports whether r starts the client preface of an h2c
// connection with prior knowledge (RFC 9113 §3.3), as h2c tells.
func isH2CPriorKnowledge(r *http.Request) bool {
	return r.Method == "PRI" && len(r.Header) == 0 && r.URL.Path == "*" && r.Proto == "HTTP/2.0"
}

// serveH2CPriorKnowledge serves the h2c connection with prior knowledge that
// r starts, as h2c does, but over an h2cReadBufferConn, which x/net/http2
// reports to http.Server.ConnState. It serves it with noIdleCloseServer, if
// not nil, if the HTTP/2 shutdown helper closes it once idle, and with server
// otherwise.
func serveH2CPriorKnowledge(w http.ResponseWriter, r *http.Request, server, noIdleCloseServer *http2.Server, handler http.Handler) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	// What is left of the client preface, after the HTTP/1 request it starts.
	const prefaceEnd = "SM\r\n\r\n"
	var end [len(prefaceEnd)]byte
	if _, err := io.ReadFull(rw, end[:]); err != nil || string(end[:]) != prefaceEnd {
		return
	}
	_ = rw.Flush()
	// Check after the full client preface was read: TrackedConn only starts
	// tracking the connection, and sets up idle closing, once it read all of it.
	if noIdleCloseServer != nil && closesOnceIdle(conn) {
		server = noIdleCloseServer
	}

	// Preserve rw: what the HTTP/1 parser read ahead must be read first.
	// bufio.NewReader uses a 4 KiB buffer per connection.
	c := &h2cReadBufferConn{Conn: conn, reader: bufio.NewReader(conn)}
	if rw.Reader.Buffered() > 0 {
		c.buffered = rw.Reader
	}
	baseConfig, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
	if !ok {
		baseConfig = new(http.Server)
	}
	server.ServeConn(c, &http2.ServeConnOpts{
		Context:          r.Context(),
		BaseConfig:       baseConfig,
		Handler:          handler,
		SawClientPreface: true,
	})
}

// closesOnceIdle reports whether the HTTP/2 shutdown helper closes conn once
// idle, gracefully.
func closesOnceIdle(conn net.Conn) bool {
	tc, ok := conn.(*intneth2.TrackedConn)
	return ok && tc.ClosesOnceIdle()
}

// h2cConnState lets the HTTP/2 shutdown helper close idle h2c connections
// gracefully: x/net/http2 reports when the connections that
// serveH2CPriorKnowledge gives it go idle, or active again, to
// http.Server.ConnState.
func h2cConnState(conn net.Conn, state http.ConnState) {
	if c, ok := conn.(*h2cReadBufferConn); ok {
		if tc, ok := c.Conn.(*intneth2.TrackedConn); ok {
			tc.ConnState(state)
		}
	}
}

type h2cReadBufferWriter struct {
	http.ResponseWriter
	http.Hijacker
}

func (w *h2cReadBufferWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.Hijacker.Hijack()
	if err != nil {
		return conn, rw, err
	}
	// Preserve rw: h2c must consume the HTTP/1 parser's buffered bytes before
	// switching to conn. bufio.NewReader uses a 4 KiB buffer per connection.
	return &h2cReadBufferConn{Conn: conn, reader: bufio.NewReader(conn)}, rw, nil
}

type h2cReadBufferConn struct {
	net.Conn
	buffered *bufio.Reader // read ahead by the HTTP/1 parser, to read first; nil once drained
	reader   *bufio.Reader
}

func (c *h2cReadBufferConn) Read(p []byte) (int, error) {
	if c.buffered != nil {
		if n := c.buffered.Buffered(); n > 0 {
			return c.buffered.Read(p[:min(n, len(p))])
		}
		c.buffered = nil
	}
	return c.reader.Read(p)
}
