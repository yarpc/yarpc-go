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
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/peer"
	"go.uber.org/yarpc/peer/hostport"
	"go.uber.org/yarpc/transport/internal/connpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

func startPlainGRPCServer(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return lis.Addr().String()
}

// startHungListener returns the address of a listener that accepts
// connections and never says anything, so a gRPC client stays connecting.
func startHungListener(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = lis.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return lis.Addr().String()
}

// unusedAddress returns an address nothing listens on.
func unusedAddress(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())
	return addr
}

func newTestGRPCClient(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func TestWaitForConnReady(t *testing.T) {
	t.Run("returns once the connection is ready", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		cc.Connect()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, waitForConnReady(ctx, cc))
		assert.Equal(t, connectivity.Ready, cc.GetState())
	})

	t.Run("returns at once for a connection that is already ready", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		cc.Connect()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, waitForConnReady(ctx, cc))

		expired, cancelNow := context.WithCancel(context.Background())
		cancelNow()
		assert.NoError(t, waitForConnReady(expired, cc), "a ready connection needs no waiting, whatever the context")
	})

	t.Run("asks an idle connection to connect", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		require.Equal(t, connectivity.Idle, cc.GetState(), "grpc.NewClient does not connect until asked")

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, waitForConnReady(ctx, cc))
	})

	t.Run("gives up on a connection that fails to connect", func(t *testing.T) {
		cc := newTestGRPCClient(t, unusedAddress(t))
		cc.Connect()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		err := waitForConnReady(ctx, cc)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed")
		assert.Less(t, time.Since(start), 5*time.Second, "it does not wait out grpc-go's own reconnect backoff")
	})

	t.Run("stops waiting when its context ends", func(t *testing.T) {
		cc := newTestGRPCClient(t, startHungListener(t))
		cc.Connect()

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := waitForConnReady(ctx, cc)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("reports a connection that was already closed", func(t *testing.T) {
		cc := newTestGRPCClient(t, startPlainGRPCServer(t))
		require.NoError(t, cc.Close())

		err := waitForConnReady(context.Background(), cc)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "closed")
	})

	t.Run("reports a connection closed while it waits", func(t *testing.T) {
		cc := newTestGRPCClient(t, startHungListener(t))
		cc.Connect()
		time.AfterFunc(50*time.Millisecond, func() { _ = cc.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := waitForConnReady(ctx, cc)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "closed")
	})
}

func TestNewPeerWaitsForNewConnectionsToBeReady(t *testing.T) {
	tr := NewTransport()
	p := startTestPeer(t, tr)
	assert.NotNil(t, p.pool.Ready, "the scaler must wait for the connections it adds")
}

// scaleUpOptions make a handful of concurrent calls enough to ask the pool for
// more connections: a connection is worth 4 streams (10 x (0.5 - 0.1)), one
// more is wanted at 5, and the pool may hold 8.
func scaleUpOptions(extra ...TransportOption) []TransportOption {
	return append([]TransportOption{
		WithDynamicConnectionScaling(true),
		MinConnections(1),
		MaxConnections(8),
		MaxConcurrentStreams(10),
		ScaleUpThreshold(0.5),
		ScaleDownGap(0.1),
	}, extra...)
}

// pumpedStreams is how many requests tests make the pool's connection look to
// have in flight to ask for more connections, and pumpedDials how many that
// asks the pool to dial: 40 requests need 10 connections at 4 streams each,
// the pool has one, and it has room for 7 more.
const (
	pumpedStreams = 40
	pumpedDials   = 7
)

// gatedDialer connects to its address like a plain dialer, but while it
// is holding connections it keeps each new one silent until the test lets go,
// so that the test, rather than the clock, decides when a handshake finishes.
type gatedDialer struct {
	dials  atomic.Int64
	refuse atomic.Bool

	mu   sync.Mutex
	gate chan struct{}
}

// hold makes every connection dialed from now on wait for the returned
// function to be called, or for the connection to be closed.
func (d *gatedDialer) hold() (release func()) {
	gate := make(chan struct{})
	d.mu.Lock()
	d.gate = gate
	d.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

func (d *gatedDialer) dial(ctx context.Context, addr string) (net.Conn, error) {
	d.dials.Add(1)
	if d.refuse.Load() {
		return nil, errors.New("test: connection refused")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	gate := d.gate
	d.mu.Unlock()
	if gate == nil {
		return c, nil
	}
	return &gatedConn{Conn: c, gate: gate, closed: make(chan struct{})}, nil
}

// gatedConn delivers nothing to the reader until its gate opens or it is
// closed. Writes are not delayed.
type gatedConn struct {
	net.Conn
	gate   <-chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (c *gatedConn) Read(p []byte) (int, error) {
	select {
	case <-c.gate:
	case <-c.closed:
	}
	return c.Conn.Read(p)
}

func (c *gatedConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func newGatedClient(t *testing.T, addr string, d *gatedDialer, topts ...TransportOption) *loopbackClient {
	t.Helper()
	tr := NewTransport(topts...)
	out := tr.NewOutbound(peer.NewSingle(hostport.Identify(addr), tr.NewDialer(ContextDialer(d.dial))))
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())
	c := &loopbackClient{tr: tr, out: out}
	t.Cleanup(c.close)
	return c
}

// peerOf returns the client's only peer.
func peerOf(c *loopbackClient) *grpcPeer {
	c.tr.lock.Lock()
	defer c.tr.lock.Unlock()
	for _, p := range c.tr.peers {
		return p
	}
	return nil
}

// addStreams makes w look as if n more requests were in flight on it, which is
// all that the scale-up decision reads, and returns a function that takes them
// away again.
func addStreams(w *connpool.Wrapper[*grpc.ClientConn], n int) (undo func()) {
	for range n {
		w.IncStreamCount()
	}
	return func() {
		for range n {
			w.DecStreamCount()
		}
	}
}

// loadGRPC makes calls through c from callers goroutines until stop is closed,
// and returns a function that waits for them and says how many failed.
func loadGRPC(c *loopbackClient, callers int, stop <-chan struct{}) (wait func() int64) {
	var failed atomic.Int64
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if c.call() != nil {
					failed.Add(1)
				}
			}
		}()
	}
	return func() int64 {
		wg.Wait()
		return failed.Load()
	}
}

// heldScaleUp is a pool with one connection that has been asked for seven more,
// whose handshakes are all being held.
type heldScaleUp struct {
	c       *loopbackClient
	d       *gatedDialer
	root    *metrics.Root
	release func()
}

// startHeldScaleUp holds every connection dialed from here on, pushes the
// pool's connection over the scale-up threshold, and returns once the seven
// dials that asks for have started. None of them can finish before the test
// calls release.
func startHeldScaleUp(t *testing.T) *heldScaleUp {
	t.Helper()
	root := metrics.New()
	srv := startLoopbackServer(t)
	d := &gatedDialer{}
	c := newGatedClient(t, srv.addr, d, scaleUpOptions(Meter(root.Scope()))...)
	require.NoError(t, c.call())
	c.waitReady(t, 1)
	first := c.pool().LoadConns()[0]

	h := &heldScaleUp{c: c, d: d, root: root, release: d.hold()}
	t.Cleanup(h.release)
	t.Cleanup(addStreams(first, pumpedStreams))

	before := d.dials.Load()
	peerOf(c).tryScaleUp(first)
	require.Eventually(t, func() bool { return d.dials.Load()-before >= pumpedDials }, 5*time.Second, time.Millisecond,
		"the load must make the pool dial the connections it calls for")
	require.EqualValues(t, pumpedDials, d.dials.Load()-before, "and no more than the pool has room for")
	return h
}

// waitForPoolSize waits for the pool to have at least n connections, noting
// the state each connection was in when it was first seen in the pool.
func waitForPoolSize(t *testing.T, c *loopbackClient, n int) map[*connpool.Wrapper[*grpc.ClientConn]]connectivity.State {
	t.Helper()
	seen := map[*connpool.Wrapper[*grpc.ClientConn]]connectivity.State{}
	sample := func() int {
		conns := c.pool().LoadConns()
		for _, w := range conns {
			if _, ok := seen[w]; !ok {
				seen[w] = w.Conn.GetState()
			}
		}
		return len(conns)
	}
	deadline := time.Now().Add(10 * time.Second)
	for sample() < n && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	require.GreaterOrEqual(t, sample(), n, "the pool did not reach the size expected")
	return seen
}

// waitForPoolMetrics polls the pool's metrics until ok is satisfied, or for a
// few seconds, and returns what it last read. The metrics are updated just
// after a connection is added, so they can trail the pool by a moment.
func waitForPoolMetrics(t *testing.T, root *metrics.Root, ok func(gauges, counters map[string]int64) bool) (gauges, counters map[string]int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		gauges, counters = poolMetricSnapshot(t, root)
		if ok(gauges, counters) || time.Now().After(deadline) {
			return gauges, counters
		}
		time.Sleep(time.Millisecond)
	}
}

