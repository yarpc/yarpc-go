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
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/transport/internal/connpool"
	"golang.org/x/net/http2"
)

// callH2Within makes one echo call through out, which must complete, body
// included, within timeout.
func callH2Within(out *Outbound, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := out.Call(ctx, &transport.Request{
		Caller:    "test",
		Service:   "test",
		Encoding:  raw.Encoding,
		Procedure: "echo",
		Body:      bytes.NewReader([]byte("ping")),
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return err
}

// drainServer is a bare-bones HTTP/2 server for testing how the transport
// treats a connection that the server is closing. It answers every request
// with 200, but holds the answers back while the test says so, and it can send
// GOAWAY while requests are still waiting for theirs, as a server that is shut
// down gracefully does.
type drainServer struct {
	ln       net.Listener
	accepted atomic.Int32
	// gone counts the connections that have ended, from either side.
	gone atomic.Int32
	// pings and requests count the PINGs and requests received, whether or not
	// they were answered.
	pings    atomic.Int32
	requests atomic.Int32
	// ignorePings makes the server leave PINGs unanswered.
	ignorePings atomic.Bool

	mu    sync.Mutex
	hold  bool
	conns []*drainConn
}

type drainConn struct {
	server *drainServer
	conn   net.Conn
	wmu    sync.Mutex // serializes writes to framer
	framer *http2.Framer
	// muted makes the connection answer nothing, as one does whose peer has
	// disappeared without closing it.
	muted atomic.Bool

	// held, the streams whose answers are being held, and last, the highest
	// stream the connection has seen, are guarded by server.mu.
	held []uint32
	last uint32
}

func newDrainServer(t *testing.T) *drainServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &drainServer{ln: ln}
	go s.accept()
	t.Cleanup(s.close)
	return s
}

func (s *drainServer) addr() string { return s.ln.Addr().String() }

func (s *drainServer) accept() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

// handle serves a connection that starts with the HTTP/2 preface. The peer
// probes whether its address accepts connections with plain TCP connections
// that say nothing, which are not counted as connections of the server.
func (s *drainServer) handle(conn net.Conn) {
	defer conn.Close()
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return
	}
	c := &drainConn{server: s, conn: conn, framer: http2.NewFramer(conn, conn)}
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
	s.accepted.Add(1)
	defer s.gone.Add(1)
	c.serve()
}

func (c *drainConn) write(fn func(*http2.Framer) error) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return fn(c.framer)
}

func (c *drainConn) serve() {
	if err := c.write(func(fr *http2.Framer) error { return fr.WriteSettings() }); err != nil {
		return
	}
	for {
		frame, err := c.framer.ReadFrame()
		if err != nil {
			return
		}
		switch f := frame.(type) {
		case *http2.PingFrame:
			if !f.IsAck() {
				c.server.pings.Add(1)
			}
		case *http2.HeadersFrame:
			c.server.requests.Add(1)
		}
		if c.muted.Load() {
			continue
		}
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = c.write(func(fr *http2.Framer) error { return fr.WriteSettingsAck() })
			}
		case *http2.PingFrame:
			if !f.IsAck() && !c.server.ignorePings.Load() {
				data := f.Data
				_ = c.write(func(fr *http2.Framer) error { return fr.WritePing(true, data) })
			}
		case *http2.HeadersFrame:
			c.server.mu.Lock()
			if f.StreamID > c.last {
				c.last = f.StreamID
			}
			c.server.mu.Unlock()
			if f.StreamEnded() {
				c.requestReceived(f.StreamID)
			}
		case *http2.DataFrame:
			if f.StreamEnded() {
				c.requestReceived(f.StreamID)
			}
		case *http2.RSTStreamFrame:
			c.server.mu.Lock()
			c.held = withoutStream(c.held, f.StreamID)
			c.server.mu.Unlock()
		}
	}
}

func withoutStream(streams []uint32, id uint32) []uint32 {
	out := streams[:0]
	for _, s := range streams {
		if s != id {
			out = append(out, s)
		}
	}
	return out
}

