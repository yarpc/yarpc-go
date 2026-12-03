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
	"io"
	"net"
	"strings"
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
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/net/http2"
)

func setH2ProbeTimings(t *testing.T, timeout, interval time.Duration) {
	t.Helper()
	origTimeout, origInterval := defaultH2ProbeTimeout, defaultH2ProbeInterval
	defaultH2ProbeTimeout, defaultH2ProbeInterval = timeout, interval
	t.Cleanup(func() { defaultH2ProbeTimeout, defaultH2ProbeInterval = origTimeout, origInterval })
}

// warmedProbeFixture is a drainFixture whose peer has been given its first
// connection by a request that was answered.
func warmedProbeFixture(t *testing.T, topts ...TransportOption) (*drainFixture, *connpool.Wrapper[*http2.ClientConn]) {
	t.Helper()
	f := newDrainFixture(t, topts...)
	require.NoError(t, callH2Within(f.out, 5*time.Second))
	return f, h2PoolOf(f.tr).LoadConns()[0]
}

func (f *drainFixture) waitPings(t *testing.T, n int32) {
	t.Helper()
	require.Eventually(t, func() bool { return f.server.pings.Load() >= n }, 5*time.Second, time.Millisecond,
		"the server should have been sent %d PINGs", n)
}

// A connection that has silently died, which is what a request that times out
// on it is the first sign of, is closed and replaced once it fails to answer a
// PING, rather than being left to fail every request sent to it until the
// transport's own health check notices.
func TestH2ProbeClosesAConnectionThatHasStoppedAnswering(t *testing.T) {
	setH2ProbeTimings(t, 200*time.Millisecond, time.Second)
	f, old := warmedProbeFixture(t)
	f.server.mute(0)

	require.Error(t, callH2Within(f.out, 100*time.Millisecond), "the request runs out of time")

	require.Eventually(t, func() bool { return old.Context().Err() != nil }, 5*time.Second, time.Millisecond,
		"the connection does not answer a PING, so it is closed")
	require.Eventually(t, func() bool { return h2PoolSize(f.tr) == 0 }, 5*time.Second, time.Millisecond)
	assert.EqualValues(t, 1, f.server.pings.Load())
	start := time.Now()
	require.NoError(t, callH2Within(f.out, 5*time.Second), "the next request gets a connection that works")
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.EqualValues(t, 2, f.server.accepted.Load())
}

// A connection that answers PINGs is kept however many requests on it time out:
// those are a slow server, not a dead connection.
func TestH2ProbeKeepsAConnectionThatAnswers(t *testing.T) {
	setH2ProbeTimings(t, time.Second, time.Hour)
	f, old := warmedProbeFixture(t)
	f.server.holdRequests(true)

	for range 20 {
		require.Error(t, callH2Within(f.out, 20*time.Millisecond))
	}

	f.waitPings(t, 1)
	require.Never(t, func() bool { return f.server.pings.Load() > 1 }, 200*time.Millisecond, time.Millisecond,
		"a connection is probed once, not once per request that times out")
	assert.NoError(t, old.Context().Err(), "a connection that answers is kept")
	assert.True(t, old.IsActive())
	assert.Equal(t, 1, h2PoolSize(f.tr))
	f.server.holdRequests(false)
	f.server.answerHeld()
	require.NoError(t, callH2Within(f.out, 5*time.Second))
	assert.EqualValues(t, 1, f.server.accepted.Load(), "the connection goes on serving")
}

// Once the interval has passed, a request that times out has the connection
// probed again.
func TestH2ProbeRepeatsAfterTheInterval(t *testing.T) {
	setH2ProbeTimings(t, time.Second, 50*time.Millisecond)
	f, old := warmedProbeFixture(t)
	f.server.holdRequests(true)

	require.Error(t, callH2Within(f.out, 20*time.Millisecond))
	f.waitPings(t, 1)

	require.Eventually(t, func() bool {
		_ = callH2Within(f.out, 20*time.Millisecond)
		return f.server.pings.Load() >= 2
	}, 5*time.Second, 10*time.Millisecond, "a later timeout probes the connection again")
	assert.NoError(t, old.Context().Err())
}

