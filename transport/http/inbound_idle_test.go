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
// without Stop, once an HTTP/2 idle timeout passes: gracefully, with the two
// GOAWAY frames of RFC 9113 §6.8.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/net/metrics"
	yarpctls "go.uber.org/yarpc/api/transport/tls"
	"go.uber.org/yarpc/internal/testtime"
	"go.uber.org/yarpc/transport/internal/tls/testscenario"
	"golang.org/x/net/http2"
)

// h2cIdleTimeout is the HTTP/2 idle timeout of the inbounds below. Not
// dilated into test time: it starts as soon as the connection is served.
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
			_, _, c := startIdleH2C(t, tt.opt)
			start := time.Now()

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			// The server's idle timer starts as the stream ends, a bit before.
			assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10,
				"first GOAWAY came before the idle timeout")
			ping := c.nextPing(t)
			c.assertSilent(t, 100*time.Millisecond, "second GOAWAY must wait for the PING ACK")
			c.ackPing(t, ping)
			assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
			c.readUntilClosed(t)
		})
	}
}

// TestInboundH2CIdleCloseWithPingAckHeldBack lets an h2c connection go idle,
// with a client that never acknowledges the PING sent with the first GOAWAY:
// the second GOAWAY must still arrive, but only once the PING ACK timeout has
// passed, and the inbound must then close the connection.
func TestInboundH2CIdleCloseWithPingAckHeldBack(t *testing.T) {
	t.Parallel()
	// How long the HTTP/2 shutdown helper waits for the PING ACK.
	const pingAckTimeout = time.Second

	_, _, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.nextPing(t) // held back: never acknowledged
	start := time.Now()

	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	// The PING ACK timeout starts as the server writes the PING, a bit before.
	assert.GreaterOrEqual(t, time.Since(start), pingAckTimeout*9/10,
		"second GOAWAY must wait for the PING ACK until it times out")
	c.readUntilClosed(t)
}

// TestInboundH2CIdleCloseRequestBeforeGoAways lets an h2c connection go idle,
// with a client that opens a stream once the first GOAWAY arrived, but before
// it read it: its request crossed the GOAWAY on the wire. The second GOAWAY
// exists to cover such streams: the stream must be served.
func TestInboundH2CIdleCloseRequestBeforeGoAways(t *testing.T) {
	t.Parallel()
	for _, tt := range h2cIdleTimeouts {
		t.Run(tt.name, func(t *testing.T) {
			_, h, c := startIdleH2C(t, tt.opt)
			c.awaitGoAway(t)
			c.openStream(t, 3, h2cRequestHeaders("block"), []byte("payload-3"))

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			c.ackPing(t, c.nextPing(t))
			last, bodies := c.nextGoAwayWithResponses(t, 3)
			assert.Equal(t, uint32(3), last,
				"second GOAWAY must carry the stream sent before the client read the first")
			assert.Equal(t, map[uint32]string{3: "payload-3"}, bodies,
				"the stream sent before the client read the first GOAWAY must be served")
			h.awaitEntered(t)
			c.readUntilClosed(t)
		})
	}
}

// TestInboundH2CIdleCloseRequestBetweenGoAways lets an h2c connection go idle,
// with a client that opens a stream after it read the first GOAWAY, but before
// it acknowledges the PING sent with it: the client may have sent the stream
// before it read the GOAWAY, so the stream must be served, and the second
// GOAWAY must cover it. The same goes for an inbound with a ConnState hook of
// its own.
func TestInboundH2CIdleCloseRequestBetweenGoAways(t *testing.T) {
	t.Parallel()
	for _, withHook := range []bool{false, true} {
		t.Run(fmt.Sprintf("ConnState hook=%v", withHook), func(t *testing.T) {
			conns := &serverConns{}
			opts := []InboundOption{IdleTimeout(h2cIdleTimeout)}
			if withHook {
				opts = append(opts, conns.record())
			}
			_, h, c := startIdleH2C(t, opts...)
			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			ping := c.nextPing(t)

			c.openStream(t, 3, h2cRequestHeaders("block"), []byte("payload-3"))
			c.ackPing(t, ping)
			last, bodies := c.nextGoAwayWithResponses(t, 3)
			assert.Equal(t, uint32(3), last, "second GOAWAY must carry the stream opened before the PING ACK")
			assert.Equal(t, map[uint32]string{3: "payload-3"}, bodies,
				"the stream opened before the PING ACK must be served")
			h.awaitEntered(t)
			c.readUntilClosed(t)

			if withHook {
				conns.mu.Lock()
				defer conns.mu.Unlock()
				assert.Len(t, conns.conns, 1, "the ConnState hook of the inbound must still be called")
			}
		})
	}
}

// TestInboundH2CIdleCloseSplitPreface sends the HTTP/2 client preface in two
// writes, split right after the HTTP/1 request line ("PRI * HTTP/2.0\r\n\r\n")
// and before "SM\r\n\r\n": the inbound must still recognise the connection as
// tracked once the full preface is read, and close it with two GOAWAY frames
// rather than falling back to x/net/http2's single-phase idle close.
func TestInboundH2CIdleCloseSplitPreface(t *testing.T) {
	t.Parallel()
	const pingAckTimeout = time.Second

	inbound, h := startBlockingInbound(t, IdleTimeout(h2cIdleTimeout))
	h.releaseAll()
	c := dialManualPingH2CNoPreface(t, inbound.Addr().String())
	_, err := io.WriteString(c.conn, "PRI * HTTP/2.0\r\n\r\n")
	require.NoError(t, err, "failed to write first part of client preface")
	// Give net/http time to read the HTTP/1 request line and enter
	// serveH2CPriorKnowledge before the rest of the preface arrives.
	time.Sleep(50 * time.Millisecond)
	_, err = io.WriteString(c.conn, "SM\r\n\r\n")
	require.NoError(t, err, "failed to write rest of client preface")
	require.NoError(t, c.framer.WriteSettings(), "failed to write client SETTINGS")

	c.ping(t)
	c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload-1"))
	h.awaitEntered(t)
	require.Equal(t, map[uint32]string{1: "payload-1"}, c.responses(t, 1), "stream 1 must complete")

	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.nextPing(t) // held back: never acknowledged
	start := time.Now()

	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	assert.GreaterOrEqual(t, time.Since(start), pingAckTimeout*9/10,
		"second GOAWAY must wait for the PING ACK until it times out")
	c.readUntilClosed(t)
}

