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
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/yarpc/yarpcerrors"
	"golang.org/x/net/http2"
)

// A connection is published before it has served anything, and is ready once a
// ping on it is answered.
func TestWatchH2ConnIsReadyOnceItAnswersAPing(t *testing.T) {
	s := newRawH2Server(t)
	s.holdPings()
	_, pool := newWatchedPool(t, s.addr())

	w, err := pool.AddConn()
	require.NoError(t, err)

	require.Eventually(t, func() bool { return s.pings.Load() >= 1 }, 5*time.Second, time.Millisecond,
		"the watcher pings a new connection at once")
	assert.False(t, w.IsReady(), "a connection is not ready until a ping is answered")
	assert.False(t, w.EverReady())
	assert.True(t, w.IsActive(), "it counts as capacity meanwhile")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := pool.AcquireConn(ctx)
	require.NoError(t, err)
	assert.Same(t, w, got, "a request that finds nothing better is sent on it")

	s.answerPings()

	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)
	assert.True(t, w.EverReady())
}

func TestWatchH2ConnPingsOnEveryPoll(t *testing.T) {
	h2Timings(t, 20*time.Millisecond, 10*time.Second)
	s := newRawH2Server(t)
	_, pool := newWatchedPool(t, s.addr())

	w, err := pool.AddConn()
	require.NoError(t, err)

	require.Eventually(t, func() bool { return s.pings.Load() >= 5 }, 5*time.Second, time.Millisecond,
		"a connection that answers is pinged again at every poll")
	assert.True(t, w.IsReady())
	assert.True(t, w.IsActive())
}

func TestWatchH2ConnHasOnePingOutstandingAtATime(t *testing.T) {
	h2Timings(t, 10*time.Millisecond, 10*time.Second)
	s := newRawH2Server(t)
	s.holdPings()
	_, pool := newWatchedPool(t, s.addr())

	_, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.pings.Load() == 1 }, 5*time.Second, time.Millisecond)

	assert.Never(t, func() bool { return s.pings.Load() > 1 }, 200*time.Millisecond, 5*time.Millisecond,
		"a poll that finds a ping unanswered does not send another")
}

// A connection that never answers is not serving: it is retired, and counts as
// a failed connect, so the pool backs off before it dials again.
func TestWatchH2ConnThatNeverAnswersIsRetiredAndCountsAsAFailedConnect(t *testing.T) {
	h2Timings(t, 20*time.Millisecond, 100*time.Millisecond)
	s := newRawH2Server(t)
	s.holdPings()
	_, pool := newWatchedPool(t, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)

	waitStopped(t, w)

	assert.Equal(t, connpool.StateRetiring, w.GetState())
	assert.False(t, w.EverReady())
	err = awaitBackoffError(t, pool)
	assert.ErrorContains(t, err, "dialing again in")
	assert.ErrorContains(t, err, "did not answer ping")
}

// A connection that was ready, and stops answering, did work: it is retired and
// replaced at once.
func TestWatchH2ConnThatWasReadyAndStopsAnsweringIsReplacedAtOnce(t *testing.T) {
	h2Timings(t, 20*time.Millisecond, 500*time.Millisecond)
	s := newRawH2Server(t)
	_, pool := newWatchedPool(t, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)

	s.holdPingsOnExisting() // the peer goes quiet on this connection

	waitStopped(t, w)
	require.Eventually(t, func() bool { return s.accepted.Load() == 2 }, 5*time.Second, time.Millisecond,
		"the replacement is dialed without waiting for a backoff")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := pool.AcquireConn(ctx)
	require.NoError(t, err)
	assert.NotSame(t, w, got)
	require.Eventually(t, got.IsReady, 5*time.Second, time.Millisecond, "and it works")
}

// A peer that answers requests but never pings is not working, even though it
// took a request.
func TestWatchH2ConnSilentPeerIsFailedEvenIfItTookARequest(t *testing.T) {
	h2Timings(t, 20*time.Millisecond, 500*time.Millisecond)
	root := metrics.New()
	s := newRawH2Server(t)
	s.holdPings()
	_, pool := newWatchedPool(t, s.addr(), Meter(root.Scope()), ServiceName("test-svc"))
	w, err := pool.AddConn()
	require.NoError(t, err)

	res := <-doAsync(t, &h2ConnSender{wrapper: w, pool: pool}, s.url()+"/")
	require.NoError(t, res.err)
	require.NoError(t, res.resp.Body.Close())
	require.True(t, w.Used())
	require.Zero(t, dialFailures(t, root))

	waitStopped(t, w)

	assert.GreaterOrEqual(t, dialFailures(t, root), int64(1), "the connection counted as a failed connect")
}

