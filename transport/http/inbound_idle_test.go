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

// These tests cover how an inbound closes idle h2c connections by itself,
// without Stop: x/net/http2 does once an HTTP/2 idle timeout passes. Where
// that falls short of the two-phase graceful shutdown of RFC 9113 §6.8 today,
// the assertions say so.

import (
	"context"
	"crypto/tls"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/yarpc/internal/testtime"
	"golang.org/x/net/http2"
)

// h2cIdleTimeout is the HTTP/2 idle timeout of the inbounds below. Not
// dilated into test time: x/net/http2 starts it as soon as it serves the
// connection.
const h2cIdleTimeout = 500 * time.Millisecond

// h2cIdleTimeouts are the inbound options that give HTTP/2 connections an
// idle timeout: x/net/http2 falls back to ReadTimeout without IdleTimeout.
var h2cIdleTimeouts = []struct {
	name string
	opt  InboundOption
}{
	{name: "IdleTimeout", opt: IdleTimeout(h2cIdleTimeout)},
	{name: "ReadTimeout", opt: ReadTimeout(h2cIdleTimeout)},
}

// TestInboundH2CIdleClose lets an h2c connection to an inbound with an HTTP/2
// idle timeout go idle: the inbound must close it without Stop, after both
// GOAWAY frames.
func TestInboundH2CIdleClose(t *testing.T) {
	t.Parallel()
	for _, tt := range h2cIdleTimeouts {
		t.Run(tt.name, func(t *testing.T) {
			_, c := startIdleH2C(t, tt.opt)
			start := time.Now()

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			// The server's idle timer starts as the stream ends, a bit before.
			assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10,
				"first GOAWAY came before the idle timeout")
			c.ackPing(t, c.nextPing(t))
			assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
			c.readUntilClosed(t)
		})
	}
}

// TestInboundH2CIdleCloseWithPingAckHeldBack lets an h2c connection go idle,
// with a client that never acknowledges the PING sent with the first GOAWAY.
// Today the second GOAWAY does not wait for the PING ACK: x/net/http2 closes
// idle connections with a GOAWAY of its own, which the first GOAWAY only
// precedes.
func TestInboundH2CIdleCloseWithPingAckHeldBack(t *testing.T) {
	t.Parallel()
	// How long the HTTP/2 shutdown helper waits for the PING ACK.
	const pingAckTimeout = time.Second

	_, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.nextPing(t) // held back: never acknowledged
	start := time.Now()

	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	assert.Less(t, time.Since(start), pingAckTimeout, "today the second GOAWAY does not wait for the PING ACK")
	c.readUntilClosed(t)
}

// TestInboundH2CIdleCloseRequestBeforeGoAways lets an h2c connection go idle,
// with a client that opens a stream once the first GOAWAY arrived, but before
// it read it: its request crossed the GOAWAY on the wire. The second GOAWAY
// exists to cover such streams. Today it does not, and the stream is dropped.
func TestInboundH2CIdleCloseRequestBeforeGoAways(t *testing.T) {
	t.Parallel()
	for _, tt := range h2cIdleTimeouts {
		t.Run(tt.name, func(t *testing.T) {
			h, c := startIdleH2C(t, tt.opt)
			c.awaitGoAway(t)
			c.openStream(t, 3, h2cRequestHeaders("block"), []byte("payload-3"))

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			c.ackPing(t, c.nextPing(t))
			assert.Equal(t, uint32(1), c.nextGoAway(t),
				"today the second GOAWAY leaves out the stream sent before the client read the first")
			c.readUntilClosed(t, 3)
			h.assertNotCalled(t, "today the stream sent before the client read the first GOAWAY is dropped")
		})
	}
}

// TestInboundH2CIdleCloseRequestBetweenGoAways lets an h2c connection go idle,
// with a client that opens a stream after it read the first GOAWAY, but before
// it acknowledges the PING sent with it: the client may have sent the stream
// before it read the GOAWAY, so the second GOAWAY must cover it. Today the
// second GOAWAY is already on its way by then, and the stream is dropped.
func TestInboundH2CIdleCloseRequestBetweenGoAways(t *testing.T) {
	t.Parallel()
	h, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	ping := c.nextPing(t)

	c.openStream(t, 3, h2cRequestHeaders("block"), []byte("payload-3"))
	c.ackPing(t, ping)
	assert.Equal(t, uint32(1), c.nextGoAway(t),
		"today the second GOAWAY leaves out the stream opened before the PING ACK")
	c.readUntilClosed(t, 3)
	h.assertNotCalled(t, "today the stream opened before the PING ACK is dropped")
}

// TestInboundH2CIdleCloseRequestAfterGoAways lets an h2c connection go idle,
// with a client that opens a stream after it read the second GOAWAY, which it
// must not: the stream must not be processed.
func TestInboundH2CIdleCloseRequestAfterGoAways(t *testing.T) {
	t.Parallel()
	h, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.ackPing(t, c.nextPing(t))
	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")

	c.openStream(t, 3, h2cRequestHeaders("block"), []byte("payload-3"))
	c.readUntilClosed(t, 3)
	h.assertNotCalled(t, "a stream opened after the second GOAWAY must not be processed")
}

