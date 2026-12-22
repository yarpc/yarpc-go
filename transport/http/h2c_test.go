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
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

func TestBufferedH2CRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name    string
		http2   bool
		tls     bool
		upgrade bool
	}{
		{name: "HTTP1"},
		{name: "HTTP1 upgrade fallback", upgrade: true},
		{name: "prior knowledge", http2: true},
		{name: "TLS HTTP1", tls: true},
		{name: "TLS HTTP2", tls: true, http2: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, flusher := w.(http.Flusher)
				assert.True(t, flusher, "fallback must preserve optional writer interfaces")
				if r.ProtoMajor == 1 {
					_, hijacker := w.(http.Hijacker)
					assert.True(t, hijacker)
				}
				w.Header().Set("X-TLS", strconv.FormatBool(r.TLS != nil))
				data, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				_, err = w.Write(data)
				assert.NoError(t, err)
			})
			server := httptest.NewUnstartedServer(handler)
			var protos http.Protocols
			protos.SetHTTP1(true)
			if tt.http2 {
				protos.SetHTTP2(true)
				protos.SetUnencryptedHTTP2(true)
			}
			server.Config.Protocols = &protos
			server.EnableHTTP2 = tt.http2
			server.Listener = wrapH2Listener(server.Listener, false)
			if tt.tls {
				server.StartTLS()
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)
			client := server.Client()
			if tt.http2 && !tt.tls {
				client.Transport = &http2.Transport{
					AllowHTTP: true,
					DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
						var dialer net.Dialer
						return dialer.DialContext(ctx, network, addr)
					},
				}
			}
			client.Timeout = 5 * time.Second
			t.Cleanup(client.CloseIdleConnections)

			// Reuse the connection with bodies on either side of the buffer
			// size. Leftover buffered bytes must not corrupt the next request.
			for index, size := range []int{31, 128 * 1024, 17} {
				body := strings.Repeat(strconv.Itoa(index), size)
				request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(body))
				require.NoError(t, err)
				if tt.upgrade {
					request.Header.Set("Upgrade", "websocket")
					request.Header.Set("Connection", "Upgrade")
				}
				response, err := client.Do(request)
				require.NoError(t, err)
				data, readErr := io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
				require.NoError(t, readErr)
				assert.Equal(t, http.StatusOK, response.StatusCode)
				assert.Len(t, data, len(body))
				assert.True(t, bytes.Equal([]byte(body), data), "response must echo the complete request body")
				assert.Equal(t, strconv.FormatBool(tt.tls), response.Header.Get("X-TLS"))
				wantProto := 1
				if tt.http2 {
					wantProto = 2
				}
				assert.Equal(t, wantProto, response.ProtoMajor)
			}
		})
	}
}

type fakeCloseWriteConn struct {
	net.Conn
	closeWriteCalled bool
	closeWriteErr    error
}

func (c *fakeCloseWriteConn) CloseWrite() error {
	c.closeWriteCalled = true
	return c.closeWriteErr
}

type fakeTLSConn struct {
	net.Conn
	state tls.ConnectionState
}

func (c *fakeTLSConn) ConnectionState() tls.ConnectionState {
	return c.state
}

func TestH2ReadBufferConn(t *testing.T) {
	t.Run("activates buffering only after full preface", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		c := &h2ReadBufferConn{Conn: server}
		go func() {
			_, _ = io.WriteString(client, http2ClientPreface[:14])
			_, _ = io.WriteString(client, http2ClientPreface[14:])
			_, _ = io.WriteString(client, "after-preface")
		}()

		buf := make([]byte, 14)
		_, err := io.ReadFull(c, buf)
		require.NoError(t, err)
		assert.Equal(t, http2ClientPreface[:14], string(buf))
		assert.Nil(t, c.reader, "must not allocate reader before full preface")

		rest := make([]byte, len(http2ClientPreface)-14)
		_, err = io.ReadFull(c, rest)
		require.NoError(t, err)
		assert.Equal(t, http2ClientPreface[14:], string(rest))
		assert.NotNil(t, c.reader, "must allocate reader once full preface matched")

		after := make([]byte, len("after-preface"))
		_, err = io.ReadFull(c, after)
		require.NoError(t, err)
		assert.Equal(t, "after-preface", string(after))
	})

	t.Run("http1 bypasses buffering", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		c := &h2ReadBufferConn{Conn: server}
		go func() {
			_, _ = io.WriteString(client, "GET / HTTP/1.1\r\n")
			_, _ = io.WriteString(client, "Host: localhost\r\n\r\n")
		}()

		buf := make([]byte, 16)
		_, err := io.ReadFull(c, buf)
		require.NoError(t, err)
		assert.True(t, c.passthrough)
		assert.Nil(t, c.reader)

		more := make([]byte, len("Host: localhost\r\n\r\n"))
		_, err = io.ReadFull(c, more)
		require.NoError(t, err)
		assert.Equal(t, "Host: localhost\r\n\r\n", string(more))
	})

	t.Run("CloseWrite forwarding", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		assert.NoError(t, (&h2ReadBufferConn{Conn: server}).CloseWrite())

		errCW := errors.New("close write failed")
		fc := &fakeCloseWriteConn{Conn: server, closeWriteErr: errCW}
		assert.ErrorIs(t, (&h2ReadBufferConn{Conn: fc}).CloseWrite(), errCW)
		assert.True(t, fc.closeWriteCalled)
	})
}