// A connection that is closed or going away is a failed connect only if it
// never worked: it was never ready, and never carried a request. A peer that
// breaks connections after taking a request, or that goes away from one that
// was ready, is alive, and is replaced at once.
func TestWatchH2ConnClosedConnectionIsFailedOnlyIfItNeverWorked(t *testing.T) {
	// Neither the poll nor a ping timeout can retire a connection in the time
	// the test allows: it is the peer's GOAWAY, or its closing the connection,
	// that does.
	h2Timings(t, time.Hour, time.Hour)
	triggers := []struct {
		name string
		fire func(t *testing.T, s *rawH2Server)
	}{
		{"the peer breaks the connection", func(t *testing.T, s *rawH2Server) { s.conn(t, 0).close() }},
		{"the peer sends GOAWAY", func(t *testing.T, s *rawH2Server) { require.NoError(t, s.conn(t, 0).goAway(0)) }},
	}
	tests := []struct {
		name       string
		ready      bool
		used       bool
		wantFailed bool
	}{
		{name: "never ready, never used", wantFailed: true},
		{name: "never ready, used", used: true},
		{name: "ready", ready: true},
		{name: "ready and used", ready: true, used: true},
	}
	for _, trigger := range triggers {
		for _, tt := range tests {
			t.Run(trigger.name+"/"+tt.name, func(t *testing.T) {
				root := metrics.New()
				s := newRawH2Server(t)
				if !tt.ready {
					s.holdPings()
				}
				_, pool := newWatchedPool(t, s.addr(), Meter(root.Scope()), ServiceName("test-svc"))
				w, err := pool.AddConn()
				require.NoError(t, err)
				if tt.ready {
					require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)
				}
				if tt.used {
					res := <-doAsync(t, &h2ConnSender{wrapper: w, pool: pool}, s.url()+"/")
					require.NoError(t, res.err)
					require.NoError(t, res.resp.Body.Close())
				}

				trigger.fire(t, s)

				waitStopped(t, w)
				assert.Equal(t, connpool.StateRetiring, w.GetState())
				if tt.wantFailed {
					assert.EqualValues(t, 1, dialFailures(t, root), "it counted as a failed connect")
					err := awaitBackoffError(t, pool)
					assert.ErrorContains(t, err, "dialing again in")
					return
				}
				assert.Zero(t, dialFailures(t, root), "it did not")
				require.Eventually(t, func() bool { return s.accepted.Load() == 2 }, 5*time.Second, time.Millisecond,
					"the replacement is dialed")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				got, err := pool.AcquireConn(ctx)
				require.NoError(t, err)
				assert.NotSame(t, w, got)
			})
		}
	}
}