// TestInboundH2CIdleCloseRequestAfterGoAways lets an h2c connection go idle,
// with a client that opens a stream after it read the second GOAWAY, which it
// must not: the stream must not be processed.
func TestInboundH2CIdleCloseRequestAfterGoAways(t *testing.T) {
	t.Parallel()
	_, h, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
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
	_, _, c := startIdleH2C(t)
	c.assertSilent(t, 2*h2cIdleTimeout, "without an idle timeout, the inbound must not close an idle connection")
}

// TestInboundH2CIdleCloseGoClient lets the connection of Go's HTTP/2 client,
// as proxies use it, to an inbound with an HTTP/2 idle timeout go idle; the
// client then sends a request before it reads the first GOAWAY. The request
// must be served on that connection, whether Go's client could replay it on
// a new one or not.
func TestInboundH2CIdleCloseGoClient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// body returns the request body, and a channel closed once the
		// client read it in full, if it has one.
		body func() (io.Reader, <-chan struct{})
	}{
		{
			name: "body",
			body: func() (io.Reader, <-chan struct{}) {
				b := &onceReadBody{r: strings.NewReader("payload-2"), read: make(chan struct{})}
				return b, b.read
			},
		},
		{
			name: "no body",
			body: func() (io.Reader, <-chan struct{}) { return http.NoBody, nil },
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

			require.NoError(t, <-callErr, "the request sent before the client read the first GOAWAY must succeed")
			assert.Equal(t, int32(1), dials.Load(), "the request must be served on the connection it was sent on")
			h.awaitEntered(t)
		})
	}
}

// TestInboundH2CIdleTimeoutOverReadTimeout lets an h2c connection to an
// inbound with both IdleTimeout and a shorter ReadTimeout go idle: the
// inbound must close it once IdleTimeout passes, not ReadTimeout.
func TestInboundH2CIdleTimeoutOverReadTimeout(t *testing.T) {
	t.Parallel()
	_, _, c := startIdleH2C(t, ReadTimeout(h2cIdleTimeout/2), IdleTimeout(h2cIdleTimeout))
	start := time.Now()

	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10,
		"first GOAWAY came before IdleTimeout: ReadTimeout must not apply")
	c.ackPing(t, c.nextPing(t))
	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	c.readUntilClosed(t)
}

// TestInboundH2CIdleTimerRestartsWithCalls completes calls on an h2c
// connection to an inbound with an HTTP/2 idle timeout, each within the
// timeout of the previous one: the inbound must only close the connection
// once idle for the timeout after the last one.
func TestInboundH2CIdleTimerRestartsWithCalls(t *testing.T) {
	t.Parallel()
	for _, tt := range h2cIdleTimeouts {
		t.Run(tt.name, func(t *testing.T) {
			_, h, c := startIdleH2C(t, tt.opt)
			for id := uint32(3); id <= 5; id += 2 {
				time.Sleep(h2cIdleTimeout / 5)
				payload := fmt.Sprintf("payload-%d", id)
				c.openStream(t, id, h2cRequestHeaders("block"), []byte(payload))
				h.awaitEntered(t)
				require.Equal(t, map[uint32]string{id: payload}, c.responses(t, id),
					"stream %d must complete: the connection was idle for less than the timeout", id)
			}
			start := time.Now()

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10,
				"first GOAWAY came before the idle timeout restarted by the last call passed")
			c.ackPing(t, c.nextPing(t))
			assert.Equal(t, uint32(5), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
			c.readUntilClosed(t)
		})
	}
}

// TestInboundH2CReadTimeoutBoundsRequestBody opens a stream on an h2c
// connection to an inbound with ReadTimeout, but never sends its body: the
// call must fail once ReadTimeout passes, with the connection still open, and
// the inbound must then close the connection once idle for ReadTimeout.
func TestInboundH2CReadTimeoutBoundsRequestBody(t *testing.T) {
	t.Parallel()
	_, _, c := startIdleH2C(t, ReadTimeout(h2cIdleTimeout))
	start := time.Now()
	c.writeHeaders(t, 3, h2cRequestHeaders("block")) // its body never comes

	var (
		status  string
		failed  time.Duration // when stream 3 ended
		goAway  *http2.GoAwayFrame
		stream3 []http2.Frame
	)
	for goAway == nil {
		switch f := c.next(t).(type) {
		case *http2.GoAwayFrame:
			goAway = f
		case *http2.MetaHeadersFrame:
			if s := f.PseudoValue("status"); s != "" {
				status = s
			}
			stream3 = append(stream3, f)
			if f.StreamEnded() && failed == 0 {
				failed = time.Since(start)
			}
		case *http2.DataFrame:
			stream3 = append(stream3, f)
			if f.StreamEnded() && failed == 0 {
				failed = time.Since(start)
			}
		case *http2.RSTStreamFrame:
			stream3 = append(stream3, f)
			if failed == 0 {
				failed = time.Since(start)
			}
		default:
			require.FailNow(t, "unexpected frame", "want stream 3 to end, then a GOAWAY, got %v", f)
		}
	}
	for _, f := range stream3 {
		assert.Equal(t, uint32(3), f.Header().StreamID, "unexpected frame %v", f)
	}
	require.NotZero(t, failed, "stream 3 must end before the connection is closed")
	assert.GreaterOrEqual(t, failed, h2cIdleTimeout*9/10, "stream 3 failed before ReadTimeout")
	assert.NotEqual(t, "200", status, "a call without its body must fail")

	assert.Equal(t, http2.ErrCodeNo, goAway.ErrCode, "graceful shutdown must use NO_ERROR")
	assert.Equal(t, uint32(math.MaxInt32), goAway.LastStreamID,
		"first GOAWAY must reserve the whole stream ID space")
	assert.GreaterOrEqual(t, time.Since(start), failed+h2cIdleTimeout*9/10,
		"first GOAWAY came before the connection was idle for ReadTimeout")
	c.ackPing(t, c.nextPing(t))
	assert.Equal(t, uint32(3), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	c.readUntilClosed(t)
}

// TestInboundH2CIdleCloseWithoutShutdownHelper lets an h2c connection to an
// inbound without the HTTP/2 shutdown helper go idle: x/net/http2 must still
// close it, after its single GOAWAY.
func TestInboundH2CIdleCloseWithoutShutdownHelper(t *testing.T) {
	t.Parallel()
	for _, tt := range h2cIdleTimeouts {
		t.Run(tt.name, func(t *testing.T) {
			_, _, c := startIdleH2C(t, DisableHTTP2ShutdownHelper(true), tt.opt)
			start := time.Now()

			assert.Equal(t, uint32(1), c.nextGoAway(t),
				"without the helper, the only GOAWAY must carry the last processed stream")
			assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10, "GOAWAY came before the idle timeout")
			c.readUntilClosed(t)
		})
	}
}