// TestInboundH2CNoIdleCloseWithCallInFlight holds a call on an h2c connection
// to an inbound with an HTTP/2 idle timeout for longer than the timeout: the
// connection is not idle, so the inbound must only close it once the call
// completed.
func TestInboundH2CNoIdleCloseWithCallInFlight(t *testing.T) {
	t.Parallel()
	inbound, h := startBlockingInbound(t, IdleTimeout(h2cIdleTimeout))
	c := dialManualPingH2C(t, inbound.Addr().String())
	c.ping(t) // for the server's SETTINGS
	c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload"))
	h.awaitEntered(t)

	c.assertSilent(t, 2*h2cIdleTimeout, "the inbound must not close a connection with a call in flight")
	h.releaseAll()
	assert.Equal(t, map[uint32]string{1: "payload"}, c.responses(t, 1), "in-flight stream 1 must complete")

	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.ackPing(t, c.nextPing(t))
	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	c.readUntilClosed(t)
}

// TestInboundH2CNoIdleCloseByDefault lets an h2c connection to an inbound
// with neither IdleTimeout nor ReadTimeout go idle: the inbound must leave it
// open.
func TestInboundH2CNoIdleCloseByDefault(t *testing.T) {
	t.Parallel()
	_, c := startIdleH2C(t)
	c.assertSilent(t, 2*h2cIdleTimeout, "without an idle timeout, the inbound must not close an idle connection")
}

// TestInboundH2CIdleCloseGoClient lets the connection of Go's HTTP/2 client,
// as proxies use it, to an inbound with an HTTP/2 idle timeout go idle; the
// client then sends a request before it reads the first GOAWAY. Today the
// request is dropped: Go's client retries it on a new connection if it has no
// body, but fails it if it cannot replay its body.
func TestInboundH2CIdleCloseGoClient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// body returns the request body, and a channel closed once the
		// client read it in full, if it has one.
		body      func() (io.Reader, <-chan struct{})
		wantErr   string
		wantDials int32
	}{
		{
			name: "body",
			body: func() (io.Reader, <-chan struct{}) {
				b := &onceReadBody{r: strings.NewReader("payload-2"), read: make(chan struct{})}
				return b, b.read
			},
			wantErr: "http2: Transport: cannot retry err [http2: Transport received Server's graceful shutdown GOAWAY] " +
				"after Request.Body was written",
			wantDials: 1,
		},
		{
			name:      "no body",
			body:      func() (io.Reader, <-chan struct{}) { return http.NoBody, nil },
			wantDials: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbound, h := startBlockingInbound(t, IdleTimeout(h2cIdleTimeout))
			h.releaseAll()
			addr := inbound.Addr().String()

			var dials atomic.Int32
			conns := make(chan *goAwayHoldingConn, 2)
			client := &http2.Transport{
				AllowHTTP: true,
				DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
					dials.Inc()
					conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					c := newGoAwayHoldingConn(conn)
					conns <- c
					return c, nil
				},
			}
			t.Cleanup(client.CloseIdleConnections)
			call := func(body io.Reader) error {
				req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/", body)
				require.NoError(t, err)
				for k, v := range h2cRequestHeaders("block") {
					req.Header.Set(k, v)
				}
				res, err := client.RoundTrip(req)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				_, err = io.Copy(io.Discard, res.Body)
				return err
			}

			require.NoError(t, call(strings.NewReader("payload-1")), "first call must succeed")
			h.awaitEntered(t)
			conn := <-conns
			conn.hold()
			select {
			case <-conn.goAwayHeld:
			case <-time.After(5 * testtime.Second):
				require.FailNow(t, "the inbound did not close the idle connection")
			}

			body, read := tt.body()
			callErr := make(chan error, 1)
			go func() { callErr <- call(body) }()
			select {
			case <-conn.written:
			case <-time.After(5 * testtime.Second):
				require.FailNow(t, "the client did not send the request on the idle connection")
			}
			if read != nil {
				<-read
			}
			conn.release()

			err := <-callErr
			assert.Equal(t, tt.wantDials, dials.Load(), "unexpected number of connections")
			if tt.wantErr != "" {
				require.Error(t, err, "today a request that cannot be replayed fails")
				assert.Contains(t, err.Error(), tt.wantErr)
				h.assertNotCalled(t, "today the request sent before the client read the first GOAWAY is dropped")
				return
			}
			require.NoError(t, err, "today a request without a body is retried on a new connection")
			h.awaitEntered(t)
		})
	}
}