// GOAWAY says the peer is going away, not that the requests it accepted are
// lost: the connection stops taking new ones, a replacement is dialed at once,
// and the connection is closed when the last request on it is done.
func TestWatchH2ConnGoAwayRetiresGracefully(t *testing.T) {
	h2Timings(t, time.Hour, time.Hour)
	s := newRawH2Server(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseResponses := func() { releaseOnce.Do(func() { close(release) }) }
	s.handler = func(c *rawH2Conn, streamID uint32) {
		<-release
		_ = c.respond(streamID)
	}
	t.Cleanup(releaseResponses)
	_, pool := newWatchedPool(t, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)
	inFlight := doAsync(t, &h2ConnSender{wrapper: w, pool: pool}, s.url()+"/")
	require.Eventually(t, func() bool { return s.requests.Load() == 1 }, 5*time.Second, time.Millisecond)

	require.NoError(t, s.conn(t, 0).goAway(1)) // the request on stream 1 is being processed

	require.Eventually(t, func() bool { return w.GetState() == connpool.StateRetiring }, 5*time.Second, time.Millisecond)
	assert.NoError(t, w.Context().Err(), "the connection is not closed under the request it carries")
	assert.EqualValues(t, 1, w.StreamCount())
	require.Eventually(t, func() bool { return s.accepted.Load() == 2 }, 5*time.Second, time.Millisecond,
		"the replacement is dialed at once")

	releaseResponses()

	res := <-inFlight
	require.NoError(t, res.err, "the request the peer accepted finishes")
	assert.Equal(t, http.StatusOK, res.resp.StatusCode)
	require.NoError(t, res.resp.Body.Close())
	waitStopped(t, w)
}

// A peer that sends GOAWAY on each connection soon after it is ready, before
// any call is made, is not redialed as fast as it drops connections, which
// would be about every 20 ms here. The first replacement is dialed at once, as
// after a peer restarts; the ones after it back off, as after failed dials.
func TestWatchH2ConnGoAwayAfterReadyBacksOffTheRedials(t *testing.T) {
	h2Timings(t, time.Hour, time.Hour)
	s := newRawH2Server(t)
	s.goAwayAfter = 20 * time.Millisecond
	_, pool := newWatchedPool(t, s.addr())
	pool.Warm()

	err := awaitBackoffError(t, pool)

	assert.ErrorContains(t, err, "dialing again in")
	assert.ErrorContains(t, err, "after it was dialed, having carried no call")
	assert.ErrorContains(t, err, errH2ConnClosed.Error())
	assert.GreaterOrEqual(t, s.accepted.Load(), int32(2), "the first connection was replaced at once")
	assert.LessOrEqual(t, s.accepted.Load(), int32(3))
	// Without the backoff the peer is dialed about 70 times in the time. With it,
	// the fifth connection comes about 1.2 s after the first at the soonest, and
	// the sixth about 2.5 s.
	assert.Never(t, func() bool { return s.accepted.Load() > 5 }, 1500*time.Millisecond, 10*time.Millisecond,
		"the peer is redialed at a falling rate")
}

// A connection that has closed has nothing left to wait for, so it is released
// even though a caller still holds a response body open: one that never closes
// its bodies would otherwise keep every such connection, and its watcher, in the
// pool for good. What the connection had finished receiving is still readable.
func TestWatchH2ConnClosedConnectionIsFreedWhileAResponseBodyIsOpen(t *testing.T) {
	h2Timings(t, 20*time.Millisecond, time.Hour)
	s := newRawH2Server(t)
	s.handler = func(c *rawH2Conn, streamID uint32) {
		_ = c.respondWithBody(streamID, "hello")
		c.close()
	}
	_, pool := newWatchedPool(t, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)

	res := <-doAsync(t, &h2ConnSender{wrapper: w, pool: pool}, s.url()+"/")
	require.NoError(t, res.err)

	waitStopped(t, w)
	assert.EqualValues(t, 1, w.StreamCount(), "the body is still open")
	assert.False(t, slices.Contains(pool.LoadConns(), w), "the connection is out of the pool")
	body, err := io.ReadAll(res.resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(body), "what it had received is still there to read")
	require.NoError(t, res.resp.Body.Close())
}

// A connection retired on GOAWAY is kept while a response body is open, as the
// requests the peer accepted may still be using it, and is released once the
// peer has closed it.
func TestWatchH2ConnRetiredConnectionIsFreedOnceItClosesWhileAResponseBodyIsOpen(t *testing.T) {
	poll := 10 * time.Millisecond
	h2Timings(t, poll, time.Hour)
	s := newRawH2Server(t)
	// Keep the stream open (no END_STREAM) so net/http keeps the connection
	// open after GOAWAY(1) rather than closing an idle connection immediately.
	s.handler = func(c *rawH2Conn, streamID uint32) { _ = c.respondOpenBody(streamID, "hello") }
	_, pool := newWatchedPool(t, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)
	res := <-doAsync(t, &h2ConnSender{wrapper: w, pool: pool}, s.url()+"/")
	require.NoError(t, res.err)

	require.NoError(t, s.conn(t, 0).goAway(1))
	require.Eventually(t, func() bool { return w.GetState() == connpool.StateRetiring }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * poll) // many chances to (wrongly) release it
	assert.NoError(t, w.Context().Err(), "a connection the peer is only leaving is kept while a body is open")

	require.NoError(t, s.conn(t, 0).endStream(1))
	s.conn(t, 0).close()

	waitStopped(t, w)
	body, err := io.ReadAll(res.resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(body))
	require.NoError(t, res.resp.Body.Close())
}

// A GOAWAY that the watcher learns of from a ping that failed, because the peer
// hung up after it, is the same as one it learns of from the connection's death:
// a connection that never worked counts as a failed connect either way.
func TestWatchH2ConnGoAwayNoticedByAFailedPingIsHandledAsItsDeathIs(t *testing.T) {
	h2Timings(t, time.Hour, time.Hour)
	root := metrics.New()
	s := newRawH2Server(t)
	s.holdPings()
	tr := NewTransport(Meter(root.Scope()), ServiceName("test-svc"))
	tr.h2Transport.ConnPool = nil // nothing reports the death: only the ping can tell
	_, pool := newWatchedPoolOn(t, tr, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.pings.Load() == 1 }, 5*time.Second, time.Millisecond)

	c := s.conn(t, 0)
	require.NoError(t, c.goAway(0))
	c.close()

	waitStopped(t, w)
	assert.EqualValues(t, 1, dialFailures(t, root), "it never worked, so it counts as a failed connect")
}