// TestInboundH2CIdleCloseWithTLSPermissive lets a cleartext h2c connection
// to an inbound that also accepts TLS go idle: the inbound must close it
// after both GOAWAY frames.
func TestInboundH2CIdleCloseWithTLSPermissive(t *testing.T) {
	t.Parallel()
	scenario := testscenario.Create(t, time.Minute, time.Minute)
	_, _, c := startIdleH2C(t,
		InboundTLSConfiguration(scenario.ServerTLSConfig()),
		InboundTLSMode(yarpctls.Permissive),
		IdleTimeout(h2cIdleTimeout),
	)
	start := time.Now()

	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10, "first GOAWAY came before the idle timeout")
	c.ackPing(t, c.nextPing(t))
	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	c.readUntilClosed(t)
}

// TestInboundHTTP1IdleClose lets an HTTP/1.1 keep-alive connection to an
// inbound go idle: the inbound must close it once idle for IdleTimeout, or
// else ReadTimeout, and leave it open without either.
func TestInboundHTTP1IdleClose(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		opts      []InboundOption
		wantClose bool
	}{
		{name: "IdleTimeout", opts: []InboundOption{IdleTimeout(h2cIdleTimeout)}, wantClose: true},
		{name: "ReadTimeout", opts: []InboundOption{ReadTimeout(h2cIdleTimeout)}, wantClose: true},
		{name: "no timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbound, h := startBlockingInbound(t, tt.opts...)
			h.releaseAll()
			addr := inbound.Addr().String()
			conn, err := net.Dial("tcp", addr)
			require.NoError(t, err, "failed to dial %v", addr)
			t.Cleanup(func() { _ = conn.Close() })
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*testtime.Second)))

			var req strings.Builder
			fmt.Fprintf(&req, "POST / HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n", addr, len("payload"))
			for k, v := range h2cRequestHeaders("block") {
				fmt.Fprintf(&req, "%s: %s\r\n", k, v)
			}
			req.WriteString("\r\npayload")
			_, err = io.WriteString(conn, req.String())
			require.NoError(t, err, "failed to write the request")
			r := bufio.NewReader(conn)
			res, err := http.ReadResponse(r, nil)
			require.NoError(t, err, "failed to read the response")
			body, err := io.ReadAll(res.Body)
			require.NoError(t, err, "failed to read the response body")
			require.Equal(t, http.StatusOK, res.StatusCode, "unexpected status")
			require.Equal(t, "payload", string(body), "unexpected body")
			h.awaitEntered(t)
			start := time.Now()

			if !tt.wantClose {
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*h2cIdleTimeout)))
				_, err = r.ReadByte()
				var netErr net.Error
				if assert.ErrorAs(t, err, &netErr, "without a timeout, the inbound must not close an idle connection") {
					assert.True(t, netErr.Timeout(), "without a timeout, the inbound must not close an idle connection")
				}
				return
			}
			_, err = r.ReadByte()
			assert.ErrorIs(t, err, io.EOF, "the inbound must close the idle connection")
			assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10,
				"the inbound closed the connection before the idle timeout")
		})
	}
}

