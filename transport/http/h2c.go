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
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	intneth2 "go.uber.org/yarpc/internal/net/http2"
)

const (
	// http11NextProtoTLS is the ALPN protocol name for HTTP/1.1.
	http11NextProtoTLS = "http/1.1"
	// http2NextProtoTLS is the ALPN protocol name for HTTP/2 (RFC 9113 §3.3).
	http2NextProtoTLS = "h2"
	// http2ClientPreface is the HTTP/2 connection preface sent by clients (RFC 9113 §3.4).
	http2ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
)

var (
	errH2InitOnly = errors.New("http2 init only")
	aLongTimeAgo  = time.Unix(1, 0)
)

type h2InitListener struct{}

func (h2InitListener) Accept() (net.Conn, error) { return nil, errH2InitOnly }
func (h2InitListener) Close() error              { return nil }
func (h2InitListener) Addr() net.Addr            { return nil }

// initHTTP2WithoutIdleClose initializes s's bundled HTTP/2 server synchronously
// with HTTP/2 idle close disabled while keeping s.IdleTimeout intact for
// HTTP/1.1 keep-alive connections.
//
// net/http snapshots s.IdleTimeout (falling back to s.ReadTimeout when zero)
// into its internal HTTP/2 idle timeout once during Server.Serve's HTTP/2 setup
// (net/http/http2.go). When the HTTP/2 shutdown helper manages two-phase idle
// close on prior-knowledge h2c connections (RFC 9113 §6.8), net/http's own
// single-phase idle timer must be disabled so it does not race the helper.
func initHTTP2WithoutIdleClose(s *http.Server) error {
	origIdleTimeout := s.IdleTimeout
	s.IdleTimeout = -1
	err := s.Serve(h2InitListener{})
	s.IdleTimeout = origIdleTimeout
	if !errors.Is(err, errH2InitOnly) {
		return fmt.Errorf("failed to configure HTTP/2 server: %w", err)
	}
	return nil
}

// wrapH2Listener wraps l so that:
//   - cleartext HTTP/2 connections gain a persistent 4 KiB read buffer once the
//     24-byte HTTP/2 client preface is matched, avoiding separate socket reads
//     for every frame header and payload without allocating for HTTP/1.1; and
//   - TLS connections whose client offered no ALPN (NegotiatedProtocol == "")
//     are sniffed for the HTTP/2 prior-knowledge preface so net/http serves
//     them as HTTP/2 rather than falling back to HTTP/1.1.
func wrapH2Listener(l net.Listener, hasReadTimeout bool) net.Listener {
	return &h2Listener{
		Listener:       l,
		hasReadTimeout: hasReadTimeout,
	}
}

type h2Listener struct {
	net.Listener
	hasReadTimeout bool
}

func (l *h2Listener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if cs, ok := conn.(connectionStater); ok {
		if cs.ConnectionState().NegotiatedProtocol != "" {
			return conn, nil
		}
		return &tlsPriorKnowledgeConn{
			Conn:           conn,
			cs:             cs,
			hasReadTimeout: l.hasReadTimeout,
		}, nil
	}
	return &h2ReadBufferConn{Conn: conn}, nil
}

// h2ReadBufferConn keeps a persistent 4 KiB read buffer on cleartext HTTP/2
// connections. net/http's internal HTTP/2 framer reads frame headers and
// payloads directly from the net.Conn; buffering combines those small reads.
//
// Buffering activates only after the 24-byte HTTP/2 client preface has been
// read verbatim through Read, so HTTP/1.1 connections never allocate a
// bufio.Reader and net/http's preface peek never reads past the preface.
type h2ReadBufferConn struct {
	net.Conn
	sniffed     int
	passthrough bool
	reader      *bufio.Reader
}

