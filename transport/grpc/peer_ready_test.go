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

func newTestGRPCClient(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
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

// gatedDialer connects to its address like the benchmark dialer, but while it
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

func newGatedClient(t *testing.T, addr string, d *gatedDialer, topts ...TransportOption) *benchClient {
	t.Helper()
	tr := NewTransport(topts...)
	out := tr.NewOutbound(peer.NewSingle(hostport.Identify(addr), tr.NewDialer(ContextDialer(d.dial))))
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())
	c := &benchClient{tr: tr, out: out}
	t.Cleanup(c.close)
	return c
}

// peerOf returns the client's only peer.
func peerOf(c *benchClient) *grpcPeer {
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
func loadGRPC(c *benchClient, callers int, stop <-chan struct{}) (wait func() int64) {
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
	c       *benchClient
	d       *gatedDialer
	root    *metrics.Root
	release func()
}

// startHeldScaleUp holds every connection dialed from here on, pushes the
// pool's connection over the scale-up threshold, and returns once the seven
// dials that asks for have started and joined the pool. None of them can
// finish before the test calls release.
func startHeldScaleUp(t *testing.T) *heldScaleUp {
	t.Helper()
	root := metrics.New()
	srv := startBenchServer(t)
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
	require.Eventually(t, func() bool { return len(c.pool().LoadConns()) == 1+pumpedDials }, 5*time.Second, time.Millisecond,
		"and the pool must have published every one of them")
	return h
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

// One scale-up starts every connection the load calls for, so that a load far
// over what the pool can carry is answered in about one connect time, not one
// per connection wanted. Every handshake here is held, so none of them can have
// connected by the time all seven have started.
func TestScaleUpStartsConnectionsInParallel(t *testing.T) {
	h := startHeldScaleUp(t)

	assert.Len(t, h.c.pool().LoadConns(), 1+pumpedDials, "every connection the load calls for has been started")
	assert.Equal(t, 1, poolConnsReady(h.c.pool()), "and none of them is connected yet")

	h.release()
	require.Eventually(t, func() bool { return poolConnsReady(h.c.pool()) == 1+pumpedDials }, 10*time.Second, time.Millisecond)
	gauges, counters := waitForPoolMetrics(t, h.root, func(gauges, counters map[string]int64) bool {
		return gauges["conn_pool_active_connections"] == 1+pumpedDials && counters["conn_pool_scale_up_total"] == pumpedDials
	})
	assert.EqualValues(t, 1+pumpedDials, gauges["conn_pool_active_connections"])
	assert.EqualValues(t, pumpedDials, counters["conn_pool_scale_up_total"], "each connection opened is a scale-up")
}

// The connections a scale-up adds are in the pool while they connect, but
// requests go to the connection that is ready.
func TestRequestsAvoidConnectionsThatAreStillConnecting(t *testing.T) {
	h := startHeldScaleUp(t)
	first := h.c.pool().LoadConns()[0]

	require.Len(t, h.c.pool().LoadConns(), 1+pumpedDials)
	require.Equal(t, 1, poolConnsReady(h.c.pool()))
	for range 20 {
		require.NoError(t, h.c.call(), "requests keep being served by the connection that works")
	}
	assert.Same(t, first, h.c.pool().PickConn(), "the connections that are still connecting are not picked")

	h.release()
	require.Eventually(t, func() bool { return poolConnsReady(h.c.pool()) == 1+pumpedDials }, 10*time.Second, time.Millisecond)
	for range 20 {
		require.NoError(t, h.c.call())
	}
}

// The same under a real load: while the new connections connect, every request
// is served, by the connection that is ready.
func TestScaleUpUnderLoadServesRequestsWhileConnecting(t *testing.T) {
	srv := startBenchServer(t)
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
	require.Eventually(t, func() bool { return len(c.pool().LoadConns()) > 1 }, 5*time.Second, time.Millisecond,
		"the pool has started the connections the load calls for")
	assert.Equal(t, 1, poolConnsReady(c.pool()), "none of which is connected while every handshake is held")

	release()
	require.Eventually(t, func() bool { return poolConnsReady(c.pool()) >= 2 }, 10*time.Second, time.Millisecond)
	close(stop)

	assert.Zero(t, wait(), "no call failed")
}

// Triggers that arrive while the connections a scale-up started are still
// connecting must not start connections for the same load again.
func TestScaleUpDoesNotDialAgainWhileConnecting(t *testing.T) {
	srv := startBenchServer(t)
	d := &gatedDialer{}
	c := newGatedClient(t, srv.addr, d, scaleUpOptions(MaxConnections(40))...)
	require.NoError(t, c.call())
	c.waitReady(t, 1)
	first := c.pool().LoadConns()[0]
	p := peerOf(c)
	release := d.hold()
	defer release()
	defer addStreams(first, pumpedStreams)()
	before := d.dials.Load()

	// 40 requests need ten connections at 4 streams each, and the pool has one.
	const wantDials = pumpedStreams/4 - 1
	deadline := time.Now().Add(5 * time.Second)
	for d.dials.Load()-before < wantDials && time.Now().Before(deadline) {
		p.tryScaleUp(first)
		time.Sleep(time.Millisecond)
	}
	require.EqualValues(t, wantDials, d.dials.Load()-before, "the load calls for nine more connections")

	for range 200 {
		p.tryScaleUp(first)
	}
	time.Sleep(100 * time.Millisecond)

	assert.EqualValues(t, wantDials, d.dials.Load()-before, "the connections that are on their way are the capacity the load calls for")
	require.Eventually(t, func() bool { return len(c.pool().LoadConns()) == 1+wantDials }, 5*time.Second, time.Millisecond,
		"every connection that was dialed is in the pool")
	assert.Len(t, c.pool().LoadConns(), 1+wantDials)
}

// A destination that refuses new connections while the old ones keep working
// must not cost any requests: nothing is routed to a connection that is not
// connected, and the pool does not keep dialing more.
func TestScaleUpRefusedConnectionsNeverReachRequests(t *testing.T) {
	srv := startBenchServer(t)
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

	assert.Equal(t, 1, poolConnsReady(c.pool()), "a refused connection never becomes ready")
	assert.LessOrEqual(t, d.dials.Load()-before, int64(pumpedDials), "one attempt for each connection the pool has room for")
	assert.Zero(t, failed, "every call is served by the connection that works")
}

// A connection that is still connecting when the load has gone is given up,
// and is closed and removed from the pool, one at a time, down to the
// connection that works.
func TestScaleDownDropsConnectionsThatAreStillConnecting(t *testing.T) {
	srv := startBenchServer(t)
	d := &gatedDialer{}
	c := newGatedClient(t, srv.addr, d, scaleUpOptions()...)
	require.NoError(t, c.call())
	c.waitReady(t, 1)
	p := peerOf(c)
	release := d.hold()
	defer release()
	var connecting []*connpool.Wrapper[*grpc.ClientConn]
	for range 2 {
		w, err := p.pool.AddConn()
		require.NoError(t, err)
		connecting = append(connecting, w)
	}
	require.Len(t, c.pool().LoadConns(), 3)
	require.Equal(t, 1, poolConnsReady(c.pool()))

	p.pool.MaybeScaleDown()
	require.Eventually(t, func() bool { return len(c.pool().LoadConns()) == 2 }, 5*time.Second, time.Millisecond)
	p.pool.MaybeScaleDown()
	require.Eventually(t, func() bool { return len(c.pool().LoadConns()) == 1 }, 5*time.Second, time.Millisecond)

	for _, w := range connecting {
		assert.Equal(t, connectivity.Shutdown, w.Conn.GetState(), "a connection that was given up is closed")
	}
	p.pool.MaybeScaleDown()
	assert.Len(t, c.pool().LoadConns(), 1, "the connection that works is kept")
	require.NoError(t, c.call())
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
