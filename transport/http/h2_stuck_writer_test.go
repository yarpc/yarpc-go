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
	"context"
	"net"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/transport/internal/connpool"
	"golang.org/x/net/http2"
)

// gateConn is a connection whose writes can be made to block, as writes to a
// peer that stopped reading do once the socket's buffers are full. Closing it
// releases them, as closing a real connection does.
type gateConn struct {
	net.Conn
	block  atomic.Bool
	stuck  atomic.Int32 // writes blocked now
	closed chan struct{}
	once   sync.Once
}

func (c *gateConn) Write(b []byte) (int, error) {
	if c.block.Load() {
		c.stuck.Add(1)
		defer c.stuck.Add(-1)
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(b)
}

func (c *gateConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// stuckWriterConn returns a ready connection to a raw server, on which a write
// is stuck: the peer stopped reading, and a request sent after that holds
// x/net's write mutex, which every State call waits for, until the connection
// is closed. It must be called after h2Timings.
func stuckWriterConn(t *testing.T) (*rawH2Server, *connpool.Pool[*http2.ClientConn], *connpool.Wrapper[*http2.ClientConn]) {
	t.Helper()
	s := newRawH2Server(t)
	var dialed atomic.Pointer[gateConn]
	tr := NewTransport(DialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		g := &gateConn{Conn: c, closed: make(chan struct{})}
		dialed.Store(g)
		return g, nil
	}))
	_, pool := newWatchedPoolOn(t, tr, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond, "the connection never became ready")
	gate := dialed.Load()
	require.NotNil(t, gate)

	gate.block.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url()+"/", nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (&h2ConnSender{wrapper: w, pool: pool}).Do(req)
	}()
	t.Cleanup(func() {
		cancel()
		_ = gate.Close()
		<-done
	})
	require.Eventually(t, func() bool { return gate.stuck.Load() > 0 }, 5*time.Second, time.Millisecond,
		"the request's write never got stuck")
	return s, pool, w
}

// NewClientConn writes the connection preface before it returns, and takes no
// context. A dial whose first write blocks, as a connection does that
// handshakes on first use against a peer that never answers, must not hold up
// the pool's shutdown, or the scaling slot it holds, until the write ends on
// its own.
func TestPoolStopEndsADialBlockedInTheConnectionPreface(t *testing.T) {
	s := newRawH2Server(t)
	var dialed atomic.Pointer[gateConn]
	tr := NewTransport(DialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		g := &gateConn{Conn: c, closed: make(chan struct{})}
		g.block.Store(true)
		dialed.Store(g)
		return g, nil
	}))
	_, pool := newWatchedPoolOn(t, tr, s.addr())
	t.Cleanup(func() { // runs before the pool's own, which a blocked write would hold up
		if g := dialed.Load(); g != nil {
			_ = g.Close()
		}
	})

	pool.Warm()
	require.Eventually(t, func() bool {
		g := dialed.Load()
		return g != nil && g.stuck.Load() > 0
	}, 5*time.Second, time.Millisecond, "the preface write never blocked")

	pool.Stop()
	waited := make(chan struct{})
	go func() {
		pool.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the pool was still stopping 5s after Stop, with a dial blocked in the preface write")
	}
	assert.Empty(t, pool.LoadConns(), "the blocked dial added no connection")
}

// A request that times out while a write on its connection is stuck must give
// its caller the error at its own deadline, not when the connection is closed:
// checking the connection's state would wait for the write mutex the stuck
// write holds.
func TestH2ConnSenderTimeoutIsReturnedWhileAWriteIsStuck(t *testing.T) {
	h2Timings(t, time.Hour, time.Hour)
	s, pool, w := stuckWriterConn(t)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url()+"/", nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := (&h2ConnSender{wrapper: w, pool: pool}).Do(req)
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("the request was still waiting 5s after its 200ms deadline")
	}
	assert.True(t, w.IsActive(), "a request that timed out is not a reason to evict the connection")
}

// A write stuck on a connection holds x/net's write mutex, which its state
// polls wait for under legacy x/net/http2. The watcher must still hear of the
// connection going away, and exit when the pool stops, even with a write stuck.
func TestWatchH2ConnWithAStuckWriteStillHearsOfGoAwayAndOfStop(t *testing.T) {
	h2Timings(t, 5*time.Millisecond, time.Hour)
	s, pool, w := stuckWriterConn(t)
	if !xNetUsesTransportWrap() {
		require.Eventually(t, pollIsWaitingForState, 5*time.Second, 10*time.Millisecond,
			"no state poll is waiting for the stuck write")
	}

	// The stuck request is stream 1: the peer keeps it, and takes no more.
	require.NoError(t, s.conn(t, 0).goAway(1))
	require.Eventually(t, func() bool { return w.GetState() == connpool.StateRetiring },
		5*time.Second, time.Millisecond, "the watcher did not hear of the GOAWAY")

	pool.Stop()
	waitStopped(t, w)
}

// A write stuck on a connection holds x/net's write mutex, which the state poll
// waits for under legacy x/net/http2, so the poll cannot be what finds out the
// peer has stopped answering. The ping that does must not wait for the poll: a
// connection whose peer stopped reading would otherwise stay in the pool,
// taking calls, until x/net's own health check gave up on it, a read-idle
// timeout and a ping timeout later.
func TestWatchH2ConnWithAStuckWriteRetiresAConnectionThatStopsAnswering(t *testing.T) {
	h2Timings(t, 5*time.Millisecond, 100*time.Millisecond)
	_, _, w := stuckWriterConn(t)
	if !xNetUsesTransportWrap() {
		require.Eventually(t, pollIsWaitingForState, 5*time.Second, 10*time.Millisecond,
			"no state poll is waiting for the stuck write")
	}

	require.Eventually(t, func() bool { return w.GetState() == connpool.StateRetiring },
		5*time.Second, time.Millisecond, "the connection that stopped answering was not retired")
}

// xNetUsesTransportWrap reports whether x/net/http2 is built with Go 1.27's
// net/http.ClientConn wrapper (transport_wrap.go), where ClientConn.State does
// not acquire x/net's write mutex and therefore never blocks on a stuck write.
func xNetUsesTransportWrap() bool {
	_, ok := reflect.TypeOf(http2.ClientConn{}).FieldByName("cc")
	return ok
}

// pollIsWaitingForState reports whether a goroutine is blocked in
// http2.ClientConn.State.
func pollIsWaitingForState() bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	return strings.Contains(string(buf), "http2.(*ClientConn).State(")
}