// Requests that time out together share one probe, however many there are.
func TestH2ProbeRunsOneAtATime(t *testing.T) {
	setH2ProbeTimings(t, time.Minute, time.Minute)
	f, old := warmedProbeFixture(t)
	f.server.holdRequests(true)
	f.server.ignorePings.Store(true) // the probe stays outstanding

	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.Error(t, callH2Within(f.out, 50*time.Millisecond))
		}()
	}
	wg.Wait()

	f.waitPings(t, 1)
	require.Never(t, func() bool { return f.server.pings.Load() > 1 }, 200*time.Millisecond, time.Millisecond,
		"a probe is not started while another is outstanding")
	assert.NoError(t, old.Context().Err(), "the connection is judged only when the probe ends")
}

// Only a request that ran out of time has its connection probed: not one that
// the caller gave up on, and not a connection that is already out of service.
func TestH2ProbeIsForRequestsThatTimeOutOnly(t *testing.T) {
	setH2ProbeTimings(t, time.Second, time.Hour)

	t.Run("a request the caller cancelled", func(t *testing.T) {
		f, old := warmedProbeFixture(t)
		f.server.holdRequests(true)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		errc := make(chan error, 1)
		go func() {
			res, err := f.out.Call(ctx, &transport.Request{
				Caller: "test", Service: "test", Encoding: raw.Encoding, Procedure: "echo",
				Body: bytes.NewReader([]byte("ping")),
			})
			if err == nil {
				err = res.Body.Close()
			}
			errc <- err
		}()
		require.Eventually(t, func() bool { return f.server.held() == 1 }, 5*time.Second, time.Millisecond)

		cancel()

		require.Error(t, <-errc)
		require.Never(t, func() bool { return f.server.pings.Load() > 0 }, 200*time.Millisecond, time.Millisecond)
		assert.NoError(t, old.Context().Err())
	})

	t.Run("a connection that is out of service", func(t *testing.T) {
		f, old := warmedProbeFixture(t)
		f.server.mute(0)
		require.True(t, old.TransitionState(connpool.StateActive, connpool.StateDraining))

		probeH2Conn(h2PoolOf(f.tr), old, defaultH2ProbeTimeout)

		require.Never(t, func() bool { return f.server.pings.Load() > 0 }, 200*time.Millisecond, time.Millisecond)
		assert.True(t, old.TryStartProbe(), "and nothing was left claimed")
	})
}

// A connection that has stopped answering fails the requests that are on it as
// soon as it is closed, not when each of them reaches its own deadline.
func TestH2ProbeFailsTheRequestsOnTheConnectionAtOnce(t *testing.T) {
	setH2ProbeTimings(t, 200*time.Millisecond, time.Second)
	f, _ := warmedProbeFixture(t)
	f.server.mute(0)
	before := f.server.requests.Load()
	long := f.startCalls(3, 30*time.Second)
	require.Eventually(t, func() bool { return f.server.requests.Load() == before+3 }, 5*time.Second, time.Millisecond)

	require.Error(t, callH2Within(f.out, 100*time.Millisecond))

	start := time.Now()
	for range 3 {
		select {
		case <-long: // an error, or the request replayed on the new connection
		case <-time.After(10 * time.Second):
			t.Fatal("a request on a connection that does not answer was left to wait for its deadline")
		}
	}
	assert.Less(t, time.Since(start), 5*time.Second)
}

// HTTP2ProbeTimeout is how long a connection may take to answer the PING, in
// place of the default.
func TestH2ProbeTimeoutOptionReplacesTheDefault(t *testing.T) {
	setH2ProbeTimings(t, time.Minute, time.Second)
	f, old := warmedProbeFixture(t, HTTP2ProbeTimeout(200*time.Millisecond))
	f.server.mute(0)

	require.Error(t, callH2Within(f.out, 100*time.Millisecond))

	require.Eventually(t, func() bool { return old.Context().Err() != nil }, 5*time.Second, time.Millisecond,
		"the connection is closed when it has not answered in the time the option gives, not in the default's")
}

