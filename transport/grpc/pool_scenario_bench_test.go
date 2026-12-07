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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/peer"
	"go.uber.org/yarpc/peer/hostport"
	"go.uber.org/yarpc/transport/internal/connpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

// The benchmarks in this file drive the real Outbound against a loopback gRPC
// server, so they cover the pool together with grpc-go. They use only the
// transport's public API and the dial hook, so the same file can be run
// against any revision to compare them. Each scenario builds a new client per
// iteration, because what is measured is how a pool behaves from a given
// starting point.
//
//   - BenchmarkPoolSteadyState: the cost of a call on a warm pool.
//   - BenchmarkPoolColdStart: calls on a pool whose connection is still
//     connecting, because the server takes a while to answer its handshake.
//   - BenchmarkPoolRamp: how fast the pool grows under a steady load that
//     needs several connections, while new connections are slow to become
//     usable.
//   - BenchmarkPoolSpike: a warm pool of one connection hit by a load that
//     needs several, while new connections are slow to become usable.
//   - BenchmarkPoolSpikeRefusedDials: the same spike while every new
//     connection is refused.
//   - BenchmarkPoolBrokenConnection: one of several connections breaks and
//     cannot reconnect.
//   - BenchmarkPoolSlowHandshake: BenchmarkPoolRamp with new connections that
//     take seconds to become usable.
//   - BenchmarkPoolHungConnections: a pool at its connection limit whose new
//     connections hang, and then the destination recovers.
//
// Only BenchmarkPoolSteadyState runs by default. The scenarios take wall-clock
// time per iteration, so they run when POOL_SCENARIOS is set, to keep the
// default benchmark run (which CI repeats for every changed package) short.
//
// Custom metrics, where a scenario reports them:
//
//	burst-ms     time for a burst of calls to finish
//	spike-ms     time for a spike to finish
//	ramp-ms      time for the pool to have rampWant ready connections
//	recover-ms   time for a pool at its connection limit to have all of them
//	             ready, once the destination answers new connections again
//	conns        connections in the pool at the end
//	extra-dials  connections dialed beyond the pool's first
//	dials        connections dialed in total
//	err/op       fraction of calls that failed
//
// Run with, for example:
//
//	POOL_SCENARIOS=1 go test ./transport/grpc -run '^$' -bench 'BenchmarkPool' -benchmem -count 6

var benchPayload = []byte("0123456789abcdef0123456789abcdef")

const (
	// benchServerMaxStreams is the stream limit the benchmark server
	// advertises. It matches the default MaxConcurrentStreams the client pool
	// assumes, so one connection really does carry about that much.
	benchServerMaxStreams = 100
	benchCallTimeout      = 10 * time.Second
)

// benchServer is a gRPC server that answers every call with a short payload
// after a delay the benchmark can change while it runs.
type benchServer struct {
	addr  string
	delay atomic.Int64 // nanoseconds
}

func startBenchServer(tb testing.TB) *benchServer {
	tb.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)

	s := &benchServer{addr: listener.Addr().String()}
	server := grpc.NewServer(
		grpc.ForceServerCodecV2(customCodec{}),
		grpc.MaxConcurrentStreams(benchServerMaxStreams),
		grpc.UnknownServiceHandler(s.handle),
	)
	go func() { _ = server.Serve(listener) }()
	tb.Cleanup(server.Stop)
	return s
}

func (s *benchServer) handle(_ any, stream grpc.ServerStream) error {
	var in []byte
	if err := stream.RecvMsg(&in); err != nil {
		return err
	}
	if d := time.Duration(s.delay.Load()); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	return stream.SendMsg(benchPayload)
}

// benchDialer is a ContextDialer whose behavior the benchmark can change while
// it runs.
type benchDialer struct {
	// handshake is how long a new connection stays silent after it is
	// dialed, as when the server is slow to answer the handshake.
	handshake atomic.Int64 // nanoseconds
	// refuse makes every dial fail.
	refuse atomic.Bool
	dials  atomic.Int64

	mu    sync.Mutex
	conns []net.Conn
}