// Nothing tells the watcher of a death if the transport has no registry for it:
// the poll finds a connection that is going away.
func TestWatchH2ConnPollRetiresAConnectionThatWentAwayUnnoticed(t *testing.T) {
	h2Timings(t, 20*time.Millisecond, 10*time.Second)
	s := newRawH2Server(t)
	tr := NewTransport()
	tr.h2Transport.ConnPool = nil
	require.Nil(t, tr.h2ConnDeaths())
	_, pool := newWatchedPoolOn(t, tr, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond)

	require.NoError(t, s.conn(t, 0).goAway(0))

	waitStopped(t, w)
	require.Eventually(t, func() bool { return s.accepted.Load() == 2 }, 5*time.Second, time.Millisecond)
}

// dialFailures is how many dials the pools of root's transport have counted as
// failed, which includes the connections marked failed.
func dialFailures(t *testing.T, root *metrics.Root) int64 {
	t.Helper()
	return scrapeGauge(t, root, "conn_pool_dial_failures_total")
}

// A retired connection is not pinged or marked ready by a late answer.
func TestWatchH2ConnRetiredConnectionIsNotMarkedReadyByALateAnswer(t *testing.T) {
	s := newRawH2Server(t)
	s.holdPings()
	_, pool := newWatchedPool(t, s.addr())
	w, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.pings.Load() == 1 }, 5*time.Second, time.Millisecond)
	w.IncStreamCount() // keeps it from being closed while the test looks at it
	require.True(t, pool.Retire(w, fmt.Errorf("test")))

	s.answerPings()

	assert.Never(t, w.IsReady, 100*time.Millisecond, 5*time.Millisecond)
	w.DecStreamCount()
	waitStopped(t, w)
}

// A connection that a scale-down drained while its first ping was out is ready
// when the answer comes: the peer did answer. When the peer later closes it,
// as a server closes an idle connection, that is not a connection it failed to
// accept, and it must not start a dial backoff.
func TestWatchH2ConnDrainedBeforeItsFirstAnswerIsReadyWhenItComes(t *testing.T) {
	h2Timings(t, time.Hour, 10*time.Second)
	root := metrics.New()
	s := newRawH2Server(t)
	_, pool := newWatchedPool(t, s.addr(), Meter(root.Scope()), ServiceName("test-svc"))
	first, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, first.IsReady, 5*time.Second, time.Millisecond)

	s.holdPings()
	drained, err := pool.AddConn()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.pings.Load() == 2 }, 5*time.Second, time.Millisecond)
	pool.MaybeScaleDown()
	require.Equal(t, connpool.StateDraining, drained.GetState(), "the connection that has not answered is the one drained")

	s.answerPings()
	require.Eventually(t, drained.IsReady, 5*time.Second, time.Millisecond, "the answer did not make it ready")
	assert.True(t, drained.EverReady())

	s.conn(t, 1).close()
	waitStopped(t, drained)
	assert.Zero(t, dialFailures(t, root), "a connection that answered is not a failed connect")
}