func (c *h2ReadBufferConn) Read(p []byte) (int, error) {
	if c.reader != nil {
		return c.reader.Read(p)
	}
	if c.passthrough {
		return c.Conn.Read(p)
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		k := min(n, len(http2ClientPreface)-c.sniffed)
		if string(p[:k]) != http2ClientPreface[c.sniffed:c.sniffed+k] {
			c.passthrough = true
		} else {
			c.sniffed += k
			if c.sniffed == len(http2ClientPreface) {
				c.reader = bufio.NewReader(c.Conn)
			}
		}
	}
	return n, err
}

// CloseWrite forwards half-close to the underlying connection when supported.
func (c *h2ReadBufferConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// tlsPriorKnowledgeConn wraps an already-handshaken TLS connection whose peer
// did not negotiate an ALPN protocol. Go's net/http server selects HTTP/2 over
// TLS strictly from ConnectionState().NegotiatedProtocol == "h2" and only runs
// unencrypted preface detection when the connection is not TLS. During
// HandshakeContext (invoked by net/http before checking ConnectionState), this
// wrapper peeks at most the 24-byte HTTP/2 client preface — stopping on the
// first non-matching byte — and reports NegotiatedProtocol "h2" when matched,
// replaying the peeked bytes verbatim on subsequent Read calls.
type tlsPriorKnowledgeConn struct {
	net.Conn
	cs             connectionStater
	hasReadTimeout bool
	buf            [len(http2ClientPreface)]byte
	peeked         []byte
	peekErr        error
	isH2           bool
}

func (c *tlsPriorKnowledgeConn) HandshakeContext(ctx context.Context) error {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = c.Conn.SetReadDeadline(aLongTimeAgo)
	})
	defer stopCancel()

	n := 0
	for n < len(http2ClientPreface) {
		m, err := c.Conn.Read(c.buf[n:])
		if m > 0 {
			matched := string(c.buf[n:n+m]) == http2ClientPreface[n:n+m]
			n += m
			if !matched {
				c.peeked = c.buf[:n]
				c.peekErr = err
				return nil
			}
			if n == len(http2ClientPreface) {
				c.isH2 = true
				c.peeked = c.buf[:n]
				c.peekErr = err
				return nil
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.peeked = c.buf[:n]
			// net/http sets tlsHandshakeTimeout to min(ReadHeaderTimeout,
			// ReadTimeout, WriteTimeout). If only WriteTimeout was configured,
			// do not turn an idle pre-request wait into a read error; net/http
			// clears the deadline after HandshakeContext and falls back to HTTP/1.1.
			if n == 0 && !c.hasReadTimeout && errors.Is(err, os.ErrDeadlineExceeded) {
				return nil
			}
			c.peekErr = err
			return nil
		}
	}
	return nil
}

func (c *tlsPriorKnowledgeConn) ConnectionState() tls.ConnectionState {
	state := c.cs.ConnectionState()
	if c.isH2 {
		state.NegotiatedProtocol = http2NextProtoTLS
	}
	return state
}

func (c *tlsPriorKnowledgeConn) Read(p []byte) (int, error) {
	if len(c.peeked) > 0 {
		n := copy(p, c.peeked)
		c.peeked = c.peeked[n:]
		if len(c.peeked) == 0 {
			err := c.peekErr
			c.peekErr = nil
			return n, err
		}
		return n, nil
	}
	if c.peekErr != nil {
		err := c.peekErr
		c.peekErr = nil
		return 0, err
	}
	return c.Conn.Read(p)
}

// CloseWrite forwards half-close to the underlying connection when supported.
func (c *tlsPriorKnowledgeConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// h2cConnState forwards net/http ConnState transitions to TrackedConn so the
// HTTP/2 shutdown helper can close idle prior-knowledge h2c connections
// gracefully.
func h2cConnState(conn net.Conn, state http.ConnState) {
	if c, ok := conn.(*h2ReadBufferConn); ok {
		conn = c.Conn
	}
	if tc, ok := conn.(*intneth2.TrackedConn); ok {
		tc.ConnState(state)
	}
}