func (d *benchDialer) dial(ctx context.Context, addr string) (net.Conn, error) {
	d.dials.Add(1)
	if d.refuse.Load() {
		return nil, errors.New("bench: connection refused")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	if h := time.Duration(d.handshake.Load()); h > 0 {
		return newSilentConn(c, time.Now().Add(h)), nil
	}
	return c, nil
}

// kill closes the i-th connection the dialer made, as a network failure would.
func (d *benchDialer) kill(i int) {
	d.mu.Lock()
	c := d.conns[i]
	d.mu.Unlock()
	_ = c.Close()
}

// silentConn delivers nothing to the reader until the time it is told to wait
// for, so the server's side of the handshake arrives late. Writes are not
// delayed. Closing it ends the wait.
type silentConn struct {
	net.Conn
	until time.Time

	once      sync.Once
	closeOnce sync.Once
	closed    chan struct{}
}

func newSilentConn(c net.Conn, until time.Time) *silentConn {
	return &silentConn{Conn: c, until: until, closed: make(chan struct{})}
}

func (c *silentConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		t := time.NewTimer(time.Until(c.until))
		defer t.Stop()
		select {
		case <-t.C:
		case <-c.closed:
		}
	})
	return c.Conn.Read(p)
}

func (c *silentConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// benchClient is a started Outbound with a single peer.
type benchClient struct {
	tr  *Transport
	out *Outbound
}

func newBenchClient(tb testing.TB, addr string, dial *benchDialer, topts ...TransportOption) *benchClient {
	tb.Helper()
	tr := NewTransport(topts...)
	var dopts []DialOption
	if dial != nil {
		dopts = append(dopts, ContextDialer(dial.dial))
	}
	out := tr.NewOutbound(peer.NewSingle(hostport.Identify(addr), tr.NewDialer(dopts...)))
	require.NoError(tb, tr.Start())
	require.NoError(tb, out.Start())
	return &benchClient{tr: tr, out: out}
}

func (c *benchClient) close() {
	_ = c.out.Stop()
	_ = c.tr.Stop()
}

func (c *benchClient) call() error {
	ctx, cancel := context.WithTimeout(context.Background(), benchCallTimeout)
	defer cancel()
	res, err := c.out.Call(ctx, &transport.Request{
		Caller:    "bench",
		Service:   "bench",
		Encoding:  raw.Encoding,
		Procedure: "echo",
		Body:      bytes.NewReader(benchPayload),
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return err
}

// pool returns the client's connection pool.
func (c *benchClient) pool() *connpool.Pool[*grpc.ClientConn] {
	c.tr.lock.Lock()
	defer c.tr.lock.Unlock()
	for _, p := range c.tr.peers {
		return p.pool
	}
	return nil
}

// readyConns returns how many of the pool's connections are ready.
func (c *benchClient) readyConns() int {
	ready := 0
	for _, w := range c.pool().LoadConns() {
		if w.Conn.GetState() == connectivity.Ready {
			ready++
		}
	}
	return ready
}

// waitReady blocks until n of the pool's connections are ready.
func (c *benchClient) waitReady(tb testing.TB, n int) {
	tb.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c.readyConns() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	tb.Fatalf("pool did not get %d ready connections", n)
}

// waitReadyBelow blocks until fewer than n of the pool's connections are ready.
func (c *benchClient) waitReadyBelow(tb testing.TB, n int) {
	tb.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c.readyConns() < n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	tb.Fatalf("the pool still has %d ready connections", n)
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

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1e3 }

// requireScenarios skips b unless the slow scenario benchmarks were asked for.
func requireScenarios(b *testing.B) {
	b.Helper()
	if os.Getenv("POOL_SCENARIOS") == "" {
		b.Skip("set POOL_SCENARIOS=1 to run the pool scenario benchmarks")
	}
}

func BenchmarkPoolSteadyState(b *testing.B) {
	for _, callers := range []int{1, 32, 256} {
		b.Run(fmt.Sprintf("callers=%d", callers), func(b *testing.B) {
			srv := startBenchServer(b)
			c := newBenchClient(b, srv.addr, nil)
			b.Cleanup(c.close)
			require.NoError(b, c.call())

			b.ReportAllocs()
			b.ResetTimer()
			failed := runCallers(callers, b.N, c.call)
			b.StopTimer()

			b.ReportMetric(float64(failed)/float64(b.N), "err/op")
			b.ReportMetric(float64(len(c.pool().LoadConns())), "conns")
		})
	}
}

func BenchmarkPoolColdStart(b *testing.B) {
	requireScenarios(b)
	for _, handshake := range []time.Duration{0, 20 * time.Millisecond} {
		for _, burst := range []int{1, 64} {
			b.Run(fmt.Sprintf("handshake=%s/burst=%d", handshake, burst), func(b *testing.B) {
				srv := startBenchServer(b)
				var elapsed time.Duration
				var failed int64
				for range b.N {
					d := &benchDialer{}
					d.handshake.Store(int64(handshake))
					c := newBenchClient(b, srv.addr, d)

					start := time.Now()
					failed += runCallers(burst, burst, c.call)
					elapsed += time.Since(start)
					c.close()
				}
				b.ReportMetric(ms(elapsed)/float64(b.N), "burst-ms")
				b.ReportMetric(float64(failed)/float64(b.N*burst), "err/op")
			})
		}
	}
}

const (
	rampCallers = 600
	rampHold    = 5 * time.Millisecond
	// rampWant is the number of ready connections at which rampCallers calls
	// fit under the scale-up threshold (600/9 < 70).
	rampWant = 9
	rampCap  = 5 * time.Second
)

// BenchmarkPoolRamp starts from one warm connection and applies a steady load
// of rampCallers callers, each making one call after another with the server
// holding each for rampHold. It reports how long the pool takes to have
// rampWant ready connections, which is where that load no longer pushes the
// least-loaded connection over the scale-up threshold, for several handshake
// times of the new connections.
//
//	ramp-ms  time from the start of the load until rampWant connections are
//	         ready (capped at rampCap, in which case the pool never got there)
//	dials    connections dialed in total, to tell a fast ramp from one that
//	         dials far more than the load needs
func BenchmarkPoolRamp(b *testing.B) {
	requireScenarios(b)
	for _, handshake := range []time.Duration{0, 20 * time.Millisecond} {
		b.Run("handshake="+handshake.String(), func(b *testing.B) {
			srv := startBenchServer(b)
			var ramp time.Duration
			var dials int64
			for range b.N {
				d := &benchDialer{}
				c := newBenchClient(b, srv.addr, d)
				require.NoError(b, c.call())
				c.waitReady(b, 1)
				srv.delay.Store(int64(rampHold))
				d.handshake.Store(int64(handshake))
				dialsBefore := d.dials.Load()

				ctx, cancel := context.WithCancel(context.Background())
				var wg sync.WaitGroup
				start := time.Now()
				for range rampCallers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for ctx.Err() == nil {
							_ = c.call()
						}
					}()
				}
				for c.readyConns() < rampWant && time.Since(start) < rampCap {
					time.Sleep(time.Millisecond)
				}
				ramp += time.Since(start)
				dials += d.dials.Load() - dialsBefore
				cancel()
				wg.Wait()
				srv.delay.Store(0)
				c.close()
			}
			b.ReportMetric(ms(ramp)/float64(b.N), "ramp-ms")
			b.ReportMetric(float64(dials)/float64(b.N), "dials")
		})
	}
}

// spikeScenario is a warm pool of one connection that is then hit by a load
// of spikeCallers concurrent calls, each held by the server for spikeHold, for
// spikeRounds calls per caller. Connections dialed after the warm-up are made
// by dial as configured by setup, which runs after the pool is warm.
const (
	spikeCallers = 400
	spikeRounds  = 5
	spikeHold    = 20 * time.Millisecond
)

func benchSpike(b *testing.B, setup func(d *benchDialer)) {
	srv := startBenchServer(b)
	var elapsed time.Duration
	var failed, conns, dials int64
	for range b.N {
		d := &benchDialer{}
		c := newBenchClient(b, srv.addr, d)
		require.NoError(b, c.call())
		c.waitReady(b, 1)
		dialsBefore := d.dials.Load()
		srv.delay.Store(int64(spikeHold))
		setup(d)

		start := time.Now()
		failed += runCallers(spikeCallers, spikeCallers*spikeRounds, c.call)
		elapsed += time.Since(start)

		conns += int64(len(c.pool().LoadConns()))
		dials += d.dials.Load() - dialsBefore
		srv.delay.Store(0)
		c.close()
	}
	n := float64(b.N)
	b.ReportMetric(ms(elapsed)/n, "spike-ms")
	b.ReportMetric(float64(conns)/n, "conns")
	b.ReportMetric(float64(dials)/n, "extra-dials")
	b.ReportMetric(float64(failed)/(n*spikeCallers*spikeRounds), "err/op")
}

func BenchmarkPoolSpike(b *testing.B) {
	requireScenarios(b)
	for _, handshake := range []time.Duration{0, 20 * time.Millisecond} {
		b.Run("handshake="+handshake.String(), func(b *testing.B) {
			benchSpike(b, func(d *benchDialer) { d.handshake.Store(int64(handshake)) })
		})
	}
}

func BenchmarkPoolSpikeRefusedDials(b *testing.B) {
	requireScenarios(b)
	benchSpike(b, func(d *benchDialer) { d.refuse.Store(true) })
}

// BenchmarkPoolBrokenConnection closes the socket of one of three connections
// and refuses every reconnect, then makes calls at a modest concurrency.
// grpc-go dials a connection's socket in the background, so which of the pool's
// connections loses its socket is not known up front: the benchmark waits until
// fewer than three are ready, whichever one it was.
func BenchmarkPoolBrokenConnection(b *testing.B) {
	requireScenarios(b)
	const (
		callers = 8
		calls   = 200
	)
	srv := startBenchServer(b)
	var failed int64
	for range b.N {
		d := &benchDialer{}
		c := newBenchClient(b, srv.addr, d, MinConnections(3))
		c.waitReady(b, 3)
		d.refuse.Store(true)
		d.kill(0)
		c.waitReadyBelow(b, 3)

		failed += runCallers(callers, calls, c.call)
		c.close()
	}
	b.ReportMetric(float64(failed)/float64(b.N*calls), "err/op")
}

// slowScenarioCap is how long the scenarios below wait for the pool before they
// give up and report the cap.
const slowScenarioCap = 40 * time.Second

// loadCallers runs callers goroutines that call one after another until stop
// is called, and counts the calls and the failures.
func loadCallers(c *benchClient, callers int) (stop func(), calls, failed *atomic.Int64) {
	ctx, cancel := context.WithCancel(context.Background())
	calls, failed = new(atomic.Int64), new(atomic.Int64)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				calls.Add(1)
				if c.call() != nil {
					failed.Add(1)
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}
	return func() { cancel(); wg.Wait() }, calls, failed
}

// BenchmarkPoolSlowHandshake is BenchmarkPoolRamp for connections that take
// seconds, not milliseconds, to become usable, as when a server is overloaded.
// It reports how long the pool takes to have rampWant ready connections (capped
// at slowScenarioCap, in which case it never got there), and how many
// connections it dialed to get them.
func BenchmarkPoolSlowHandshake(b *testing.B) {
	requireScenarios(b)
	for _, handshake := range []time.Duration{3 * time.Second, 8 * time.Second} {
		b.Run("handshake="+handshake.String(), func(b *testing.B) {
			srv := startBenchServer(b)
			var ramp time.Duration
			var dials, conns, calls, failed int64
			for range b.N {
				d := &benchDialer{}
				c := newBenchClient(b, srv.addr, d)
				require.NoError(b, c.call())
				c.waitReady(b, 1)
				srv.delay.Store(int64(rampHold))
				d.handshake.Store(int64(handshake))
				dialsBefore := d.dials.Load()

				start := time.Now()
				stop, nCalls, nFailed := loadCallers(c, rampCallers)
				for c.readyConns() < rampWant && time.Since(start) < slowScenarioCap {
					time.Sleep(10 * time.Millisecond)
				}
				ramp += time.Since(start)
				dials += d.dials.Load() - dialsBefore
				conns += int64(len(c.pool().LoadConns()))
				calls += nCalls.Load()
				failed += nFailed.Load()
				stop()
				srv.delay.Store(0)
				c.close()
			}
			n := float64(b.N)
			b.ReportMetric(ms(ramp)/n, "ramp-ms")
			b.ReportMetric(float64(dials)/n, "dials")
			b.ReportMetric(float64(conns)/n, "conns")
			b.ReportMetric(float64(failed)/float64(max(calls, 1)), "err/op")
		})
	}
}

// BenchmarkPoolHungConnections limits the pool to four connections. Under a load
// that needs all four, the three connections dialed for it hang for a minute;
// after three seconds the destination answers new connections again.
// recover-ms is how long after that the pool has four ready connections (capped
// at slowScenarioCap).
func BenchmarkPoolHungConnections(b *testing.B) {
	requireScenarios(b)
	srv := startBenchServer(b)
	var recovered time.Duration
	var dials, conns int64
	for range b.N {
		d := &benchDialer{}
		c := newBenchClient(b, srv.addr, d, MaxConnections(4))
		require.NoError(b, c.call())
		c.waitReady(b, 1)
		srv.delay.Store(int64(20 * time.Millisecond))
		d.handshake.Store(int64(time.Minute))
		dialsBefore := d.dials.Load()

		start := time.Now()
		stop, _, _ := loadCallers(c, 300)
		time.Sleep(3 * time.Second)
		d.handshake.Store(0)
		lifted := time.Now()
		for c.readyConns() < 4 && time.Since(start) < slowScenarioCap {
			time.Sleep(10 * time.Millisecond)
		}
		recovered += time.Since(lifted)
		dials += d.dials.Load() - dialsBefore
		conns += int64(len(c.pool().LoadConns()))
		stop()
		srv.delay.Store(0)
		c.close()
	}
	n := float64(b.N)
	b.ReportMetric(ms(recovered)/n, "recover-ms")
	b.ReportMetric(float64(dials)/n, "dials")
	b.ReportMetric(float64(conns)/n, "conns")
}