// The dials of one scale-up run at once, so that a load far over what the pool
// can carry is answered in about one connect time, not one per connection
// wanted. Every handshake here is held, so none of the dials can have finished
// by the time all seven have started: dialed one after another, the second
// would not start until the first was ready.
func TestScaleUpDialsConnectionsInParallel(t *testing.T) {
	h := startHeldScaleUp(t)

	assert.Len(t, h.c.pool().LoadConns(), 1, "none of them is connected yet")

	h.release()
	waitForPoolSize(t, h.c, 1+pumpedDials)
	gauges, counters := waitForPoolMetrics(t, h.root, func(gauges, counters map[string]int64) bool {
		return gauges["conn_pool_active_connections"] == 1+pumpedDials && counters["conn_pool_scale_up_total"] == pumpedDials
	})
	assert.EqualValues(t, 1+pumpedDials, gauges["conn_pool_active_connections"])
	assert.EqualValues(t, pumpedDials, counters["conn_pool_scale_up_total"], "each connection opened is a scale-up")
}

// A connection the scaler adds is not in the pool until it is connected, so no
// request can be routed to one that is still connecting.
func TestScaleUpPublishesOnlyConnectedConnections(t *testing.T) {
	h := startHeldScaleUp(t)
	first := h.c.pool().LoadConns()[0]

	assert.Len(t, h.c.pool().LoadConns(), 1, "connections still in their handshake are not in the pool")
	for range 20 {
		require.NoError(t, h.c.call(), "requests keep being served by the connection that works")
	}
	assert.Len(t, h.c.pool().LoadConns(), 1)
	assert.Same(t, first, h.c.pool().PickConn())

	h.release()
	seen := waitForPoolSize(t, h.c, 1+pumpedDials)

	assert.Len(t, seen, 1+pumpedDials)
	for w, state := range seen {
		assert.Equal(t, connectivity.Ready, state, "connection %p was in the pool before it was ready", w)
	}
	for range 20 {
		require.NoError(t, h.c.call())
	}
}

