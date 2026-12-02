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

package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/transport/internal/connpool"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

// The benchmarks in this file drive the real HTTP/2 Outbound against loopback
// servers, so they cover the peer's pool together with golang.org/x/net/http2.
// They use only the transport's public API and its dial hook, so the same file
// can be run against any revision to compare them. Each scenario builds a new
// client per iteration, because what is measured is how a pool behaves from a
// given starting point. The servers are plain h2c servers, except where a
// scenario needs a server that misbehaves in a scripted way.
//
//   - BenchmarkH2PoolSteadyState: the cost of a call on a warm pool.
//   - BenchmarkH2PoolColdStart: a burst of calls on a peer that has no
//     connection yet, while connecting is slow or the server is slow to answer
//     its handshake.
//   - BenchmarkH2PoolColdStartDeadline: the same burst when the calls have a
//     deadline shorter than the connect time: do they return at their
//     deadline?
//   - BenchmarkH2PoolRamp: how fast the pool grows under a steady load that
//     needs several connections, while connecting is slow.
//   - BenchmarkH2PoolSpike: a warm pool of one connection hit by a load that
//     needs several, while new connections are slow to become usable.
//   - BenchmarkH2PoolSpikeRefusedDials: the same spike while every new dial is
//     refused.
//   - BenchmarkH2PoolHungListener: the same spike while new connections reach
//     a server that accepts them and never answers.
//   - BenchmarkH2PoolServerStreamLimit: a burst larger than the stream limit
//     the server advertises on its one connection.
//   - BenchmarkH2PoolGracefulGoAway: the server sends a graceful GOAWAY while
//     requests are in flight.
//   - BenchmarkH2PoolHalfOpen: the only connection stops answering without
//     closing.
//
// Only BenchmarkH2PoolSteadyState runs by default. The scenarios take
// wall-clock time per iteration, so they run when POOL_SCENARIOS is set, to
// keep the default benchmark run (which CI repeats for every changed package)
// short.
//
// The servers advertise a stream limit far above what the benchmarks use, so
// that golang.org/x/net/http2 never refuses a request itself, and instead
// serve at most h2BenchConnCapacity requests at a time per connection while
// the benchmark holds requests (the rest wait). That is what makes more
// connections mean more capacity, as with gRPC. BenchmarkH2PoolServerStreamLimit
// is the exception: it uses a server with the default advertised limit.
//
// Custom metrics, where a scenario reports them:
//
//	burst-ms         time for a burst of calls to finish
//	overshoot-ms     how long after its deadline the slowest call returned
//	spike-ms         time for a spike to finish
//	ramp-ms          time for the pool to reach rampWant connections
//	conns            connections in the pool at the end
//	extra-dials      dials made beyond the pool's first
//	dials            dials made in total
//	err/op           fraction of calls that failed
//	inflight-failed  requests in flight at the GOAWAY that failed
//	recover-ms       time until calls succeed again (capped at the window)
//
// Run with, for example:
//
//	POOL_SCENARIOS=1 go test ./transport/http -run '^$' -bench 'BenchmarkH2Pool' -benchmem -count 6

const (
	h2BenchCallTimeout = 10 * time.Second
	// h2BenchConnCapacity is how many requests a benchmark server serves at
	// once per connection while holding requests. It matches the stream
	// limit the pool assumes by default.
	h2BenchConnCapacity = 100
	// h2BenchMaxStreams is the stream limit the benchmark servers advertise.
	h2BenchMaxStreams = 1000
	spikeCallers      = 400
	spikeRounds       = 5
	spikeHold         = 20 * time.Millisecond
)