// The peer is counted as holding a dedicated connection as soon as its first
// connection is dialed, whether or not a request has used it.
func TestWatchH2ConnCountsThePeerWhenItsFirstConnectionIsDialed(t *testing.T) {
	root := metrics.New()
	s := newRawH2Server(t)
	_, pool := newWatchedPool(t, s.addr(), Meter(root.Scope()), ServiceName("test-svc"))
	gauge := func() int64 { return scrapeGauge(t, root, "http2_peer_dedicated_transports") }
	require.Zero(t, gauge())

	_, err := pool.AddConn()
	require.NoError(t, err)

	require.Eventually(t, func() bool { return gauge() == 1 }, 5*time.Second, time.Millisecond)
}

// --- retireClosedH2ConnState ---

func TestRetireClosedH2ConnState(t *testing.T) {
	tests := []struct {
		name       string
		ready      bool
		used       bool
		noSettings bool // the peer never sent SETTINGS
		wantFailed bool
	}{
		{name: "a connection that never worked counts as a failed connect", wantFailed: true},
		{name: "one that took a request does not", used: true},
		{name: "one that took a request, but whose peer never sent SETTINGS, does", used: true, noSettings: true, wantFailed: true},
		{name: "one that was ready does not", ready: true},
		{name: "one that was ready and took a request does not", ready: true, used: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := metrics.New()
			s := newRawH2Server(t)
			_, pool := newWatchedPool(t, s.addr(), Meter(root.Scope()), ServiceName("test-svc"))
			// The connections of this pool are not watched for health: the
			// test says when each is ready and used.
			pool.ReadyNow = func(*h2ClientConn) bool { return tt.ready }
			pool.OnConnAdded = func(w *connpool.Wrapper[*h2ClientConn]) {
				<-w.Context().Done()
				_ = w.Conn.Close()
				pool.Remove(w)
				close(w.StoppedC)
				pool.ConnDone()
			}
			w, err := pool.AddConn()
			require.NoError(t, err)
			if tt.used {
				require.Eventually(t, func() bool {
					return w.Conn.observer.hasSeenSettings()
				}, 5*time.Second, time.Millisecond, "the server's SETTINGS must arrive before simulating a used H2 connection")
				w.IncStreamCount()
				w.DecStreamCount()
			}

			st := w.Conn.State()
			retireClosedH2ConnState(pool, w, st.Closed, w.Conn.observer.hasSeenSettings() && !tt.noSettings)

			assert.Equal(t, connpool.StateRetiring, w.GetState())
			if tt.wantFailed {
				assert.EqualValues(t, 1, dialFailures(t, root))
				err := awaitBackoffError(t, pool)
				assert.ErrorIs(t, err, errH2ConnClosed)
				return
			}
			assert.Zero(t, dialFailures(t, root))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			got, err := pool.AcquireConn(ctx)
			require.NoError(t, err, "the replacement is dialed without waiting for a backoff")
			assert.NotSame(t, w, got)
		})
	}
}

