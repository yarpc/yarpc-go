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
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/transport/internal/connpool"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// rawH2Server is an HTTP/2 server written on frames, for tests that need to say
// what the server does on the wire: when it answers a ping, when it sends
// GOAWAY, when it drops a connection. It speaks just enough HTTP/2 for a client
// connection to work: SETTINGS, PING, and a header-only response to a request.
type rawH2Server struct {
	ln net.Listener
	wg sync.WaitGroup

	accepted atomic.Int32 // HTTP/2 connections accepted: those that sent the client preface
	pings    atomic.Int32 // pings received
	requests atomic.Int32 // requests received

	// handler serves a request, in its own goroutine. Nil answers 200 at once.
	// It is set before the first connection.
	handler func(c *rawH2Conn, streamID uint32)

	// maxStreams, when set before the first connection, is the number of
	// concurrent streams the server allows a client.
	maxStreams uint32

	// goAwayAfter, when set before the first connection, makes the server send
	// GOAWAY on each connection that long after it answers the connection's
	// first ping, which is when the client takes the connection to be ready.
	goAwayAfter time.Duration

	// holdNew is whether connections accepted from now on hold the pings they
	// receive instead of answering them.
	holdNew atomic.Bool

	mu    sync.Mutex
	conns []*rawH2Conn // the HTTP/2 connections, in the order they sent their preface
	raw   []net.Conn   // every connection accepted, to close them when the test is over
}

// rawH2Conn is one connection a rawH2Server accepted.
type rawH2Conn struct {
	nc net.Conn
	fr *http2.Framer

	wmu sync.Mutex // serializes writes

	mu   sync.Mutex
	hold bool      // pings are held rather than answered
	held [][8]byte // the pings held
}

func newRawH2Server(tb testing.TB) *rawH2Server {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	s := &rawH2Server{ln: ln}
	s.wg.Add(1)
	go s.serve()
	tb.Cleanup(s.close)
	return s
}

func (s *rawH2Server) addr() string { return s.ln.Addr().String() }

func (s *rawH2Server) url() string { return "http://" + s.addr() }

func (s *rawH2Server) serve() {
	defer s.wg.Done()
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		c := &rawH2Conn{nc: nc, fr: http2.NewFramer(nc, nc)}
		s.mu.Lock()
		s.raw = append(s.raw, nc)
		s.mu.Unlock()
		s.wg.Add(1)
		go s.handle(c)
	}
}

func (s *rawH2Server) handle(c *rawH2Conn) {
	defer s.wg.Done()
	defer c.nc.Close()

	// A connection that closes without a preface is not HTTP/2: the peer's
	// availability probe, which connects and hangs up.
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(c.nc, preface); err != nil {
		return
	}
	s.mu.Lock()
	c.hold = s.holdNew.Load()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
	s.accepted.Add(1)
	var settings []http2.Setting
	if s.maxStreams > 0 {
		settings = append(settings, http2.Setting{ID: http2.SettingMaxConcurrentStreams, Val: s.maxStreams})
	}
	if err := c.write(func(fr *http2.Framer) error { return fr.WriteSettings(settings...) }); err != nil {
		return
	}
	goAwayScheduled := false
	for {
		frame, err := c.fr.ReadFrame()
		if err != nil {
			return
		}
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = c.write(func(fr *http2.Framer) error { return fr.WriteSettingsAck() })
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				s.pings.Add(1)
				c.ping(f.Data)
				if s.goAwayAfter > 0 && !goAwayScheduled {
					goAwayScheduled = true
					time.AfterFunc(s.goAwayAfter, func() { _ = c.goAway(0) })
				}
			}
		case *http2.HeadersFrame:
			if f.StreamEnded() {
				s.request(c, f.StreamID)
			}
		case *http2.DataFrame:
			if f.StreamEnded() {
				s.request(c, f.StreamID)
			}
		}
	}
}

func (s *rawH2Server) request(c *rawH2Conn, streamID uint32) {
	s.requests.Add(1)
	if s.handler == nil {
		_ = c.respond(streamID)
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.handler(c, streamID)
	}()
}

// conn returns the i'th connection accepted, waiting for it.
func (s *rawH2Server) conn(tb testing.TB, i int) *rawH2Conn {
	tb.Helper()
	require.Eventually(tb, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.conns) > i
	}, 5*time.Second, time.Millisecond, "connection %d was not accepted", i)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns[i]
}

func (s *rawH2Server) allConns() []*rawH2Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*rawH2Conn(nil), s.conns...)
}

// holdPings makes the server hold the pings it receives, on the connections it
// has and on those it accepts from now on, until answerPings.
func (s *rawH2Server) holdPings() {
	s.mu.Lock()
	s.holdNew.Store(true)
	s.mu.Unlock()
	s.holdPingsOnExisting()
}

// holdPingsOnExisting is holdPings for the connections the server has now only:
// those it accepts later answer their pings.
func (s *rawH2Server) holdPingsOnExisting() {
	for _, c := range s.allConns() {
		c.setHold(true)
	}
}

// answerPings makes the server answer every ping, including the ones it holds.
func (s *rawH2Server) answerPings() {
	s.mu.Lock()
	s.holdNew.Store(false)
	s.mu.Unlock()
	for _, c := range s.allConns() {
		c.setHold(false)
	}
}