// TestInboundH2CUpgradeIdleClose lets an h2c connection upgraded from
// HTTP/1.1 go idle: the HTTP/2 shutdown helper does not track it, as it does
// not start with the client preface, so x/net/http2 must still close it once
// idle for IdleTimeout, or else ReadTimeout, with its single GOAWAY, and leave
// it open without either.
func TestInboundH2CUpgradeIdleClose(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		opts      []InboundOption
		wantClose bool
	}{
		{name: "IdleTimeout", opts: []InboundOption{IdleTimeout(h2cIdleTimeout)}, wantClose: true},
		{name: "ReadTimeout", opts: []InboundOption{ReadTimeout(h2cIdleTimeout)}, wantClose: true},
		{name: "no timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbound, h := startBlockingInbound(t, tt.opts...)
			h.releaseAll()
			addr := inbound.Addr().String()
			conn, err := net.Dial("tcp", addr)
			require.NoError(t, err, "failed to dial %v", addr)
			t.Cleanup(func() { _ = conn.Close() })
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*testtime.Second)))

			var req bytes.Buffer
			fmt.Fprintf(&req, "POST / HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: \r\nContent-Length: %d\r\n", addr, len("payload"))
			for k, v := range h2cRequestHeaders("block") {
				fmt.Fprintf(&req, "%s: %s\r\n", k, v)
			}
			req.WriteString("\r\npayload")
			req.WriteString(http2.ClientPreface)
			require.NoError(t, http2.NewFramer(&req, nil).WriteSettings())
			_, err = conn.Write(req.Bytes())
			require.NoError(t, err, "failed to write the request")
			r := bufio.NewReader(conn)
			res, err := http.ReadResponse(r, &http.Request{Method: http.MethodPost})
			require.NoError(t, err, "failed to read the response")
			require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode, "must upgrade to h2c")

			// The response to the upgraded request is on stream 1.
			fr := http2.NewFramer(conn, r)
			var body []byte
			for ended := false; !ended; {
				f, err := fr.ReadFrame()
				require.NoError(t, err, "failed to read the response")
				switch f := f.(type) {
				case *http2.SettingsFrame:
					if !f.IsAck() {
						require.NoError(t, fr.WriteSettingsAck())
					}
				case *http2.HeadersFrame:
					ended = f.StreamEnded()
				case *http2.DataFrame:
					body = append(body, f.Data()...)
					ended = f.StreamEnded()
				case *http2.GoAwayFrame:
					require.Fail(t, "GOAWAY before the end of the response")
				}
			}
			assert.Equal(t, "payload", string(body), "unexpected body")
			h.awaitEntered(t)
			start := time.Now()

			if !tt.wantClose {
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*h2cIdleTimeout)))
				f, err := fr.ReadFrame()
				var netErr net.Error
				if assert.ErrorAs(t, err, &netErr, "without a timeout, the inbound must not close an idle connection, got %v", f) {
					assert.True(t, netErr.Timeout(), "without a timeout, the inbound must not close an idle connection")
				}
				return
			}
			for {
				f, err := fr.ReadFrame()
				require.NoError(t, err, "the inbound must send a GOAWAY before closing the idle connection")
				if ga, ok := f.(*http2.GoAwayFrame); ok {
					assert.Equal(t, http2.ErrCodeNo, ga.ErrCode)
					assert.Equal(t, uint32(1), ga.LastStreamID)
					break
				}
				require.IsType(t, &http2.SettingsFrame{}, f, "unexpected frame")
			}
			assert.GreaterOrEqual(t, time.Since(start), h2cIdleTimeout*9/10,
				"the inbound closed the connection before the idle timeout")
			for {
				f, err := fr.ReadFrame()
				if err != nil {
					assert.ErrorIs(t, err, io.EOF, "the inbound must close the idle connection")
					break
				}
				require.IsType(t, &http2.SettingsFrame{}, f, "unexpected frame after the GOAWAY")
			}
		})
	}
}

// TestInboundH2CStopDuringIdleClose stops an inbound while it closes an idle
// h2c connection, between both GOAWAY frames, possibly with a stream the
// client opens after it read the first, but before it acknowledges the PING
// sent with it. Stop must not start over the graceful shutdown of the
// connection, the stream must be served and covered by the second GOAWAY,
// and Stop must succeed once the connection closed.
func TestInboundH2CStopDuringIdleClose(t *testing.T) {
	t.Parallel()
	for _, withStream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream between GOAWAYs=%v", withStream), func(t *testing.T) {
			inbound, h, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			ping := c.nextPing(t)

			stopErr := make(chan error, 1)
			go func() { stopErr <- inbound.Stop() }()
			awaitListenerClosed(t, c.addr)
			if withStream {
				c.openStream(t, 3, h2cRequestHeaders("block"), []byte("payload-3"))
			}
			c.ackPing(t, ping)

			if withStream {
				last, bodies := c.nextGoAwayWithResponses(t, 3)
				assert.Equal(t, uint32(3), last, "second GOAWAY must carry the stream opened before the PING ACK")
				assert.Equal(t, map[uint32]string{3: "payload-3"}, bodies,
					"the stream opened before the PING ACK must be served")
				h.awaitEntered(t)
			} else {
				assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
			}
			c.readUntilClosedWithoutRestart(t)
			awaitStopped(t, stopErr)
		})
	}
}

// TestInboundH2CIdleTimeoutDuringStop stops an inbound with an idle h2c
// connection, whose client holds back the PING ACK while the idle timeout
// passes: the second GOAWAY must still wait for the PING ACK until it times
// out, and Stop must succeed once the connection closed.
func TestInboundH2CIdleTimeoutDuringStop(t *testing.T) {
	t.Parallel()
	// How long the HTTP/2 shutdown helper waits for the PING ACK.
	const pingAckTimeout = time.Second

	inbound, _, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
	stopErr := make(chan error, 1)
	go func() { stopErr <- inbound.Stop() }()

	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.nextPing(t) // held back: never acknowledged
	start := time.Now()

	assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
	// The PING ACK timeout starts as the server writes the PING, a bit before.
	assert.GreaterOrEqual(t, time.Since(start), pingAckTimeout*9/10,
		"second GOAWAY must wait for the PING ACK until it times out, idle or not")
	c.readUntilClosedWithoutRestart(t)
	awaitStopped(t, stopErr)
}

