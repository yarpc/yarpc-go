// Copyright (c) 2026 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons whom the Software is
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

package grpc

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/peer"
	"go.uber.org/yarpc/peer/hostport"
	"go.uber.org/yarpc/transport/internal/connpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// loopbackDialer is a ContextDialer that a test can make refuse every dial,
// and whose connections it can break, as a network failure would.
type loopbackDialer struct {
	refuse atomic.Bool

	mu    sync.Mutex
	conns []net.Conn
}

func (d *loopbackDialer) dial(ctx context.Context, addr string) (net.Conn, error) {
	if d.refuse.Load() {
		return nil, errors.New("test: connection refused")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	return c, nil
}

// kill closes the i-th connection the dialer made.
func (d *loopbackDialer) kill(i int) {
	d.mu.Lock()
	c := d.conns[i]
	d.mu.Unlock()
	_ = c.Close()
}

func newLoopbackClient(tb testing.TB, addr string, d *loopbackDialer, topts ...TransportOption) *loopbackClient {
	tb.Helper()
	tr := NewTransport(topts...)
	out := tr.NewOutbound(peer.NewSingle(hostport.Identify(addr), tr.NewDialer(ContextDialer(d.dial))))
	require.NoError(tb, tr.Start())
	require.NoError(tb, out.Start())
	return &loopbackClient{tr: tr, out: out}
}

// runCallers makes count calls with callers goroutines at a time, and returns
// how many failed.
func runCallers(callers, count int, call func() error) (failed int64) {
	var next, errs atomic.Int64
	var wg sync.WaitGroup
	for range min(callers, count) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(count) {
				if call() != nil {
					errs.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	return errs.Load()
}

// startStoppableGRPCServer serves gRPC on addr until the returned function is
// called, or the test ends, and returns the address it listens on.
func startStoppableGRPCServer(t *testing.T, addr string) (listening string, stop func()) {
	t.Helper()
	lis, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	server := grpc.NewServer()
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return lis.Addr().String(), server.Stop
}

// poolConnsReady returns how many of the pool's connections are marked ready.
func poolConnsReady(p *connpool.Pool[*grpc.ClientConn]) int {
	n := 0
	for _, w := range p.LoadConns() {
		if w.IsReady() {
			n++
		}
	}
	return n
}

func TestConnIsReady(t *testing.T) {
	t.Run("a connection that has not connected", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		assert.False(t, connIsReady(cc), "a new client is idle")
	})
	t.Run("a connection that has connected", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		cc.Connect()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, waitForConnReady(ctx, cc))
		assert.True(t, connIsReady(cc))
	})
	t.Run("a connection that is closed", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		cc.Connect()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, waitForConnReady(ctx, cc))
		require.NoError(t, cc.Close())
		assert.False(t, connIsReady(cc))
	})
}

// The pool records whether a connection is ready as it joins, so that nothing
// is routed to one that is not in the moment before its monitor has looked.
func TestNewPeerRecordsReadinessWhenConnectionsJoin(t *testing.T) {
	p := startTestPeer(t, NewTransport())
	require.NotNil(t, p.pool.ReadyNow)

	conns := p.pool.LoadConns()
	require.NotEmpty(t, conns)
	for _, w := range conns {
		assert.False(t, w.IsReady(), "nothing is listening, so the connection was never ready")
	}
}

func TestPoolRecordsAReadyConnectionAsReadyWhenItJoins(t *testing.T) {
	addr, _ := startStoppableGRPCServer(t, "127.0.0.1:0")
	p := peerForPool(t, connpool.Config{}, nil)
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
		cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err == nil {
			t.Cleanup(func() { _ = cc.Close() })
		}
		return cc, err
	}
	p.pool.Ready = waitForConnReady

	w, err := p.pool.AddReadyConn()

	require.NoError(t, err)
	assert.True(t, w.IsReady(), "a connection the pool waited for is ready when it joins")
}

// A connection that has never connected is not ready, whatever the pool
// assumed when it was added.
func TestMonitorConnWrapperMarksUnconnectedConnNotReady(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	w, err := p.pool.AddConn()
	require.NoError(t, err)

	require.Eventually(t, func() bool { return !w.IsReady() },
		2*time.Second, time.Millisecond, "nothing is listening, so the connection cannot be ready")
}

// The pool's view of a connection follows the connection through losing its
// server and getting it back.
func TestMonitorConnWrapperTracksConnectionReadiness(t *testing.T) {
	addr, stopServer := startStoppableGRPCServer(t, "127.0.0.1:0")
	p := peerForPool(t, connpool.Config{}, nil)
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
		cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err == nil {
			t.Cleanup(func() { _ = cc.Close() })
		}
		return cc, err
	}
	w, err := p.pool.AddConn()
	require.NoError(t, err)

	require.Eventually(t, w.IsReady, 10*time.Second, time.Millisecond, "the connection is ready once it has connected")

	// Take the server away on its address, and bring a new one back there.
	stopServer()
	require.Eventually(t, func() bool { return !w.IsReady() }, 10*time.Second, time.Millisecond,
		"the connection is not ready once its server is gone")

	startStoppableGRPCServer(t, addr)
	require.Eventually(t, w.IsReady, 30*time.Second, 10*time.Millisecond,
		"the connection is ready again once it has reconnected")
}

// One of several connections breaks and cannot reconnect. Requests must be
// served by the others, not sent to the broken one, which has nothing in
// flight and so looks the least loaded.
func TestRequestsAvoidBrokenConnection(t *testing.T) {
	srv := startLoopbackServer(t)
	srv.delay.Store(int64(time.Millisecond))
	d := &loopbackDialer{}
	c := newLoopbackClient(t, srv.addr, d, MinConnections(3))
	defer c.close()
	require.NoError(t, c.call())
	c.waitReady(t, 3)

	d.refuse.Store(true)
	d.kill(0)
	require.Eventually(t, func() bool { return poolConnsReady(c.pool()) == 2 }, 10*time.Second, time.Millisecond,
		"the pool must notice that a connection has stopped being ready")

	failed := runCallers(8, 400, c.call)

	assert.Zero(t, failed, "every call is served by a connection that works")
}

// With no connection ready, which is what the pool sees while its destination
// is unreachable, the pool picks among the connections it has as it always did:
// calls fail, quickly, rather than hang, and they succeed again once the
// connections come back.
func TestRequestsFailFastAndRecoverWhenNoConnectionIsReady(t *testing.T) {
	srv := startLoopbackServer(t)
	d := &loopbackDialer{}
	c := newLoopbackClient(t, srv.addr, d, MinConnections(3))
	defer c.close()
	require.NoError(t, c.call())
	c.waitReady(t, 3)

	d.refuse.Store(true)
	for i := range 3 {
		d.kill(i)
	}
	require.Eventually(t, func() bool { return poolConnsReady(c.pool()) == 0 }, 10*time.Second, time.Millisecond)

	start := time.Now()
	for range 20 {
		assert.Error(t, c.call(), "nothing is connected")
	}
	assert.Less(t, time.Since(start), 5*time.Second, "calls fail fast, they do not wait for a connection")
	assert.Len(t, c.pool().LoadConns(), 3, "the pool keeps its connections to reconnect them")

	d.refuse.Store(false)
	require.Eventually(t, func() bool { return c.call() == nil }, 30*time.Second, 50*time.Millisecond,
		"calls succeed once the connections are back")
	require.Eventually(t, func() bool { return poolConnsReady(c.pool()) == 3 }, 30*time.Second, 10*time.Millisecond)
	assert.Zero(t, runCallers(8, 200, c.call))
}