// requestReceived answers a request that has been received in full, or holds
// the answer back.
func (c *drainConn) requestReceived(id uint32) {
	c.server.mu.Lock()
	hold := c.server.hold
	if hold {
		c.held = append(c.held, id)
	}
	c.server.mu.Unlock()
	if !hold {
		_ = c.write(func(fr *http2.Framer) error { return writeH2Status(fr, id, "200") })
	}
}

// holdRequests makes the server hold the answers to the requests that arrive
// from now on, or, with false, answer them at once.
func (s *drainServer) holdRequests(hold bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = hold
}

// held returns how many requests the server is holding in all.
func (s *drainServer) held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.conns {
		n += len(c.held)
	}
	return n
}

// heldOn returns how many requests the i-th connection the server accepted is
// holding.
func (s *drainServer) heldOn(i int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.conns) {
		return 0
	}
	return len(s.conns[i].held)
}

// heldStreams returns the streams the i-th connection is holding, in order.
func (s *drainServer) heldStreams(i int) []uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	streams := append([]uint32(nil), s.conns[i].held...)
	sort.Slice(streams, func(a, b int) bool { return streams[a] < streams[b] })
	return streams
}

// answerHeld answers every request the server is holding.
func (s *drainServer) answerHeld() {
	type answer struct {
		c  *drainConn
		id uint32
	}
	var answers []answer
	s.mu.Lock()
	for _, c := range s.conns {
		for _, id := range c.held {
			answers = append(answers, answer{c, id})
		}
		c.held = nil
	}
	s.mu.Unlock()
	for _, a := range answers {
		_ = a.c.write(func(fr *http2.Framer) error { return writeH2Status(fr, a.id, "200") })
	}
}

// goAway sends the i-th connection a GOAWAY that leaves the requests it has
// accepted so far to be answered.
func (s *drainServer) goAway(i int) {
	s.mu.Lock()
	c := s.conns[i]
	last := c.last
	s.mu.Unlock()
	s.goAwayAfter(i, last)
}

// goAwayAfter sends the i-th connection a GOAWAY that says the server has
// accepted no request after stream last.
func (s *drainServer) goAwayAfter(i int, last uint32) {
	s.mu.Lock()
	c := s.conns[i]
	s.mu.Unlock()
	_ = c.write(func(fr *http2.Framer) error { return fr.WriteGoAway(last, http2.ErrCodeNo, nil) })
}

// mute makes the i-th connection answer nothing from now on, while keeping it
// open.
func (s *drainServer) mute(i int) {
	s.mu.Lock()
	c := s.conns[i]
	s.mu.Unlock()
	c.muted.Store(true)
}

// closeConns closes every connection from the server's side.
func (s *drainServer) closeConns() {
	s.mu.Lock()
	conns := append([]*drainConn(nil), s.conns...)
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.conn.Close()
	}
}

func (s *drainServer) close() {
	_ = s.ln.Close()
	s.closeConns()
}

// drainFixture is an HTTP/2 outbound talking to a drainServer.
type drainFixture struct {
	server *drainServer
	tr     *Transport
	out    *Outbound
}

func newDrainFixture(t *testing.T, topts ...TransportOption) *drainFixture {
	t.Helper()
	server := newDrainServer(t)
	tr := NewTransport(topts...)
	out := tr.NewSingleOutbound("http://"+server.addr(), UseHTTP2())
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())
	t.Cleanup(func() {
		assert.NoError(t, out.Stop())
		assert.NoError(t, tr.Stop())
	})
	return &drainFixture{server: server, tr: tr, out: out}
}

// startCalls makes n calls at once, each of which gives up after timeout, and
// returns a channel of their errors.
func (f *drainFixture) startCalls(n int, timeout time.Duration) <-chan error {
	results := make(chan error, n)
	for range n {
		go func() { results <- callH2Within(f.out, timeout) }()
	}
	return results
}

func (f *drainFixture) waitHeld(t *testing.T, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return f.server.held() == n }, 5*time.Second, time.Millisecond,
		"the server should be holding %d requests", n)
}