// TestInboundH2CStopStopsIdleClose stops an inbound as its h2c connection is
// idle, or goes idle while Stop drains it: from then on the shutdown, bounded
// by ShutdownTimeout, closes the connection. Closing once idle must not start
// as well, and hard-close it after HTTP2IdleCloseTimeout, cutting short a
// stream that the client opens before it acknowledges the PING.
func TestInboundH2CStopStopsIdleClose(t *testing.T) {
	t.Parallel()

	t.Run("idle as Stop begins", func(t *testing.T) {
		t.Parallel()
		// Stop must begin within idleTimeout of the connection going idle;
		// together, both are shorter than the PING ACK timeout of the
		// shutdown, 1s.
		const (
			idleTimeout      = 250 * time.Millisecond
			idleCloseTimeout = 400 * time.Millisecond
		)

		inbound, _, c := startIdleH2C(t, IdleTimeout(idleTimeout), HTTP2IdleCloseTimeout(idleCloseTimeout))
		start := time.Now()
		stopErr := make(chan error, 1)
		go func() { stopErr <- inbound.Stop() }()
		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		ping := c.nextPing(t) // held back

		// Once the idle timeout passed, open stream 3, and only end it, and
		// acknowledge the PING, once HTTP2IdleCloseTimeout passed too.
		time.Sleep(time.Until(start.Add(2 * idleTimeout)))
		c.writeHeaders(t, 3, h2cRequestHeaders("block"))
		c.writeBody(t, 3, []byte("payload"), false)
		time.Sleep(time.Until(start.Add(idleTimeout + idleCloseTimeout + 2*idleTimeout)))
		c.writeBody(t, 3, []byte("-3"), true)
		c.ackPing(t, ping)

		last, bodies := c.nextGoAwayWithResponses(t, 3)
		assert.Equal(t, uint32(3), last, "second GOAWAY must carry stream 3")
		assert.Equal(t, map[uint32]string{3: "payload-3"}, bodies, "stream 3 must be served in full")
		c.readUntilClosedWithoutRestart(t)
		awaitStopped(t, stopErr)
	})

	t.Run("goes idle during Stop", func(t *testing.T) {
		t.Parallel()
		// HTTP2IdleCloseTimeout is longer than the PING ACK timeout of the
		// shutdown, 1s.
		const (
			idleTimeout      = 100 * time.Millisecond
			idleCloseTimeout = 1200 * time.Millisecond
		)

		inbound, h := startBlockingInbound(t, IdleTimeout(idleTimeout), HTTP2IdleCloseTimeout(idleCloseTimeout),
			ShutdownTimeout(5*testtime.Second))
		c := dialManualPingH2C(t, inbound.Addr().String())
		c.ping(t) // for the server's SETTINGS
		c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload-1"))
		h.awaitEntered(t)

		stopErr := make(chan error, 1)
		go func() { stopErr <- inbound.Stop() }()
		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		ping := c.nextPing(t) // held back

		// Stream 1 completes: the connection goes idle as Stop drains it.
		h.releaseAll()
		require.Equal(t, map[uint32]string{1: "payload-1"}, c.responses(t, 1), "stream 1 must complete")
		idle := time.Now()

		// Once the idle timeout passed, open stream 3 and stall in the middle
		// of its DATA frame until HTTP2IdleCloseTimeout passed too: only
		// ShutdownTimeout bounds the wait.
		time.Sleep(2 * idleTimeout)
		body := []byte("payload-3")
		c.writeHeaders(t, 3, h2cRequestHeaders("block"))
		c.writeRawFramePrefix(t, http2.FrameData, http2.FlagDataEndStream, 3, len(body), body[:4])
		time.Sleep(time.Until(idle.Add(idleTimeout + idleCloseTimeout + 3*idleTimeout)))
		_, err := c.conn.Write(body[4:])
		require.NoError(t, err, "failed to end stream 3")
		c.ackPing(t, ping)

		last, bodies := c.nextGoAwayWithResponses(t, 3)
		assert.Equal(t, uint32(3), last, "second GOAWAY must carry stream 3")
		assert.Equal(t, map[uint32]string{3: "payload-3"}, bodies, "stream 3 must be served in full")
		c.readUntilClosedWithoutRestart(t)
		awaitStopped(t, stopErr)
	})
}

// TestInboundH2CIdleCloseMetrics lets an h2c connection go idle: the
// transport of the inbound must count it as it closes it, and as a hard close
// if the client stalls in the middle of a frame instead of acknowledging the
// PING.
func TestInboundH2CIdleCloseMetrics(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name             string
		idleCloseTimeout time.Duration // the default, 5s, if 0
		wantHard         int64
	}{
		{name: "graceful"},
		{name: "hard", idleCloseTimeout: 300 * time.Millisecond, wantHard: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := metrics.New()
			tr := NewTransport(Meter(root.Scope()), ServiceName("test-svc"))
			inbound, h := startBlockingInboundOn(t, tr, IdleTimeout(h2cIdleTimeout), HTTP2IdleCloseTimeout(tt.idleCloseTimeout))
			h.releaseAll()
			c := dialManualPingH2C(t, inbound.Addr().String())
			c.ping(t) // for the server's SETTINGS
			c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload-1"))
			h.awaitEntered(t)
			require.Equal(t, map[uint32]string{1: "payload-1"}, c.responses(t, 1), "stream 1 must complete")

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			ping := c.nextPing(t)
			if tt.wantHard > 0 {
				c.writeRawFramePrefix(t, http2.FrameHeaders, http2.FlagHeadersEndHeaders, 3, 32, []byte{0x82})
			} else {
				c.ackPing(t, ping)
			}
			assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
			c.readUntilClosed(t)

			tags := metrics.Tags{"component": "yarpc", "service": "test-svc", "transport": "http"}
			counters := root.Snapshot().Counters
			assert.Contains(t, counters,
				metrics.Snapshot{Name: "http2_inbound_idle_closes_total", Value: 1, Tags: tags})
			assert.Contains(t, counters,
				metrics.Snapshot{Name: "http2_inbound_idle_hard_closes_total", Value: tt.wantHard, Tags: tags})
		})
	}
}

// TestInboundH2CIdleCloseMidHeadersStall lets an h2c connection go idle, then
// stalls mid-HEADERS (either incomplete HEADERS payload or HEADERS without
// END_HEADERS) without ACKing the PING: the hard-close fallback's second GOAWAY
// must not advertise a stream that never reached a handler.
func TestInboundH2CIdleCloseMidHeadersStall(t *testing.T) {
	t.Parallel()

	t.Run("partial HEADERS payload", func(t *testing.T) {
		t.Parallel()
		_, h, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		c.nextPing(t) // held back

		// Write stream 3's 9-byte HEADERS header + partial payload and stall.
		c.writeRawFramePrefix(t, http2.FrameHeaders, http2.FlagHeadersEndHeaders, 3, 32, []byte{0x82, 0x86, 0x84, 0x41})

		assert.Equal(t, uint32(1), c.nextGoAway(t),
			"second GOAWAY must carry stream 1, not stream 3 whose HEADERS payload never completed")
		c.readUntilClosed(t)
		h.assertNotCalled(t, "stream 3 must not reach the handler")
	})

	t.Run("HEADERS without END_HEADERS", func(t *testing.T) {
		t.Parallel()
		inbound, h := startBlockingInbound(t, IdleTimeout(h2cIdleTimeout))
		h.releaseAll()
		c := dialManualPingH2C(t, inbound.Addr().String())
		c.ping(t) // ensure SETTINGS processed and idle timer armed with 0 streams

		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		c.nextPing(t) // held back

		// Write stream 1 HEADERS without END_HEADERS, followed by silence.
		c.writeHeadersFragment(t, 1, h2cRequestHeaders("block"), false)

		assert.Equal(t, uint32(0), c.nextGoAway(t),
			"second GOAWAY must carry 0 when stream 1 HEADERS lacked END_HEADERS")
		c.readUntilClosed(t)
		h.assertNotCalled(t, "stream 1 must not reach the handler")
	})
}