func (s *rawH2Server) close() {
	_ = s.ln.Close()
	s.mu.Lock()
	raw := append([]net.Conn(nil), s.raw...)
	s.mu.Unlock()
	for _, nc := range raw {
		_ = nc.Close()
	}
	s.wg.Wait()
}

func (c *rawH2Conn) write(f func(*http2.Framer) error) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return f(c.fr)
}

// respond answers the request on streamID with an empty 200.
func (c *rawH2Conn) respond(streamID uint32) error {
	return c.write(func(fr *http2.Framer) error { return writeH2Status(fr, streamID, "200") })
}

// respondWithBody answers the request on streamID with a 200 and body, and ends
// the stream.
func (c *rawH2Conn) respondWithBody(streamID uint32, body string) error {
	return c.respondBody(streamID, body, true)
}

// respondOpenBody answers the request on streamID with a 200 and body while
// keeping the stream open (no END_STREAM).
func (c *rawH2Conn) respondOpenBody(streamID uint32, body string) error {
	return c.respondBody(streamID, body, false)
}

// endStream finishes an open stream with an empty END_STREAM DATA frame.
func (c *rawH2Conn) endStream(streamID uint32) error {
	return c.write(func(fr *http2.Framer) error { return fr.WriteData(streamID, true, nil) })
}

func (c *rawH2Conn) respondBody(streamID uint32, body string, endStream bool) error {
	var block bytes.Buffer
	if err := hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"}); err != nil {
		return err
	}
	return c.write(func(fr *http2.Framer) error {
		if err := fr.WriteHeaders(http2.HeadersFrameParam{
			StreamID:      streamID,
			BlockFragment: block.Bytes(),
			EndHeaders:    true,
		}); err != nil {
			return err
		}
		return fr.WriteData(streamID, endStream, []byte(body))
	})
}

// goAway sends GOAWAY, saying streams up to lastStreamID are being processed.
func (c *rawH2Conn) goAway(lastStreamID uint32) error {
	return c.write(func(fr *http2.Framer) error { return fr.WriteGoAway(lastStreamID, http2.ErrCodeNo, nil) })
}

func (c *rawH2Conn) close() { _ = c.nc.Close() }

func (c *rawH2Conn) ping(data [8]byte) {
	c.mu.Lock()
	if c.hold {
		c.held = append(c.held, data)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	_ = c.write(func(fr *http2.Framer) error { return fr.WritePing(true, data) })
}

func (c *rawH2Conn) setHold(hold bool) {
	c.mu.Lock()
	c.hold = hold
	var release [][8]byte
	if !hold {
		release, c.held = c.held, nil
	}
	c.mu.Unlock()
	for _, data := range release {
		_ = c.write(func(fr *http2.Framer) error { return fr.WritePing(true, data) })
	}
}

// h2Timings makes the watchers of the connections the test creates poll every
// poll and wait pingTimeout for a ping to be answered, instead of the seconds
// they use. It must be called before the transport is created.
func h2Timings(t *testing.T, poll, pingTimeout time.Duration) {
	t.Helper()
	origPoll, origPing := defaultH2ConnHealthPollInterval, defaultHTTP2PingTimeout
	defaultH2ConnHealthPollInterval, defaultHTTP2PingTimeout = poll, pingTimeout
	t.Cleanup(func() { defaultH2ConnHealthPollInterval, defaultHTTP2PingTimeout = origPoll, origPing })
}

// newWatchedPool starts a transport, and a peer to addr outside it, and returns
// the peer's HTTP/2 pool, which has no connection yet. The peer is released,
// and its pool torn down, when the test ends. Connections are added with
// pool.AddConn, and are watched by httpPeer.watchH2Conn.
func newWatchedPool(t *testing.T, addr string, opts ...TransportOption) (*httpPeer, *connpool.Pool[*http2.ClientConn]) {
	t.Helper()
	return newWatchedPoolOn(t, NewTransport(opts...), addr)
}

// newWatchedPoolOn is newWatchedPool on a transport that has not been started.
func newWatchedPoolOn(t *testing.T, tr *Transport, addr string) (*httpPeer, *connpool.Pool[*http2.ClientConn]) {
	t.Helper()
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	p := newPeer(addr, tr)
	pool, err := p.h2PoolForUse()
	require.NoError(t, err)
	t.Cleanup(func() {
		p.Release()
		pool.Wait()
	})
	return p, pool
}

// waitStopped waits for w to be closed and removed from its pool.
func waitStopped(t *testing.T, w *connpool.Wrapper[*http2.ClientConn]) {
	t.Helper()
	select {
	case <-w.StoppedC:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was not closed and removed from the pool")
	}
}

// awaitBackoffError waits until the pool has no connection to give and says it
// is backing off from failed dials, and returns what it says.
func awaitBackoffError(t *testing.T, pool *connpool.Pool[*http2.ClientConn]) error {
	t.Helper()
	var got error
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, got = pool.AcquireConn(ctx)
		return got != nil
	}, 10*time.Second, time.Millisecond, "the pool never reported that it was backing off")
	return got
}

var errTestDial = errors.New("test: dial refused")