// With the probe turned off, a connection a request has timed out on is left
// alone however long the server stalls, and the requests waiting on it are
// answered when it recovers.
func TestH2ProbeCanBeTurnedOff(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			setH2ProbeTimings(t, 100*time.Millisecond, 50*time.Millisecond)
			f, old := warmedProbeFixture(t, HTTP2ProbeTimeout(timeout))
			f.server.holdRequests(true)
			f.server.ignorePings.Store(true)
			long := f.startCalls(1, 30*time.Second)
			f.waitHeld(t, 1)

			for range 3 {
				require.Error(t, callH2Within(f.out, 20*time.Millisecond), "a request that runs out of time")
			}

			require.Never(t, func() bool { return f.server.pings.Load() > 0 }, 500*time.Millisecond, time.Millisecond,
				"the connection is not sent a PING")
			assert.NoError(t, old.Context().Err(), "and it is not closed")
			assert.True(t, old.IsActive())
			f.server.ignorePings.Store(false)
			f.server.holdRequests(false)
			f.server.answerHeld()
			assert.NoError(t, <-long, "so the request that was waiting on it is answered")
			assert.EqualValues(t, 1, f.server.accepted.Load())
		})
	}
}

// probeClosedCount reads the probe counter from root. The pool updates gauges
// that a snapshot reads without synchronizing with them, so it is only called
// once the transport has stopped.
func probeClosedCount(t *testing.T, root *metrics.Root) int64 {
	t.Helper()
	for _, c := range root.Snapshot().Counters {
		if strings.HasSuffix(c.Name, "_probe_closed_connections_total") {
			return c.Value
		}
	}
	t.Fatal("the probe counter is not registered")
	return 0
}

func (f *drainFixture) stop(t *testing.T) {
	t.Helper()
	require.NoError(t, f.out.Stop())
	require.NoError(t, f.tr.Stop())
}

// Connections closed because they did not answer are counted.
func TestH2ProbeCountsTheConnectionsItCloses(t *testing.T) {
	setH2ProbeTimings(t, 200*time.Millisecond, 50*time.Millisecond)
	root := metrics.New()
	f, old := warmedProbeFixture(t, Meter(root.Scope()), ServiceName("test-svc"))
	f.server.mute(0)

	require.Eventually(t, func() bool {
		_ = callH2Within(f.out, 20*time.Millisecond)
		return old.Context().Err() != nil
	}, 10*time.Second, 10*time.Millisecond)
	f.stop(t)

	assert.EqualValues(t, 1, probeClosedCount(t, root))
}

// A probe that is answered closes nothing, so it is not counted.
func TestH2ProbeDoesNotCountAConnectionThatAnswers(t *testing.T) {
	setH2ProbeTimings(t, 200*time.Millisecond, 50*time.Millisecond)
	root := metrics.New()
	f, old := warmedProbeFixture(t, Meter(root.Scope()), ServiceName("test-svc"))
	f.server.holdRequests(true)

	require.Error(t, callH2Within(f.out, 20*time.Millisecond))
	f.waitPings(t, 1)
	require.Eventually(t, old.TryStartProbe, 5*time.Second, time.Millisecond, "the probe has ended")
	require.NoError(t, old.Context().Err(), "with the connection kept")
	f.stop(t)

	assert.Zero(t, probeClosedCount(t, root))
}

// observedHungListener is a listener that accepts connections and does
// nothing with them, but notices when they are closed.
type observedHungListener struct {
	addr     string
	accepted atomic.Int32
	closed   atomic.Int32
}

func startObservedHungListener(t *testing.T) *observedHungListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	l := &observedHungListener{addr: ln.Addr().String()}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.accepted.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go func() {
				_, _ = io.Copy(io.Discard, c)
				l.closed.Add(1)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return l
}