// TestInboundH2CIdleCloseStalledDataBoundsWait verifies that once the first
// GOAWAY is sent on idle close, a client that never ACKs the PING, opens a
// stream, and stalls inside a DATA frame is still eventually closed within a
// bounded wait even when ReadTimeout is unset.
func TestInboundH2CIdleCloseStalledDataBoundsWait(t *testing.T) {
	t.Parallel()

	t.Run("IdleTimeout only", func(t *testing.T) {
		t.Parallel()
		_, _, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout))
		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		c.nextPing(t) // held back

		// Open stream 3 and stall mid-DATA with no ReadTimeout configured.
		c.writeHeaders(t, 3, h2cRequestHeaders("block"))
		c.writeRawFramePrefix(t, http2.FrameData, 0, 3, 100, []byte("hello"))

		require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(8*testtime.Second)))
		assert.Equal(t, uint32(3), c.nextGoAway(t),
			"second GOAWAY must arrive within a bounded wait even when active and stalled mid-DATA")
		c.readUntilClosed(t)
	})

	t.Run("HTTP2IdleCloseTimeout", func(t *testing.T) {
		t.Parallel()
		const customCap = 2 * time.Second
		_, _, c := startIdleH2C(t, IdleTimeout(h2cIdleTimeout), HTTP2IdleCloseTimeout(customCap))
		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		c.nextPing(t) // held back
		start := time.Now()

		c.writeHeaders(t, 3, h2cRequestHeaders("block"))
		c.writeRawFramePrefix(t, http2.FrameData, 0, 3, 100, []byte("hello"))

		require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(4*testtime.Second)))
		assert.Equal(t, uint32(3), c.nextGoAway(t),
			"second GOAWAY must arrive when HTTP2IdleCloseTimeout elapses")
		assert.GreaterOrEqual(t, time.Since(start), customCap*9/10)
		c.readUntilClosed(t)
	})

	t.Run("ReadTimeout", func(t *testing.T) {
		t.Parallel()
		_, _, c := startIdleH2C(t, ReadTimeout(time.Second))
		assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
			"first GOAWAY must reserve the whole stream ID space")
		c.nextPing(t) // held back

		c.writeHeaders(t, 3, h2cRequestHeaders("block"))
		c.writeRawFramePrefix(t, http2.FrameData, 0, 3, 100, []byte("hello"))

		require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(5*testtime.Second)))
		for {
			f := c.next(t)
			if ga, ok := f.(*http2.GoAwayFrame); ok {
				assert.Equal(t, http2.ErrCodeNo, ga.ErrCode)
				assert.Equal(t, uint32(3), ga.LastStreamID)
				break
			}
		}
		c.readUntilClosed(t)
	})
}

// TestInboundH2CStopWithIdleCloseConn verifies that Stop drains and closes
// idle-close h2c connections without requiring the client to close its socket
// first, and guards the shallow copy of http2.Server (sharing its internal
// state) in Inbound.start: even when a client stalls mid-frame so client
// GOAWAY injection cannot run, http.Server.Shutdown must still reach
// noIdleCloseH2S's connections and return nil well before ShutdownTimeout.
func TestInboundH2CStopWithIdleCloseConn(t *testing.T) {
	t.Parallel()

	shutdownTimeout := 4 * testtime.Second
	for _, tt := range []struct {
		name string
		opt  InboundOption
	}{
		{name: "IdleTimeout", opt: IdleTimeout(time.Minute)},
		{name: "ReadTimeout", opt: ReadTimeout(time.Minute)},
	} {
		t.Run(tt.name+"/idle", func(t *testing.T) {
			t.Parallel()
			inbound, _, c := startIdleH2C(t, tt.opt, ShutdownTimeout(shutdownTimeout))

			start := time.Now()
			stopErr := make(chan error, 1)
			go func() { stopErr <- inbound.Stop() }()

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			c.ackPing(t, c.nextPing(t))
			assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry the last processed stream")
			// Do NOT close c from the client side: the server's Shutdown must
			// close the idle connection.
			c.readUntilClosedWithoutRestart(t)

			select {
			case err := <-stopErr:
				require.NoError(t, err, "Stop must return nil before ShutdownTimeout")
			case <-time.After(shutdownTimeout + 2*testtime.Second):
				require.FailNow(t, "Stop did not return")
			}
			assert.Less(t, time.Since(start), shutdownTimeout,
				"Stop must complete before ShutdownTimeout")
		})

		t.Run(tt.name+"/in-flight completes", func(t *testing.T) {
			t.Parallel()
			inbound, h := startBlockingInbound(t, tt.opt, ShutdownTimeout(shutdownTimeout))
			c := dialManualPingH2C(t, inbound.Addr().String())
			c.ping(t)
			c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload-1"))
			h.awaitEntered(t)

			start := time.Now()
			stopErr := make(chan error, 1)
			go func() { stopErr <- inbound.Stop() }()

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			c.ackPing(t, c.nextPing(t))
			assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry stream 1")

			h.releaseAll()
			assert.Equal(t, map[uint32]string{1: "payload-1"}, c.responses(t, 1))
			// Client keeps socket open; server must close it after draining.
			c.readUntilClosedWithoutRestart(t)

			select {
			case err := <-stopErr:
				require.NoError(t, err, "Stop must return nil before ShutdownTimeout")
			case <-time.After(shutdownTimeout + 2*testtime.Second):
				require.FailNow(t, "Stop did not return")
			}
			assert.Less(t, time.Since(start), shutdownTimeout,
				"Stop must complete before ShutdownTimeout once the in-flight stream finishes")
		})

		t.Run(tt.name+"/mid-frame stall reached by Server.Shutdown", func(t *testing.T) {
			t.Parallel()
			if xNetUsesServerWrap() {
				t.Skip("x/net/http2 server_wrap.go creates a one-off http.Server when ServeConnOpts.BaseConfig != nil, so http.Server.Shutdown does not reach hijacked h2c connections")
			}
			inbound, _, c := startIdleH2C(t, tt.opt, ShutdownTimeout(shutdownTimeout))

			start := time.Now()
			stopErr := make(chan error, 1)
			go func() { stopErr <- inbound.Stop() }()

			assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
				"first GOAWAY must reserve the whole stream ID space")
			c.nextPing(t) // held back
			// Stall mid-HEADERS so client GOAWAY injection cannot reach a frame
			// boundary; only http.Server.Shutdown via shared http2.Server state
			// can trigger the server's GOAWAY and close before ShutdownTimeout.
			c.writeRawFramePrefix(t, http2.FrameHeaders, http2.FlagHeadersEndHeaders, 3, 32, []byte{0x82, 0x86, 0x84, 0x41})

			assert.Equal(t, uint32(1), c.nextGoAway(t), "second GOAWAY must carry stream 1")
			c.readUntilClosedWithoutRestart(t)

			select {
			case err := <-stopErr:
				require.NoError(t, err, "Stop must return nil before ShutdownTimeout via shared http2.Server state")
			case <-time.After(shutdownTimeout + 2*testtime.Second):
				require.FailNow(t, "Stop did not return")
			}
			assert.Less(t, time.Since(start), shutdownTimeout,
				"Stop must complete before ShutdownTimeout via shared http2.Server state")
		})
	}
}