func setH2PollInterval(t *testing.T, d time.Duration) {
	t.Helper()
	orig := defaultH2ConnHealthPollInterval
	defaultH2ConnHealthPollInterval = d
	t.Cleanup(func() { defaultH2ConnHealthPollInterval = orig })
}

func waitClosing(t *testing.T, w *connpool.Wrapper[*http2.ClientConn]) {
	t.Helper()
	require.Eventually(t, func() bool { return w.Conn.State().Closing }, 5*time.Second, time.Millisecond,
		"the client should have seen the GOAWAY")
}

// When the server tells the client to go away, the requests it has already
// accepted are still answered. The connection leaves service so that no more
// requests are sent on it, but it is not closed until they are done.
func TestH2GoAwayLetsRequestsInFlightFinish(t *testing.T) {
	setH2PollInterval(t, 10*time.Millisecond)
	root := metrics.New()
	f := newDrainFixture(t, Meter(root.Scope()), ServiceName("test-svc"))
	f.server.holdRequests(true)
	const inFlight = 4
	results := f.startCalls(inFlight, 30*time.Second)
	f.waitHeld(t, inFlight)
	pool := h2PoolOf(f.tr)
	old := pool.LoadConns()[0]

	f.server.goAway(0)

	require.Eventually(t, func() bool {
		return old.GetState() == connpool.StateDraining && !old.IsReady()
	}, 5*time.Second, time.Millisecond, "the connection is taken out of service")
	assert.Eventually(t, func() bool { return scrapeGauge(t, root, "conn_pool_draining_connections") == 1 },
		5*time.Second, time.Millisecond, "and the pool's gauges say so")
	assert.False(t, pool.ReactivateIdleConn(), "a connection the server is closing is not brought back")
	assert.Equal(t, connpool.StateDraining, old.GetState())
	// The health poll runs every 10ms: give it plenty of chances to close the
	// connection while requests are still on it.
	require.Never(t, func() bool { return old.Context().Err() != nil }, 200*time.Millisecond, time.Millisecond,
		"a connection that is still finishing requests is not closed")

	f.server.answerHeld()
	for range inFlight {
		require.NoError(t, <-results, "a request the server accepted before it said GOAWAY is answered")
	}
	require.Eventually(t, func() bool { return h2PoolSize(f.tr) == 0 }, 5*time.Second, time.Millisecond,
		"once the last request is done the connection is removed")
	assert.Error(t, old.Context().Err())
}

// Requests made while the old connection is draining are not sent to it: they
// get a connection of their own, and they do not wait for the old one.
func TestH2GoAwayNewRequestsUseANewConnectionWhileTheOldOneDrains(t *testing.T) {
	setH2PollInterval(t, 10*time.Millisecond)
	f := newDrainFixture(t)
	f.server.holdRequests(true)
	results := f.startCalls(3, 30*time.Second)
	f.waitHeld(t, 3)
	old := h2PoolOf(f.tr).LoadConns()[0]
	f.server.goAway(0)
	require.Eventually(t, func() bool { return old.GetState() == connpool.StateDraining }, 5*time.Second, time.Millisecond)

	f.server.holdRequests(false)
	for range 20 {
		require.NoError(t, callH2Within(f.out, 5*time.Second))
	}

	assert.EqualValues(t, 2, f.server.accepted.Load(), "one connection replaces the one that is going away")
	assert.NoError(t, old.Context().Err(), "and the old one is still finishing what it was given")
	f.server.answerHeld()
	for range 3 {
		require.NoError(t, <-results)
	}
}

// A request that finds the GOAWAY before the health poll does fails on the old
// connection, and is replayed on another one. It takes the connection out of
// service, but does not cancel it: the requests that are still on it would be
// aborted.
func TestH2GoAwayFoundByARequestDoesNotCutTheRequestsInFlight(t *testing.T) {
	setH2PollInterval(t, time.Hour) // only requests can notice
	f := newDrainFixture(t)
	f.server.holdRequests(true)
	results := f.startCalls(3, 30*time.Second)
	f.waitHeld(t, 3)
	old := h2PoolOf(f.tr).LoadConns()[0]
	f.server.goAway(0)
	waitClosing(t, old)
	require.True(t, old.IsActive(), "nothing has noticed yet")
	f.server.holdRequests(false)

	require.NoError(t, callH2Within(f.out, 5*time.Second), "the request is replayed on a new connection")

	assert.Equal(t, connpool.StateDraining, old.GetState())
	assert.False(t, old.IsReady())
	assert.NoError(t, old.Context().Err(), "the connection is not cancelled while requests are on it")
	f.server.answerHeld()
	for range 3 {
		require.NoError(t, <-results, "the requests that were on it are answered")
	}
}