func TestTLSPriorKnowledgeConn(t *testing.T) {
	t.Run("matches split HTTP/2 preface and replays bytes", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		fc := &fakeTLSConn{Conn: server, state: tls.ConnectionState{HandshakeComplete: true}}
		c := &tlsPriorKnowledgeConn{Conn: fc, cs: fc}

		go func() {
			_, _ = io.WriteString(client, http2ClientPreface[:10])
			_, _ = io.WriteString(client, http2ClientPreface[10:])
			_, _ = io.WriteString(client, "payload")
		}()

		require.NoError(t, c.HandshakeContext(context.Background()))
		assert.Equal(t, http2NextProtoTLS, c.ConnectionState().NegotiatedProtocol)

		got := make([]byte, len(http2ClientPreface)+len("payload"))
		_, err := io.ReadFull(c, got)
		require.NoError(t, err)
		assert.Equal(t, http2ClientPreface+"payload", string(got))
	})

	t.Run("HTTP/1.1 without ALPN replays peeked bytes without setting h2", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		fc := &fakeTLSConn{Conn: server, state: tls.ConnectionState{HandshakeComplete: true}}
		c := &tlsPriorKnowledgeConn{Conn: fc, cs: fc}

		go func() {
			_, _ = io.WriteString(client, "GET /health HTTP/1.1\r\n\r\n")
		}()

		require.NoError(t, c.HandshakeContext(context.Background()))
		assert.Empty(t, c.ConnectionState().NegotiatedProtocol)

		// Read in small chunks to exercise partial peeked replay.
		var out bytes.Buffer
		buf := make([]byte, 7)
		for out.Len() < len("GET /health HTTP/1.1\r\n\r\n") {
			n, err := c.Read(buf)
			require.NoError(t, err)
			out.Write(buf[:n])
		}
		assert.Equal(t, "GET /health HTTP/1.1\r\n\r\n", out.String())
	})

	t.Run("early EOF defers error to Read", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		require.NoError(t, client.Close())

		fc := &fakeTLSConn{Conn: server}
		c := &tlsPriorKnowledgeConn{Conn: fc, cs: fc}
		require.NoError(t, c.HandshakeContext(context.Background()))
		assert.Empty(t, c.ConnectionState().NegotiatedProtocol)

		_, err := c.Read(make([]byte, 8))
		assert.ErrorIs(t, err, io.EOF)
	})

	t.Run("write-only deadline timeout does not poison Read", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
		require.NoError(t, server.SetReadDeadline(time.Now().Add(-time.Second)))

		fc := &fakeTLSConn{Conn: server}
		c := &tlsPriorKnowledgeConn{Conn: fc, cs: fc, hasReadTimeout: false}
		require.NoError(t, c.HandshakeContext(context.Background()))

		require.NoError(t, server.SetReadDeadline(time.Time{}))
		go func() { _, _ = io.WriteString(client, "hi") }()
		buf := make([]byte, 2)
		_, err := io.ReadFull(c, buf)
		require.NoError(t, err)
		assert.Equal(t, "hi", string(buf))
	})

	t.Run("read timeout preserves deadline error", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
		require.NoError(t, server.SetReadDeadline(time.Now().Add(-time.Second)))

		fc := &fakeTLSConn{Conn: server}
		c := &tlsPriorKnowledgeConn{Conn: fc, cs: fc, hasReadTimeout: true}
		require.NoError(t, c.HandshakeContext(context.Background()))

		_, err := c.Read(make([]byte, 8))
		assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
	})

	t.Run("context cancellation returns context error", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()

		fc := &fakeTLSConn{Conn: server}
		c := &tlsPriorKnowledgeConn{Conn: fc, cs: fc}
		assert.ErrorIs(t, c.HandshakeContext(ctx), context.Canceled)
	})

	t.Run("CloseWrite forwarding", func(t *testing.T) {
		server, client := net.Pipe()
		t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

		fc := &fakeTLSConn{Conn: server}
		assert.NoError(t, (&tlsPriorKnowledgeConn{Conn: fc, cs: fc}).CloseWrite())

		errCW := errors.New("close write failed")
		cw := &fakeCloseWriteConn{Conn: server, closeWriteErr: errCW}
		assert.ErrorIs(t, (&tlsPriorKnowledgeConn{Conn: cw, cs: fc}).CloseWrite(), errCW)
		assert.True(t, cw.closeWriteCalled)
	})
}

func TestInitHTTP2WithoutIdleCloseError(t *testing.T) {
	srv := &http.Server{IdleTimeout: 30 * time.Second}
	require.NoError(t, srv.Close())

	err := initHTTP2WithoutIdleClose(srv)
	assert.ErrorIs(t, err, http.ErrServerClosed)
	assert.Equal(t, 30*time.Second, srv.IdleTimeout, "IdleTimeout must be restored on error")
}