// TestInboundH2CIdleCloseLateSettings verifies the !sawSettings guard end to
// end: if a client sends only the HTTP/2 client preface without SETTINGS, the
// reader must not inject clientGoAway ahead of SETTINGS when the PING ACK
// times out (which would trigger PROTOCOL_ERROR). Once SETTINGS arrives, the
// injected GOAWAY produces a clean NO_ERROR GOAWAY(0) and close.
func TestInboundH2CIdleCloseLateSettings(t *testing.T) {
	t.Parallel()
	const (
		shortIdle      = 100 * time.Millisecond
		pingAckTimeout = time.Second
	)
	inbound, _ := startBlockingInbound(t, IdleTimeout(shortIdle))
	c := dialManualPingH2CNoPreface(t, inbound.Addr().String())
	_, err := io.WriteString(c.conn, http2.ClientPreface)
	require.NoError(t, err, "failed to write client preface")

	// Read frames without auto-ACKing server SETTINGS, so the client sends no
	// frames at all after the preface.
	readNoAutoAck := func() http2.Frame {
		for {
			f, err := c.framer.ReadFrame()
			require.NoError(t, err, "failed to read frame")
			switch f.(type) {
			case *http2.SettingsFrame, *http2.WindowUpdateFrame:
				continue
			}
			return f
		}
	}

	ga, ok := readNoAutoAck().(*http2.GoAwayFrame)
	require.True(t, ok, "want first GOAWAY")
	assert.Equal(t, http2.ErrCodeNo, ga.ErrCode)
	assert.Equal(t, uint32(math.MaxInt32), ga.LastStreamID,
		"first GOAWAY must reserve the whole stream ID space")
	ping, ok := readNoAutoAck().(*http2.PingFrame)
	require.True(t, ok && !ping.IsAck(), "want PING after first GOAWAY")

	// Wait past pingAckTimeout (1s) so wakeReader runs while !sawSettings,
	// staying well before x/net/http2's 2s firstSettingsTimeout.
	c.assertSilent(t, pingAckTimeout+100*time.Millisecond,
		"must not inject GOAWAY ahead of client SETTINGS or send PROTOCOL_ERROR")

	// Sending client SETTINGS now lets the reader inject clientGoAway after it.
	require.NoError(t, c.framer.WriteSettings(), "failed to write late client SETTINGS")
	assert.Equal(t, uint32(0), c.nextGoAway(t), "second GOAWAY must use NO_ERROR with lastStreamID=0")
	c.readUntilClosed(t)
}

// TestInboundH2CIdleCloseProgressingUpload verifies that a client whose PING
// ACK is held back while it streams a slow, misaligned multi-frame upload
// (where each write straddles a frame boundary) still triggers client GOAWAY
// injection at the first intra-read frame boundary, so the upload completes
// instead of being hard-closed when HTTP2IdleCloseTimeout elapses.
func TestInboundH2CIdleCloseProgressingUpload(t *testing.T) {
	t.Parallel()
	const (
		shortIdle       = 200 * time.Millisecond
		idleCloseCap    = 1500 * time.Millisecond
		numFrames       = 12
		framePayloadLen = 5000 // 5009B frame, misaligned with 4KiB bufio.Reader
		splitOffset     = 2500
		chunkDelay      = 175 * time.Millisecond // 12 * 175ms = 2.1s > idleCloseCap
	)

	_, _, c := startIdleH2C(t, IdleTimeout(shortIdle), HTTP2IdleCloseTimeout(idleCloseCap))
	assert.Equal(t, uint32(math.MaxInt32), c.nextGoAway(t),
		"first GOAWAY must reserve the whole stream ID space")
	c.nextPing(t) // held back: never acknowledged

	// Build numFrames DATA frames on stream 3 and feed them in writes that
	// always start and end in the middle of a frame, while crossing a clean
	// frame boundary inside each write.
	var (
		rawFrames [][]byte
		wantBody  bytes.Buffer
	)
	for i := 0; i < numFrames; i++ {
		payload := bytes.Repeat([]byte{byte('a' + i%26)}, framePayloadLen)
		wantBody.Write(payload)
		var buf bytes.Buffer
		require.NoError(t, http2.NewFramer(&buf, nil).WriteData(3, i == numFrames-1, payload))
		rawFrames = append(rawFrames, buf.Bytes())
	}

	c.writeHeaders(t, 3, h2cRequestHeaders("block"))
	c.openWindow(t, 3, uint32(wantBody.Len()+65536))

	writeDone := make(chan error, 1)
	go func() {
		if _, err := c.conn.Write(rawFrames[0][:splitOffset]); err != nil {
			writeDone <- err
			return
		}
		for i := 1; i < len(rawFrames); i++ {
			time.Sleep(chunkDelay)
			chunk := append(append([]byte(nil), rawFrames[i-1][splitOffset:]...), rawFrames[i][:splitOffset]...)
			if _, err := c.conn.Write(chunk); err != nil {
				writeDone <- err
				return
			}
		}
		time.Sleep(chunkDelay)
		_, err := c.conn.Write(rawFrames[len(rawFrames)-1][splitOffset:])
		writeDone <- err
	}()

	last, bodies := c.nextGoAwayWithResponses(t, 3)
	require.NoError(t, <-writeDone, "progressing upload must not be aborted by HTTP2IdleCloseTimeout")
	assert.Equal(t, uint32(3), last, "second GOAWAY must carry stream 3")
	assert.Equal(t, wantBody.String(), bodies[3], "progressing upload must be served in full")
	c.readUntilClosed(t)
}