// A GOAWAY that names the last request the server accepted keeps those, and the
// ones after it are replayed on a new connection.
func TestH2GoAwayKeepsTheRequestsTheServerAcceptedAndReplaysTheRest(t *testing.T) {
	setH2PollInterval(t, 10*time.Millisecond)
	f := newDrainFixture(t)
	f.server.holdRequests(true)
	results := f.startCalls(3, 30*time.Second)
	f.waitHeld(t, 3)
	streams := f.server.heldStreams(0)
	require.Len(t, streams, 3)
	old := h2PoolOf(f.tr).LoadConns()[0]

	f.server.goAwayAfter(0, streams[1])

	require.Eventually(t, func() bool {
		return f.server.accepted.Load() == 2 && f.server.heldOn(0) == 2 && f.server.heldOn(1) == 1
	}, 5*time.Second, time.Millisecond, "the third request is replayed on a new connection, and the first two stay")
	assert.NoError(t, old.Context().Err())
	f.server.answerHeld()
	for range 3 {
		require.NoError(t, <-results)
	}
}

// A connection the server is closing while nothing is on it is closed at once.
func TestH2GoAwayOnAnIdleConnectionRemovesIt(t *testing.T) {
	setH2PollInterval(t, 10*time.Millisecond)
	f := newDrainFixture(t)
	require.NoError(t, callH2Within(f.out, 5*time.Second))
	old := h2PoolOf(f.tr).LoadConns()[0]

	f.server.goAway(0)

	require.Eventually(t, func() bool { return h2PoolSize(f.tr) == 0 }, 5*time.Second, time.Millisecond,
		"an idle connection that the server is closing is removed")
	assert.Error(t, old.Context().Err())
	require.NoError(t, callH2Within(f.out, 5*time.Second))
	assert.EqualValues(t, 2, f.server.accepted.Load())
}

// A connection the server has closed has nothing left to protect: it is
// removed whatever was on it, and the next request gets a new one.
func TestH2ConnectionClosedByTheServerIsRemovedWhateverWasOnIt(t *testing.T) {
	setH2PollInterval(t, 10*time.Millisecond)
	f := newDrainFixture(t)
	f.server.holdRequests(true)
	results := f.startCalls(2, 5*time.Second)
	f.waitHeld(t, 2)
	old := h2PoolOf(f.tr).LoadConns()[0]

	f.server.closeConns()

	require.Eventually(t, func() bool { return h2PoolSize(f.tr) == 0 }, 5*time.Second, time.Millisecond)
	assert.Error(t, old.Context().Err())
	f.server.holdRequests(false)
	require.NoError(t, callH2Within(f.out, 5*time.Second))
	for range 2 {
		<-results // each ends, either with an error or replayed on the new connection
	}
}