// firstHungDial dials hung for its first dial and real for every one after.
func firstHungDial(hung, real string) func(ctx context.Context, network, _ string) (net.Conn, error) {
	var n atomic.Int32
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		addr := real
		if n.Add(1) == 1 {
			addr = hung
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
}

// A connection is used as soon as it is dialed, so one to a server that accepts
// connections and never serves them takes requests, and the first one times
// out. That is what has the connection probed and closed, so that the peer is
// not stuck on it.
func TestH2ProbeReplacesAFirstConnectionThatNeverAnswers(t *testing.T) {
	setH2ProbeTimings(t, 200*time.Millisecond, time.Second)
	server := newH2TestServer(nil)
	defer server.Close()
	hung := startObservedHungListener(t)
	realAddr := strings.TrimPrefix(server.URL, "http://")
	tr := NewTransport(DialContext(firstHungDial(hung.addr, realAddr)))
	out := tr.NewSingleOutbound("http://"+realAddr, UseHTTP2())
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())
	defer func() {
		assert.NoError(t, out.Stop())
		assert.NoError(t, tr.Stop())
	}()

	require.Error(t, callH2Within(out, 100*time.Millisecond), "the connection that never answers times the request out")

	require.Eventually(t, func() bool { return hung.closed.Load() == 1 }, 5*time.Second, time.Millisecond,
		"and is closed when it does not answer the probe")
	start := time.Now()
	require.NoError(t, callH2Within(out, 5*time.Second), "the next request gets a connection that works")
	assert.Less(t, time.Since(start), 2*time.Second)
}

// The probe ends with its connection: if the connection is removed while the
// PING is outstanding, nothing is done to it, and a later probe may start.
func TestH2ProbeEndsWithItsConnection(t *testing.T) {
	setH2ProbeTimings(t, time.Hour, time.Hour)
	f, old := warmedProbeFixture(t)
	f.server.holdRequests(true)
	f.server.ignorePings.Store(true)
	require.Error(t, callH2Within(f.out, 20*time.Millisecond))
	f.waitPings(t, 1)

	old.Cancel()

	require.Eventually(t, old.TryStartProbe, 5*time.Second, time.Millisecond,
		"the probe ends when its connection does, rather than at its timeout")
}

// An eviction because of a probe is logged, with the peer.
func TestH2ProbeLogsTheEviction(t *testing.T) {
	setH2ProbeTimings(t, 100*time.Millisecond, time.Second)
	core, logs := observer.New(zap.WarnLevel)
	f, old := warmedProbeFixture(t, Logger(zap.New(core)))
	f.server.mute(0)

	require.Error(t, callH2Within(f.out, 50*time.Millisecond))

	require.Eventually(t, func() bool { return old.Context().Err() != nil }, 5*time.Second, time.Millisecond)
	entries := logs.FilterMessageSnippet("did not answer a PING").All()
	require.Len(t, entries, 1)
	assert.Equal(t, f.server.addr(), entries[0].ContextMap()["peer"])
	assert.Equal(t, "http2: closing connection that did not answer a PING after a request on it timed out", entries[0].Message)
}

// A pool that has no logger has the connection closed all the same.
func TestProbeH2ConnWithAPoolThatHasNoLogger(t *testing.T) {
	setH2ProbeTimings(t, 100*time.Millisecond, time.Second)
	f, old := warmedProbeFixture(t)
	f.server.mute(0)
	pool := connpool.NewPool(context.Background(), func() connpool.Config { return connpool.Config{} },
		func(context.Context) (*http2.ClientConn, error) { return nil, errors.New("not used") }, nil, "peer", nil)
	t.Cleanup(pool.Stop)

	probeH2Conn(pool, old, defaultH2ProbeTimeout)

	require.Eventually(t, func() bool { return old.Context().Err() != nil }, 5*time.Second, time.Millisecond)
	assert.Equal(t, connpool.StateDraining, old.GetState())
}

// probeH2Conn works with a connection that has no pool, and so no logger, to
// tell the outcome to.
func TestProbeH2ConnWithoutAPool(t *testing.T) {
	setH2ProbeTimings(t, 100*time.Millisecond, time.Second)
	f, old := warmedProbeFixture(t)
	f.server.mute(0)

	probeH2Conn(nil, old, defaultH2ProbeTimeout)

	require.Eventually(t, func() bool { return old.Context().Err() != nil }, 5*time.Second, time.Millisecond)
	assert.Equal(t, connpool.StateDraining, old.GetState())
	assert.False(t, old.IsReady())
}