func TestPingH2Conn(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	cc := dialRaw(t, tr, s)

	t.Run("an answered ping succeeds", func(t *testing.T) {
		assert.NoError(t, pingH2Conn(context.Background(), cc, 5*time.Second))
	})

	t.Run("an unanswered ping times out", func(t *testing.T) {
		s.holdPings()
		defer s.answerPings()

		err := pingH2Conn(context.Background(), cc, 50*time.Millisecond)

		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("a ping ends with the context it is given", func(t *testing.T) {
		s.holdPings()
		defer s.answerPings()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := pingH2Conn(ctx, cc, time.Hour)

		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestH2StreamState(t *testing.T) {
	s := newRawH2Server(t)
	s.maxStreams = 1
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	s.handler = func(c *rawH2Conn, streamID uint32) {
		<-release
		_ = c.respond(streamID)
	}
	t.Cleanup(releaseAll)
	tr := startedTransport(t)
	cc := dialRaw(t, tr, s)
	// The server's SETTINGS come before its answer to a ping, so once the ping
	// is answered the connection knows the stream limit.
	require.NoError(t, pingH2Conn(context.Background(), cc, 5*time.Second))

	active, pending, ok := h2StreamState(cc)
	assert.True(t, ok)
	assert.Zero(t, active)
	assert.Zero(t, pending)

	roundTrip := func() <-chan error {
		req, err := http.NewRequest(http.MethodGet, s.url()+"/", nil)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			resp, err := cc.RoundTrip(req)
			if err == nil {
				err = resp.Body.Close()
			}
			done <- err
		}()
		return done
	}
	first := roundTrip()
	require.Eventually(t, func() bool { a, _, _ := h2StreamState(cc); return a == 1 }, 5*time.Second, time.Millisecond)
	second := roundTrip() // the server allows one stream: this one waits for it
	require.Eventually(t, func() bool { _, p, _ := h2StreamState(cc); return p == 1 }, 5*time.Second, time.Millisecond)

	active, pending, ok = h2StreamState(cc)
	assert.True(t, ok)
	assert.Equal(t, 1, active, "streams open on the connection")
	assert.Equal(t, 1, pending, "requests waiting for one")

	releaseAll()
	require.NoError(t, <-first)
	require.NoError(t, <-second)

	require.NoError(t, cc.Close())
	_, _, ok = h2StreamState(cc)
	assert.False(t, ok, "a closed connection cannot say")
}

// --- h2PeerSender: what a request is told when it cannot get a connection ---

func TestH2PeerSenderClassifiesWhyItHasNoConnection(t *testing.T) {
	newPeerDialing := func(t *testing.T, dial func(ctx context.Context, network, addr string) (net.Conn, error)) *httpPeer {
		t.Helper()
		tr := NewTransport(DialContext(dial))
		require.NoError(t, tr.Start())
		t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
		p := newPeer("127.0.0.1:1", tr)
		t.Cleanup(func() {
			p.Release()
			if pool := p.loadH2Pool(); pool != nil {
				pool.Wait()
			}
		})
		return p
	}
	do := func(t *testing.T, p *httpPeer, ctx context.Context) error {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/", nil)
		require.NoError(t, err)
		resp, err := (&h2PeerSender{peer: p}).Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	// A dial that is stuck until the pool, which makes it, is stopped.
	stuckDial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	t.Run("a dial that timed out is the peer being unavailable, not the request's own deadline", func(t *testing.T) {
		p := newPeerDialing(t, func(_ context.Context, _, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("dial %s: %w", addr, context.DeadlineExceeded)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		err := do(t, p, ctx)

		require.Error(t, err)
		assert.Equal(t, yarpcerrors.CodeUnavailable, yarpcerrors.FromError(err).Code())
		assert.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "127.0.0.1:1")
	})

	t.Run("the request's own deadline passing while it waits is a deadline", func(t *testing.T) {
		p := newPeerDialing(t, stuckDial)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		err := do(t, p, ctx)

		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("the request being cancelled while it waits is a cancellation", func(t *testing.T) {
		p := newPeerDialing(t, stuckDial)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)

		err := do(t, p, ctx)

		assert.ErrorIs(t, err, context.Canceled)
	})
}

// A non-HTTP/2 peer that accepts TCP connections and closes them without ever
// sending HTTP/2 SETTINGS must engage dial backoff when requests are sent to it.
// Not every connection carries a request before it dies, and one that does not
// counts as a failed connect for that alone, so this does not pin the rule for
// one that does: that is TestRetireClosedH2ConnState and the two tests below.
func TestWatchH2ConnNonHTTP2PeerAcceptAndCloseEngagesBackoffUnderTraffic(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	root := metrics.New()
	tr := NewTransport(Meter(root.Scope()), ServiceName("test-svc"))
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	p := newPeer(ln.Addr().String(), tr)
	t.Cleanup(func() {
		p.Release()
		if pool := p.loadH2Pool(); pool != nil {
			pool.Wait()
		}
	})

	sender := &h2PeerSender{peer: p}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)

	_, err = sender.Do(req)
	require.Error(t, err)

	pool := p.loadH2Pool()
	require.NotNil(t, pool)
	backoffErr := awaitBackoffError(t, pool)
	assert.ErrorContains(t, backoffErr, "dialing again in")
	assert.GreaterOrEqual(t, dialFailures(t, root), int64(1))
}

// A peer that never speaks HTTP/2 is not working however the connection to it
// ends. One that takes a request on a connection and then closes it, without
// ever having sent SETTINGS, is not the peer breaking connections that took a
// request and is alive: it must back the pool off, or every request would dial
// a connection of its own to it.
func TestWatchH2ConnPeerThatNeverSpeaksHTTP2IsBackedOffFromAfterItTookARequest(t *testing.T) {
	// Only the peer's closing the connection ends it in the time the test allows.
	h2Timings(t, time.Hour, time.Hour)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// Read the client's preface and frames until a request arrives,
				// so that the connection has carried one, then close it
				// without having written a byte.
				if _, err := io.ReadFull(c, make([]byte, len(http2.ClientPreface))); err != nil {
					return
				}
				fr := http2.NewFramer(io.Discard, c)
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						return
					}
					if _, ok := f.(*http2.HeadersFrame); ok {
						return
					}
				}
			}()
		}
	}()

	root := metrics.New()
	p, pool := newWatchedPool(t, ln.Addr().String(), Meter(root.Scope()), ServiceName("test-svc"))
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)
	_, err = (&h2PeerSender{peer: p}).Do(req)
	require.Error(t, err)

	assert.ErrorContains(t, awaitBackoffError(t, pool), "dialing again in")
	assert.EqualValues(t, 1, dialFailures(t, root), "the connection counted as a failed connect")
}