// retireH2Conn on connections in each of the states it tells apart.
func TestRetireH2Conn(t *testing.T) {
	type fixture struct {
		server *drainServer
		w      *connpool.Wrapper[*http2.ClientConn]
		sender *h2ConnSender
	}
	newFixture := func(t *testing.T) *fixture {
		server := newDrainServer(t)
		tr := NewTransport()
		require.NoError(t, tr.Start())
		t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
		pool := newTestH2Pool(t, tr, server.addr())
		w, err := pool.AddConn()
		require.NoError(t, err)
		return &fixture{server: server, w: w, sender: &h2ConnSender{wrapper: w}}
	}
	get := func(t *testing.T, f *fixture) <-chan h2Result {
		return doAsync(t, f.sender, "http://"+f.server.addr()+"/")
	}

	t.Run("a connection that can carry requests is left alone", func(t *testing.T) {
		f := newFixture(t)

		retireH2Conn(nil, f.w)

		assert.True(t, f.w.IsActive())
		assert.True(t, f.w.IsReady())
		assert.NoError(t, f.w.Context().Err())
	})

	t.Run("a closed connection is cancelled at once, whatever is on it", func(t *testing.T) {
		f := newFixture(t)
		f.server.holdRequests(true)
		inFlight := get(t, f)
		require.Eventually(t, func() bool { return f.server.held() == 1 }, 5*time.Second, time.Millisecond)
		require.NoError(t, f.w.Conn.Close())

		retireH2Conn(nil, f.w)

		assert.Equal(t, connpool.StateDraining, f.w.GetState())
		assert.False(t, f.w.IsReady())
		assert.Error(t, f.w.Context().Err())
		assert.Error(t, (<-inFlight).err)
	})

	t.Run("a closing connection with a request on it is taken out of service but not cancelled", func(t *testing.T) {
		f := newFixture(t)
		f.server.holdRequests(true)
		inFlight := get(t, f)
		require.Eventually(t, func() bool { return f.server.held() == 1 }, 5*time.Second, time.Millisecond)
		f.server.goAway(0)
		waitClosing(t, f.w)

		retireH2Conn(nil, f.w)

		assert.Equal(t, connpool.StateDraining, f.w.GetState())
		assert.False(t, f.w.IsReady())
		assert.NoError(t, f.w.Context().Err())

		retireH2Conn(nil, f.w) // as the health poll does, again and again
		assert.NoError(t, f.w.Context().Err())

		f.server.answerHeld()
		res := <-inFlight
		require.NoError(t, res.err)
		require.NoError(t, res.resp.Body.Close())
		require.Eventually(t, func() bool { return f.w.Conn.State().Closed }, 5*time.Second, time.Millisecond,
			"the client closes a connection that has gone away once it has nothing on it")
		retireH2Conn(nil, f.w)
		assert.Error(t, f.w.Context().Err(), "and then it is cancelled")
	})

	t.Run("a closing connection with nothing on it is cancelled at once", func(t *testing.T) {
		f := newFixture(t)
		res := <-get(t, f)
		require.NoError(t, res.err)
		require.NoError(t, res.resp.Body.Close())
		f.server.goAway(0)
		waitClosing(t, f.w)

		retireH2Conn(nil, f.w)

		assert.Equal(t, connpool.StateDraining, f.w.GetState())
		assert.False(t, f.w.IsReady())
		assert.Error(t, f.w.Context().Err())
	})

	t.Run("a request that is counted but has not reached the connection yet is waited for", func(t *testing.T) {
		f := newFixture(t)
		res := <-get(t, f)
		require.NoError(t, res.err)
		require.NoError(t, res.resp.Body.Close())
		f.server.goAway(0)
		waitClosing(t, f.w)
		f.w.IncStreamCount()

		retireH2Conn(nil, f.w)
		assert.NoError(t, f.w.Context().Err(), "the connection has no stream, but a request is about to use it")

		f.w.DecStreamCount()
		retireH2Conn(nil, f.w)
		assert.Error(t, f.w.Context().Err())
	})

	t.Run("a connection that is already draining stays so", func(t *testing.T) {
		f := newFixture(t)
		res := <-get(t, f)
		require.NoError(t, res.err)
		require.NoError(t, res.resp.Body.Close())
		require.True(t, f.w.TransitionState(connpool.StateActive, connpool.StateDraining))
		require.True(t, f.w.TransitionState(connpool.StateDraining, connpool.StateIdle))
		f.server.goAway(0)
		waitClosing(t, f.w)

		retireH2Conn(nil, f.w)

		assert.Equal(t, connpool.StateIdle, f.w.GetState(), "the state the scaler gave it is not disturbed")
		assert.False(t, f.w.IsReady(), "but it can no longer be brought back")
		assert.Error(t, f.w.Context().Err())
	})
}