// requireScenarios skips b unless the slow scenario benchmarks were asked for.
func requireScenarios(b *testing.B) {
	b.Helper()
	if os.Getenv("POOL_SCENARIOS") == "" {
		b.Skip("set POOL_SCENARIOS=1 to run the pool scenario benchmarks")
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1e3 }

// h2BenchServer is an h2c server that answers 200 after a delay the benchmark
// can change while it runs. While the delay is set it serves at most capacity
// requests at a time per connection, if capacity is positive, so the
// connection count decides how much load it absorbs.
type h2BenchServer struct {
	*httptest.Server
	capacity int
	delay    atomic.Int64 // nanoseconds
	slots    sync.Map     // remote address -> chan struct{}
}

// startH2BenchServer starts a server that advertises h2BenchMaxStreams streams
// per connection and serves h2BenchConnCapacity requests at a time on each.
func startH2BenchServer(tb testing.TB) *h2BenchServer {
	tb.Helper()
	return startH2BenchServerWith(tb, h2BenchMaxStreams, h2BenchConnCapacity)
}

// startH2BenchServerWith starts a server that advertises maxStreams concurrent
// streams per connection (0 leaves the library default) and serves capacity
// requests at a time on each connection (0 serves all that arrive).
func startH2BenchServerWith(tb testing.TB, maxStreams uint32, capacity int) *h2BenchServer {
	tb.Helper()
	s := &h2BenchServer{capacity: capacity}
	s.Server = httptest.NewUnstartedServer(h2c.NewHandler(
		http.HandlerFunc(s.handle),
		&http2.Server{MaxConcurrentStreams: maxStreams, IdleTimeout: defaultIdleConnTimeout},
	))
	s.Server.Start()
	tb.Cleanup(s.Server.Close)
	return s
}

func (s *h2BenchServer) handle(w http.ResponseWriter, r *http.Request) {
	if d := time.Duration(s.delay.Load()); d > 0 {
		if s.capacity > 0 {
			slots := s.connSlots(r.RemoteAddr)
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-r.Context().Done():
				return
			}
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *h2BenchServer) connSlots(remote string) chan struct{} {
	if v, ok := s.slots.Load(remote); ok {
		return v.(chan struct{})
	}
	v, _ := s.slots.LoadOrStore(remote, make(chan struct{}, s.capacity))
	return v.(chan struct{})
}

func (s *h2BenchServer) addr() string { return strings.TrimPrefix(s.URL, "http://") }

// h2BenchDialer is the transport's DialContext, with behavior the benchmark
// can change while it runs.
type h2BenchDialer struct {
	// connect is how long every dial takes before the connection is made, as
	// when the network is slow to connect.
	connect atomic.Int64 // nanoseconds
	// handshake is how long a new connection stays silent once it is made, as
	// when the server is slow to answer the handshake.
	handshake atomic.Int64 // nanoseconds
	// refuse makes every dial fail.
	refuse atomic.Bool
	dials  atomic.Int64
	// route, if set, picks the address the n-th dial (counting from 1)
	// connects to, instead of the address it was asked for.
	route func(n int64, addr string) string
}

func (d *h2BenchDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	n := d.dials.Add(1)
	if c := time.Duration(d.connect.Load()); c > 0 {
		select {
		case <-time.After(c):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if d.refuse.Load() {
		return nil, errors.New("bench: connection refused")
	}
	if d.route != nil {
		addr = d.route(n, addr)
	}
	c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if h := time.Duration(d.handshake.Load()); h > 0 {
		return newSilentConn(c, time.Now().Add(h)), nil
	}
	return c, nil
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

// h2BenchClient is a started HTTP/2 Outbound with a single peer.
type h2BenchClient struct {
	tr  *Transport
	out *Outbound
}

func newH2BenchClient(tb testing.TB, addr string, d *h2BenchDialer, topts ...TransportOption) *h2BenchClient {
	tb.Helper()
	if d != nil {
		topts = append(topts, DialContext(d.dial))
	}
	tr := NewTransport(topts...)
	out := tr.NewSingleOutbound("http://"+addr, UseHTTP2())
	require.NoError(tb, tr.Start())
	require.NoError(tb, out.Start())
	return &h2BenchClient{tr: tr, out: out}
}

func (c *h2BenchClient) close() {
	_ = c.out.Stop()
	_ = c.tr.Stop()
}

func (c *h2BenchClient) callWithTimeout(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := c.out.Call(ctx, &transport.Request{
		Caller:    "bench",
		Service:   "bench",
		Encoding:  raw.Encoding,
		Procedure: "echo",
		Body:      bytes.NewReader([]byte("0123456789abcdef")),
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return err
}

func (c *h2BenchClient) call() error { return c.callWithTimeout(h2BenchCallTimeout) }

// conns returns the pool's connections, or nil before the first request.
func (c *h2BenchClient) conns() []*connpool.Wrapper[*http2.ClientConn] {
	c.tr.lock.Lock()
	defer c.tr.lock.Unlock()
	for _, p := range c.tr.peers {
		if pool := p.loadH2Pool(); pool != nil {
			return pool.LoadConns()
		}
	}
	return nil
}

// runCallers makes count calls with callers goroutines at a time, and returns
// how many failed and how long the slowest call took.
func runCallers(callers, count int, call func() error) (failed int64, slowest time.Duration) {
	var next, errs, worst atomic.Int64
	var wg sync.WaitGroup
	for range min(callers, count) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(count) {
				start := time.Now()
				if call() != nil {
					errs.Add(1)
				}
				for d := int64(time.Since(start)); ; {
					w := worst.Load()
					if d <= w || worst.CompareAndSwap(w, d) {
						break
					}
				}
			}
		}()
	}
	wg.Wait()
	return errs.Load(), time.Duration(worst.Load())
}

func BenchmarkH2PoolSteadyState(b *testing.B) {
	for _, callers := range []int{1, 32, 256} {
		b.Run(fmt.Sprintf("callers=%d", callers), func(b *testing.B) {
			srv := startH2BenchServer(b)
			c := newH2BenchClient(b, srv.addr(), nil)
			b.Cleanup(c.close)
			require.NoError(b, c.call())

			b.ReportAllocs()
			b.ResetTimer()
			failed, _ := runCallers(callers, b.N, c.call)
			b.StopTimer()

			b.ReportMetric(float64(failed)/float64(b.N), "err/op")
			b.ReportMetric(float64(len(c.conns())), "conns")
		})
	}
}

func BenchmarkH2PoolColdStart(b *testing.B) {
	requireScenarios(b)
	const burst = 64
	cases := []struct {
		name      string
		connect   time.Duration
		handshake time.Duration
	}{
		{"instant", 0, 0},
		{"connect=20ms", 20 * time.Millisecond, 0},
		{"handshake=20ms", 0, 20 * time.Millisecond},
	}
	for _, tc := range cases {
		b.Run(fmt.Sprintf("%s/burst=%d", tc.name, burst), func(b *testing.B) {
			srv := startH2BenchServer(b)
			var elapsed time.Duration
			var failed int64
			for range b.N {
				d := &h2BenchDialer{}
				d.connect.Store(int64(tc.connect))
				d.handshake.Store(int64(tc.handshake))
				c := newH2BenchClient(b, srv.addr(), d)

				start := time.Now()
				f, _ := runCallers(burst, burst, c.call)
				failed += f
				elapsed += time.Since(start)
				c.close()
			}
			b.ReportMetric(ms(elapsed)/float64(b.N), "burst-ms")
			b.ReportMetric(float64(failed)/float64(b.N*burst), "err/op")
		})
	}
}

// BenchmarkH2PoolColdStartDeadline sends a burst of calls with a 30ms deadline
// to a peer whose first connect takes 100ms. Every call is bound to fail, so
// what is measured is when: a call should come back at its deadline, not wait
// for a connect it has no time for.
func BenchmarkH2PoolColdStartDeadline(b *testing.B) {
	requireScenarios(b)
	const (
		burst    = 64
		connect  = 100 * time.Millisecond
		deadline = 30 * time.Millisecond
	)
	srv := startH2BenchServer(b)
	var overshoot time.Duration
	var failed int64
	for range b.N {
		d := &h2BenchDialer{}
		d.connect.Store(int64(connect))
		c := newH2BenchClient(b, srv.addr(), d)

		f, slowest := runCallers(burst, burst, func() error { return c.callWithTimeout(deadline) })
		failed += f
		overshoot += max(slowest-deadline, 0)
		c.close()
	}
	b.ReportMetric(ms(overshoot)/float64(b.N), "overshoot-ms")
	b.ReportMetric(float64(failed)/float64(b.N*burst), "err/op")
}

const (
	rampCallers = 600
	rampHold    = 5 * time.Millisecond
	// rampWant is the connection count at which rampCallers requests fit
	// under the scale-up threshold (600/9 < 70).
	rampWant = 9
	rampCap  = 5 * time.Second
)

// BenchmarkH2PoolRamp starts from one warm connection and applies a steady
// load of rampCallers callers, each making one request after another with the
// server holding each for rampHold. It reports how long the pool takes to
// reach rampWant connections, which is where that load no longer pushes the
// least-loaded connection over the scale-up threshold, for several connect
// times.
//
//   - ramp-ms: time from the start of the load until the pool has rampWant
//     connections (capped at rampCap, in which case the pool never got there).
//   - dials: how many connections were dialed in total, to tell a fast ramp
//     from one that dials far more than the load needs.
func BenchmarkH2PoolRamp(b *testing.B) {
	requireScenarios(b)
	for _, connect := range []time.Duration{0, 20 * time.Millisecond} {
		b.Run("connect="+connect.String(), func(b *testing.B) {
			srv := startH2BenchServer(b)
			var ramp time.Duration
			var dials int64
			for range b.N {
				d := &h2BenchDialer{}
				c := newH2BenchClient(b, srv.addr(), d)
				require.NoError(b, c.call())
				srv.delay.Store(int64(rampHold))
				d.connect.Store(int64(connect))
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
				for len(c.conns()) < rampWant && time.Since(start) < rampCap {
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

// BenchmarkH2PoolServerStreamLimit is the spike below, with connections that
// take 20ms to dial, against a server that advertises the library default of
// 250 concurrent streams per connection and serves every stream it accepts at
// once. golang.org/x/net/http2 does not queue a request that finds a
// connection at that limit: it fails it with "client conn not usable", and the
// outbound replays it (at once the first time, after a second the next). So
// this scenario shows how the pool copes with a burst that outruns the
// connections it has, not how fast it adds them.
func BenchmarkH2PoolServerStreamLimit(b *testing.B) {
	requireScenarios(b)
	benchH2Spike(b, startH2BenchServerWith(b, 0, 0), func(_ *h2BenchServer, d *h2BenchDialer) {
		d.connect.Store(int64(20 * time.Millisecond))
	}, h2BenchCallTimeout)
}

// benchH2Spike warms a pool to one connection, then applies a load of
// spikeCallers concurrent calls, each held by the server for spikeHold, for
// spikeRounds calls per caller. setup runs once the pool is warm, to change
// how the connections dialed during the spike behave.
func benchH2Spike(b *testing.B, srv *h2BenchServer, setup func(srv *h2BenchServer, d *h2BenchDialer), callTimeout time.Duration) {
	var elapsed time.Duration
	var failed, conns, dials int64
	for range b.N {
		d := &h2BenchDialer{}
		c := newH2BenchClient(b, srv.addr(), d)
		require.NoError(b, c.call())
		dialsBefore := d.dials.Load()
		srv.delay.Store(int64(spikeHold))
		setup(srv, d)

		start := time.Now()
		f, _ := runCallers(spikeCallers, spikeCallers*spikeRounds, func() error { return c.callWithTimeout(callTimeout) })
		failed += f
		elapsed += time.Since(start)

		conns += int64(len(c.conns()))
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

func BenchmarkH2PoolSpike(b *testing.B) {
	requireScenarios(b)
	cases := []struct {
		name      string
		connect   time.Duration
		handshake time.Duration
	}{
		{"instant", 0, 0},
		{"connect=20ms", 20 * time.Millisecond, 0},
		{"handshake=20ms", 0, 20 * time.Millisecond},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchH2Spike(b, startH2BenchServer(b), func(_ *h2BenchServer, d *h2BenchDialer) {
				d.connect.Store(int64(tc.connect))
				d.handshake.Store(int64(tc.handshake))
			}, h2BenchCallTimeout)
		})
	}
}

func BenchmarkH2PoolSpikeRefusedDials(b *testing.B) {
	requireScenarios(b)
	benchH2Spike(b, startH2BenchServer(b), func(_ *h2BenchServer, d *h2BenchDialer) { d.refuse.Store(true) }, h2BenchCallTimeout)
}

// BenchmarkH2PoolHungListener sends the spike's new connections to a listener
// that accepts them and never reads or writes, as a server that is up but
// stuck would. Calls have a 300ms deadline, so a call sent to such a
// connection fails rather than waiting forever.
func BenchmarkH2PoolHungListener(b *testing.B) {
	requireScenarios(b)
	hung := startHungListener(b)
	benchH2Spike(b, startH2BenchServer(b), func(_ *h2BenchServer, d *h2BenchDialer) {
		d.route = func(n int64, addr string) string {
			if n == 1 {
				return addr
			}
			return hung
		}
	}, 300*time.Millisecond)
}

// startHungListener returns the address of a listener that accepts
// connections and does nothing with them.
func startHungListener(tb testing.TB) string {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	tb.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String()
}

// startScriptedServer starts a server that speaks HTTP/2 up to the point of
// sending its SETTINGS, on the one connection it accepts, and then hands that
// connection to script. script runs until it returns, then the connection is
// closed.
func startScriptedServer(tb testing.TB, script func(fr *http2.Framer)) (addr string, stop func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); err != nil {
			return
		}
		fr := http2.NewFramer(conn, conn)
		if err := fr.WriteSettings(); err != nil {
			return
		}
		script(fr)
	}()
	return ln.Addr().String(), func() {
		_ = ln.Close()
		<-done
	}
}

// BenchmarkH2PoolGracefulGoAway has the server send a graceful GOAWAY (no
// error, every stream in flight still to be answered) while 16 requests are in
// flight, and answer them 300ms later. A request sent after the GOAWAY lands
// on the closing connection and must be retried on a new one. The question is
// whether the 16 requests survive that.
func BenchmarkH2PoolGracefulGoAway(b *testing.B) {
	requireScenarios(b)
	const inFlight = 16
	normal := startH2BenchServer(b)
	var failed int64
	for range b.N {
		goaway := make(chan struct{})
		scripted, stop := startScriptedServer(b, func(fr *http2.Framer) {
			var streams []uint32
			var last uint32
			for len(streams) < inFlight {
				f, err := fr.ReadFrame()
				if err != nil {
					return
				}
				var id uint32
				switch f := f.(type) {
				case *http2.SettingsFrame:
					if !f.IsAck() {
						_ = fr.WriteSettingsAck()
					}
				case *http2.HeadersFrame:
					if f.StreamEnded() {
						id = f.StreamID
					}
				case *http2.DataFrame:
					if f.StreamEnded() {
						id = f.StreamID
					}
				}
				if id != 0 {
					streams = append(streams, id)
					last = max(last, id)
				}
			}
			_ = fr.WriteGoAway(last, http2.ErrCodeNo, nil)
			close(goaway)
			go func() {
				for {
					if _, err := fr.ReadFrame(); err != nil {
						return
					}
				}
			}()
			time.Sleep(300 * time.Millisecond)
			for _, id := range streams {
				_ = writeH2Status(fr, id, "200")
			}
			time.Sleep(500 * time.Millisecond)
		})

		d := &h2BenchDialer{}
		d.route = func(n int64, addr string) string {
			if n == 1 {
				return scripted
			}
			return addr
		}
		c := newH2BenchClient(b, normal.addr(), d)

		results := make(chan error, inFlight)
		for range inFlight {
			go func() { results <- c.call() }()
		}
		select {
		case <-goaway:
		case <-time.After(10 * time.Second):
			b.Fatal("the server never received the requests in flight")
		}
		waitFor(b, 2*time.Second, func() bool {
			conns := c.conns()
			return len(conns) > 0 && conns[0].Conn.State().Closing
		})
		require.NoError(b, c.call(), "a request sent after the GOAWAY must be retried on a new connection")
		for range inFlight {
			if <-results != nil {
				failed++
			}
		}
		c.close()
		stop()
	}
	b.ReportMetric(float64(failed)/float64(b.N), "inflight-failed")
}

// BenchmarkH2PoolHalfOpen makes the pool's only connection stop answering
// after the handshake, without closing: requests and pings go unanswered, as
// when the server host disappears without a reset. Calls with a 100ms deadline
// are made one after another until one succeeds or the window ends.
func BenchmarkH2PoolHalfOpen(b *testing.B) {
	requireScenarios(b)
	const (
		window  = 6 * time.Second
		timeout = 100 * time.Millisecond
	)
	normal := startH2BenchServer(b)
	var recovery time.Duration
	var timeouts int64
	for range b.N {
		scripted, stop := startScriptedServer(b, func(fr *http2.Framer) {
			for {
				if _, err := fr.ReadFrame(); err != nil {
					return
				}
			}
		})
		d := &h2BenchDialer{}
		d.route = func(n int64, addr string) string {
			if n == 1 {
				return scripted
			}
			return addr
		}
		c := newH2BenchClient(b, normal.addr(), d)

		start := time.Now()
		for time.Since(start) < window {
			if c.callWithTimeout(timeout) == nil {
				break
			}
			timeouts++
		}
		recovery += time.Since(start)
		c.close()
		stop()
	}
	b.ReportMetric(ms(recovery)/float64(b.N), "recover-ms")
	b.ReportMetric(float64(timeouts)/float64(b.N), "timeouts/op")
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(tb testing.TB, timeout time.Duration, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			tb.Fatal("condition not reached in time")
		}
		time.Sleep(time.Millisecond)
	}
}