// The ping finds a closed connection when nothing else reports it. One that took
// a request, to a peer that never sent SETTINGS, counts as a failed connect, as
// it does when the death is reported (see TestRetireClosedH2ConnState): the peer
// is not one that speaks HTTP/2 and is alive.
func TestWatchH2ConnPingFindsAUsedConnectionOfAPeerThatNeverSpokeHTTP2Closed(t *testing.T) {
	t.Run("watch immediately", func(t *testing.T) { testCloseBeforeSettings(t, false) })
	t.Run("watch after close", func(t *testing.T) { testCloseBeforeSettings(t, true) })
}

func testCloseBeforeSettings(t *testing.T, delayWatch bool) {
	// Neither the poll nor the ping timeout ends the connection: only the peer's
	// closing it does, and only the ping can tell.
	h2Timings(t, time.Hour, time.Hour)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()

	root := metrics.New()
	tr := NewTransport(Meter(root.Scope()), ServiceName("test-svc"))
	tr.h2Transport.ConnPool = nil
	_, pool := newWatchedPoolOn(t, tr, ln.Addr().String())
	start := make(chan struct{})
	if delayWatch {
		watch := pool.OnConnAdded
		pool.OnConnAdded = func(w *connpool.Wrapper[*h2ClientConn]) {
			select {
			case <-start:
			case <-w.Context().Done():
			}
			watch(w)
		}
	}
	w, err := pool.AddConn()
	require.NoError(t, err)
	var c net.Conn
	select {
	case c = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the peer was not connected to")
	}
	// A pool capacity check can cache the provisional stream limit before
	// the peer has sent its first frame.
	_ = w.Conn.State()
	w.IncStreamCount() // it has carried a request
	w.DecStreamCount()

	require.NoError(t, c.Close()) // and the peer, which has not sent a byte, closes it
	if delayWatch {
		require.Eventually(t, func() bool {
			return w.Conn.State().Closed
		}, 5*time.Second, time.Millisecond)
		close(start)
	}

	waitStopped(t, w)
	assert.EqualValues(t, 1, dialFailures(t, root), "the connection counted as a failed connect")
}

// A peer that accepts the connection and never reads or answers is found out by
// the ping: the connection is retired and closed at the ping timeout, with the
// polls running meanwhile. What the peer is sent fits in the socket's buffers,
// so no write is ever stuck; for one that is, and holds x/net's write mutex, see
// the tests that use stuckWriterConn.
func TestWatchH2ConnSilentPeerIsRetiredAtThePingTimeout(t *testing.T) {
	h2Timings(t, 10*time.Millisecond, 100*time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	// Accept TCP connections and never read or write a single byte.
	var mu sync.Mutex
	var accepted []net.Conn
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, c)
			mu.Unlock()
		}
	}()

	_, pool := newWatchedPool(t, ln.Addr().String())
	w, err := pool.AddConn()
	require.NoError(t, err)

	// Ping timeout (100ms) must retire and close the connection promptly even
	// while polls are running every 10ms.
	start := time.Now()
	waitStopped(t, w)
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.Equal(t, connpool.StateRetiring, w.GetState())
}