// xNetUsesServerWrap reports whether x/net/http2 is built with Go 1.27's
// net/http wrapper (server_wrap.go), where ServeConn with a non-nil BaseConfig
// spins up a one-off http.Server so http.Server.Shutdown cannot reach hijacked
// h2c connections.
func xNetUsesServerWrap() bool {
	f, ok := reflect.TypeOf(http2.Server{}).FieldByName("state")
	if !ok || f.Type.Kind() != reflect.Ptr {
		return false
	}
	_, ok = f.Type.Elem().FieldByName("serveConnFunc")
	return ok
}

// startIdleH2C starts an inbound with opts, and an h2c client that completes
// a call on stream 1 to it: the connection is idle from then on.
func startIdleH2C(t *testing.T, opts ...InboundOption) (*Inbound, *blockingHandler, *manualPingH2CConn) {
	inbound, h := startBlockingInbound(t, opts...)
	h.releaseAll()
	c := dialManualPingH2C(t, inbound.Addr().String())
	c.ping(t) // for the server's SETTINGS
	c.openStream(t, 1, h2cRequestHeaders("block"), []byte("payload-1"))
	h.awaitEntered(t)
	require.Equal(t, map[uint32]string{1: "payload-1"}, c.responses(t, 1), "stream 1 must complete")
	return inbound, h, c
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

// nextGoAwayWithResponses reads the next GOAWAY, and the responses on
// streamIDs until each ends, which may come before or after it, and returns
// the last stream ID of the GOAWAY, and the bodies of the responses. Each
// must have status 200. The GOAWAY may be repeated, but not changed.
func (c *manualPingH2CConn) nextGoAwayWithResponses(t *testing.T, streamIDs ...uint32) (uint32, map[uint32]string) {
	open := make(map[uint32]bool, len(streamIDs))
	for _, id := range streamIDs {
		open[id] = true
	}
	bodies := make(map[uint32]string, len(streamIDs))
	var (
		goAway       bool
		lastStreamID uint32
	)
	for !goAway || len(open) > 0 {
		f := c.next(t)
		if g, ok := f.(*http2.GoAwayFrame); ok {
			assert.Equal(t, http2.ErrCodeNo, g.ErrCode, "graceful shutdown must use NO_ERROR")
			if goAway {
				assert.Equal(t, lastStreamID, g.LastStreamID, "a repeated GOAWAY must not change the last stream ID")
			}
			goAway, lastStreamID = true, g.LastStreamID
			continue
		}
		id := f.Header().StreamID
		require.True(t, open[id], "unexpected frame %v", f)
		switch f := f.(type) {
		case *http2.MetaHeadersFrame:
			if status := f.PseudoValue("status"); status != "" {
				assert.Equal(t, "200", status, "unexpected status for stream %d", id)
			}
			if f.StreamEnded() {
				delete(open, id)
			}
		case *http2.DataFrame:
			bodies[id] += string(f.Data())
			if f.StreamEnded() {
				delete(open, id)
			}
		case *http2.RSTStreamFrame:
			require.FailNow(t, "stream reset", "stream %d was reset with %v", id, f.ErrCode)
		}
	}
	return lastStreamID, bodies
}

// readUntilClosedWithoutRestart reads frames like readUntilClosed, and fails
// on a PING or a GOAWAY reserving the whole stream ID space: the graceful
// shutdown must not start over.
func (c *manualPingH2CConn) readUntilClosedWithoutRestart(t *testing.T, streamIDs ...uint32) {
	for {
		f, err := c.framer.ReadFrame()
		if err != nil {
			require.ErrorIs(t, err, io.EOF, "the server must close the connection")
			return
		}
		switch f := f.(type) {
		case *http2.GoAwayFrame:
			assert.NotEqual(t, uint32(math.MaxInt32), f.LastStreamID, "the graceful shutdown started over")
		case *http2.PingFrame:
			assert.True(t, f.IsAck(), "the graceful shutdown started over: unexpected %v", f)
		}
		for _, id := range streamIDs {
			assert.NotEqual(t, id, f.Header().StreamID, "unexpected frame %v", f)
		}
	}
}

// awaitListenerClosed waits until the inbound listening on addr refuses new
// connections: its Stop began.
func awaitListenerClosed(t *testing.T, addr string) {
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err != nil
	}, 5*testtime.Second, testtime.Millisecond, "Stop must close the listener")
}

// awaitStopped waits for Stop, which must succeed, to return on stopErr.
func awaitStopped(t *testing.T, stopErr <-chan error) {
	select {
	case err := <-stopErr:
		require.NoError(t, err, "Stop must succeed once the connection closed")
	case <-time.After(5 * testtime.Second):
		require.FailNow(t, "Stop did not return after the connection closed")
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