// The same under a real load: while the new connections connect, every request
// is served, by the connection that is ready.
func TestScaleUpUnderLoadServesRequestsWhileConnecting(t *testing.T) {
	srv := startLoopbackServer(t)
	srv.delay.Store(int64(5 * time.Millisecond))
	d := &gatedDialer{}
	c := newGatedClient(t, srv.addr, d, scaleUpOptions()...)
	require.NoError(t, c.call())
	c.waitReady(t, 1)
	release := d.hold()
	defer release()
	before := d.dials.Load()

	stop := make(chan struct{})
	wait := loadGRPC(c, 32, stop)
	require.Eventually(t, func() bool { return d.dials.Load() > before }, 5*time.Second, time.Millisecond,
		"the load must make the pool dial")
	time.Sleep(100 * time.Millisecond)
	assert.Len(t, c.pool().LoadConns(), 1, "nothing is published while every handshake is held")

	release()
	seen := waitForPoolSize(t, c, 2)
	close(stop)

	assert.Zero(t, wait(), "no call failed")
	for w, state := range seen {
		assert.Equal(t, connectivity.Ready, state, "connection %p was in the pool before it was ready", w)
	}
}

// A destination that refuses new connections while the old ones keep working
// must not cost any requests: nothing is routed to a connection that failed to
// connect, and the pool does not keep redialing.
func TestScaleUpRefusedConnectionsNeverReachRequests(t *testing.T) {
	srv := startLoopbackServer(t)
	d := &gatedDialer{}
	c := newGatedClient(t, srv.addr, d, scaleUpOptions()...)
	require.NoError(t, c.call())
	c.waitReady(t, 1)
	first := c.pool().LoadConns()[0]
	p := peerOf(c)

	d.refuse.Store(true)
	before := d.dials.Load()
	defer addStreams(first, pumpedStreams)()
	stop := make(chan struct{})
	wait := loadGRPC(c, 8, stop)
	for range 200 {
		p.tryScaleUp(first)
	}
	require.Eventually(t, func() bool { return d.dials.Load() > before }, 5*time.Second, time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	close(stop)
	failed := wait()

	assert.Len(t, c.pool().LoadConns(), 1, "a refused connection is never added to the pool")
	assert.LessOrEqual(t, d.dials.Load()-before, int64(pumpedDials), "one round of dials, then the backoff")
	assert.Zero(t, failed, "every call is served by the connection that works")
}

// Stopping the transport while connections the scaler dialed are still
// connecting must not wait for them to finish connecting.
func TestScaleUpStopsPromptlyWhileConnecting(t *testing.T) {
	h := startHeldScaleUp(t)

	done := make(chan struct{})
	go func() {
		h.c.close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stopping the transport waited for connections that were still connecting")
	}
}
