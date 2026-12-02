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
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/transport/internal/connpool"
	"golang.org/x/net/http2"
)

// h2PoolSize returns the number of connections in the HTTP/2 pool of the
// transport's only peer, or 0 before the first request.
func h2PoolSize(tr *Transport) int {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	for _, p := range tr.peers {
		if pool := p.loadH2Pool(); pool != nil {
			return len(pool.LoadConns())
		}
	}
	return 0
}

// h2PoolOf returns the HTTP/2 pool of the transport's only peer.
func h2PoolOf(tr *Transport) *connpool.Pool[*http2.ClientConn] {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	for _, p := range tr.peers {
		return p.loadH2Pool()
	}
	return nil
}

// callH2 makes one request through out and returns its error.
func callH2(out *Outbound) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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

// loadH2 runs callers goroutines making requests through out until stop is
// closed, and returns how many requests failed once they have all returned.
func loadH2(out *Outbound, callers int, stop <-chan struct{}) (wait func() int64) {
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
				if callH2(out) != nil {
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

// h2ScaleUpOptions make a handful of concurrent requests enough to ask the pool
// for more connections: a connection is worth 1 stream (4 x (0.5 - 0.1)), more
// are wanted at 2, and the pool may hold 8.
func h2ScaleUpOptions(dial func(ctx context.Context, network, addr string) (net.Conn, error)) []TransportOption {
	return []TransportOption{
		MaxConcurrentStreams(4),
		ScaleUpThreshold(0.5),
		ScaleDownGap(0.1),
		MinConnections(1),
		MaxConnections(8),
		DialContext(dial),
	}
}

// pumpedH2Streams is how many requests the tests make the pool's connection
// look to have in flight to ask for more connections, and pumpedH2Dials how many
// that asks the pool to dial: 40 requests need 40 connections at one stream
// each, the pool has one, and it has room for 7 more.
const (
	pumpedH2Streams = 40
	pumpedH2Dials   = 7
)

// startH2ScaleUp starts an outbound whose first connection is dialed normally
// and whose later dials go through dial, and returns it with its connection.
func startH2ScaleUp(t *testing.T, handler http.HandlerFunc, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*Transport, *Outbound, *connpool.Wrapper[*http2.ClientConn]) {
	t.Helper()
	server := newH2CServer(handler, nil)
	t.Cleanup(server.Close)
	var dials atomic.Int32
	tr := NewTransport(h2ScaleUpOptions(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) > 1 {
			return dial(ctx, network, addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})...)
	out := tr.NewSingleOutbound("http://"+strings.TrimPrefix(server.URL, "http://"), UseHTTP2())
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())
	t.Cleanup(func() {
		assert.NoError(t, out.Stop())
		assert.NoError(t, tr.Stop())
	})

	require.NoError(t, callH2(out), "the first request dials the first connection")
	require.Equal(t, 1, h2PoolSize(tr))
	return tr, out, h2PoolOf(tr).LoadConns()[0]
}

// pumpStreams makes w look as if n more requests were in flight on it, which is
// all that the scale-up decision reads, and returns a function that takes them
// away again.
func pumpStreams(w *connpool.Wrapper[*http2.ClientConn], n int) (undo func()) {
	for range n {
		w.IncStreamCount()
	}
	return func() {
		for range n {
			w.DecStreamCount()
		}
	}
}

func okAfter(d time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(d)
		w.WriteHeader(http.StatusOK)
	}
}

// While the destination refuses new connections, a load that wants more of
// them must not dial on every request: it dials one round of connections, backs
// off, and keeps serving from the connection it has. When the destination
// accepts connections again the pool grows.
func TestH2ScaleUpBacksOffFromRefusedConnections(t *testing.T) {
	var dials atomic.Int32
	var refuse atomic.Bool
	tr, out, first := startH2ScaleUp(t, okAfter(5*time.Millisecond), func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		if refuse.Load() {
			return nil, errors.New("connection refused")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	pool := h2PoolOf(tr)

	refuse.Store(true)
	defer pumpStreams(first, pumpedH2Streams)()
	pool.TryScaleUp(first)
	require.Eventually(t, func() bool { return dials.Load() >= pumpedH2Dials }, 5*time.Second, time.Millisecond,
		"the load asks for as many connections as the pool has room for")

	// Requests now find the pool over its threshold on every call. They do not
	// dial: the round of refused dials has started a backoff.
	stop := make(chan struct{})
	wait := loadH2(out, 16, stop)
	time.Sleep(300 * time.Millisecond)
	assert.EqualValues(t, pumpedH2Dials, dials.Load(), "one round of refused dials, then a backoff, not one dial per request")
	assert.Equal(t, 1, h2PoolSize(tr))

	refuse.Store(false)
	assert.Eventually(t, func() bool { return h2PoolSize(tr) > 1 }, 10*time.Second, 10*time.Millisecond,
		"the pool must grow once the backoff ends and dials work again")
	close(stop)
	assert.Zero(t, wait(), "every request is served by the connection the pool has, whatever the dials do")
}

// A load that is several connections over what the pool can carry is answered
// with connections dialed at once, not one at a time. Every dial here is held
// until the test lets it go, so none can have finished by the time all seven
// have started: dialed one after another, the second would not start until the
// first had finished.
func TestH2ScaleUpDialsInParallelSizedByLoad(t *testing.T) {
	gate := make(chan struct{})
	var inFlight atomic.Int32
	tr, _, first := startH2ScaleUp(t, okAfter(0), func(ctx context.Context, network, addr string) (net.Conn, error) {
		inFlight.Add(1)
		defer inFlight.Add(-1)
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	pool := h2PoolOf(tr)
	var released sync.Once
	release := func() { released.Do(func() { close(gate) }) }
	defer release()

	defer pumpStreams(first, pumpedH2Streams)()
	pool.TryScaleUp(first)

	require.Eventually(t, func() bool { return inFlight.Load() == pumpedH2Dials }, 5*time.Second, time.Millisecond,
		"the dials must run at once, as many as the pool has room for")
	assert.Equal(t, 1, h2PoolSize(tr), "nothing is added before its dial finishes")

	release()
	require.Eventually(t, func() bool { return h2PoolSize(tr) == 1+pumpedH2Dials }, 5*time.Second, time.Millisecond)
}