// startIdleH2C starts an inbound with opts, and an h2c client that completes
// a call on stream 1 to it: the connection is idle from then on.
func startIdleH2C(t *testing.T, opts ...InboundOption) (*blockingHandler, *manualPingH2CConn) {
	inbound, h := startBlockingInbound(t, opts...)
	h.releaseAll()
	c := dialManualPingH2C(t, inbound.Addr().String())
	c.ping(t) // for the server's SETTINGS
	c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload-1"))
	h.awaitEntered(t)
	require.Equal(t, map[uint32]string{1: "payload-1"}, c.responses(t, 1), "stream 1 must complete")
	return h, c
}

// assertNotCalled asserts that no call reached h since the last awaitEntered.
func (h *blockingHandler) assertNotCalled(t *testing.T, msg string) {
	select {
	case <-h.entered:
		assert.Fail(t, msg)
	default:
	}
}

// awaitGoAway reads frames until the next one is a GOAWAY, which it leaves
// unread: the test can then act as a client that has not read it yet.
func (c *manualPingH2CConn) awaitGoAway(t *testing.T) {
	for {
		header, err := c.r.Peek(9)
		require.NoError(t, err, "failed to wait for a GOAWAY")
		if http2.FrameType(header[3]) == http2.FrameGoAway {
			return
		}
		f, err := c.framer.ReadFrame()
		require.NoError(t, err, "failed to read a frame")
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				require.NoError(t, c.framer.WriteSettingsAck())
			}
		case *http2.WindowUpdateFrame:
		default:
			require.FailNow(t, "unexpected frame", "want a GOAWAY, got %v", f)
		}
	}
}

// assertSilent asserts that the server writes nothing for d.
func (c *manualPingH2CConn) assertSilent(t *testing.T, d time.Duration, msg string) {
	require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(d)))
	_, err := c.r.Peek(1)
	var netErr net.Error
	if assert.ErrorAs(t, err, &netErr, msg) {
		assert.True(t, netErr.Timeout(), msg)
	}
	require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(10*testtime.Second)))
}

// readUntilClosed reads frames until the server closes the connection, and
// fails on a frame on any of streamIDs.
func (c *manualPingH2CConn) readUntilClosed(t *testing.T, streamIDs ...uint32) {
	for {
		f, err := c.framer.ReadFrame()
		if err != nil {
			require.ErrorIs(t, err, io.EOF, "the server must close the connection")
			return
		}
		for _, id := range streamIDs {
			assert.NotEqual(t, id, f.Header().StreamID, "unexpected frame %v", f)
		}
	}
}

// onceReadBody is a request body that cannot be replayed, and closes read
// once read in full.
type onceReadBody struct {
	r    io.Reader
	once sync.Once
	read chan struct{}
}

func (b *onceReadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		b.once.Do(func() { close(b.read) })
	}
	return n, err
}

// goAwayHoldingConn is the connection of an HTTP/2 client that, while held,
// holds back what it reads with a GOAWAY frame, so that the client can send
// a request before it reads the GOAWAY.
type goAwayHoldingConn struct {
	net.Conn

	// Only used by the goroutine reading.
	header [9]byte // frame header read so far
	nh     int     // bytes in header
	left   int     // payload bytes of the current frame still to read

	mu         sync.Mutex
	held       chan struct{} // closed on release; nil while not held
	goAwayHeld chan struct{} // closed once a GOAWAY is held back
	written    chan struct{} // receives on every write while held
}

func newGoAwayHoldingConn(conn net.Conn) *goAwayHoldingConn {
	return &goAwayHoldingConn{
		Conn:       conn,
		goAwayHeld: make(chan struct{}),
		written:    make(chan struct{}, 1),
	}
}

func (c *goAwayHoldingConn) hold() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = make(chan struct{})
}

func (c *goAwayHoldingConn) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.held)
	c.held = nil
}

func (c *goAwayHoldingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if !c.scanForGoAway(b[:n]) {
		return n, err
	}
	c.mu.Lock()
	held := c.held
	c.mu.Unlock()
	if held != nil {
		close(c.goAwayHeld)
		<-held
	}
	return n, err
}

func (c *goAwayHoldingConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	held := c.held != nil
	c.mu.Unlock()
	if held {
		select {
		case c.written <- struct{}{}:
		default:
		}
	}
	return c.Conn.Write(b)
}

// scanForGoAway follows the frames the server writes, and reports whether b
// holds the header of a GOAWAY frame.
func (c *goAwayHoldingConn) scanForGoAway(b []byte) (found bool) {
	for len(b) > 0 {
		if c.left > 0 {
			k := min(c.left, len(b))
			c.left -= k
			b = b[k:]
			continue
		}
		k := copy(c.header[c.nh:], b)
		c.nh += k
		b = b[k:]
		if c.nh == len(c.header) {
			c.nh = 0
			c.left = int(c.header[0])<<16 | int(c.header[1])<<8 | int(c.header[2])
			found = found || http2.FrameType(c.header[3]) == http2.FrameGoAway
		}
	}
	return found
}
