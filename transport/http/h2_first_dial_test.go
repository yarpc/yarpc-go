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
	"math/rand"
	"net"
	"net/http"
	"runtime"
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
	"go.uber.org/yarpc/yarpcerrors"
	"golang.org/x/net/http2"
)

// gatedDialer is a dial function whose dials wait for the test to let them go,
// so the test, not the clock, decides when a dial finishes.
type gatedDialer struct {
	dials atomic.Int32
	gate  chan struct{}
	once  sync.Once
	// fail makes the dials that are let go fail.
	fail atomic.Bool
}

func newGatedDialer() *gatedDialer { return &gatedDialer{gate: make(chan struct{})} }

// release lets the dials that are waiting, and every later one, go.
func (d *gatedDialer) release() { d.once.Do(func() { close(d.gate) }) }

func (d *gatedDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.dials.Add(1)
	select {
	case <-d.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if d.fail.Load() {
		return nil, errors.New("test: dial failed")
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

// firstDialFixture is a cold HTTP/2 peer that dials through a gatedDialer.
type firstDialFixture struct {
	url  string
	d    *gatedDialer
	tr   *Transport
	peer *httpPeer
}

func newFirstDialFixture(t *testing.T, topts ...TransportOption) *firstDialFixture {
	t.Helper()
	server := newH2TestServer(nil)
	t.Cleanup(server.Close)

	d := newGatedDialer()
	t.Cleanup(d.release)
	tr := NewTransport(append([]TransportOption{DialContext(d.dial)}, topts...)...)
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })

	addr := strings.TrimPrefix(server.URL, "http://")
	p := newPeer(addr, tr)
	t.Cleanup(func() {
		if pool := p.loadH2Pool(); pool != nil {
			pool.Stop()
		}
	})
	return &firstDialFixture{url: server.URL, d: d, tr: tr, peer: p}
}

// get makes a request through sender and returns its error.
func (f *firstDialFixture) get(t *testing.T, s sender) error {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, f.url, nil)
	require.NoError(t, err)
	res, err := s.Do(req)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// waitForDials waits until the dialer has been called n times.
func (f *firstDialFixture) waitForDials(t *testing.T, n int32) {
	t.Helper()
	require.Eventually(t, func() bool { return f.d.dials.Load() >= n }, 5*time.Second, time.Millisecond)
}

// callH2Senders runs h2Sender from n goroutines at once, each with a context
// that ends after timeout (none if it is zero), and returns what each saw.
func (f *firstDialFixture) callH2Senders(n int, timeout time.Duration) (senders []sender, errs []error, took []time.Duration) {
	senders = make([]sender, n)
	errs = make([]error, n)
	took = make([]time.Duration, n)
	start := make(chan struct{})
	var ready, wg sync.WaitGroup
	for i := range n {
		ready.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			ready.Done()
			<-start
			t0 := time.Now()
			senders[i], errs[i] = f.peer.h2Sender(ctx)
			took[i] = time.Since(t0)
		}()
	}
	ready.Wait()
	close(start)
	wg.Wait()
	return senders, errs, took
}

// Requests that need the first connection wait for it only as long as their
// own deadlines allow, however long the dial takes.
func TestH2FirstDialWaitersHonourTheirOwnDeadline(t *testing.T) {
	f := newFirstDialFixture(t)

	_, errs, took := f.callH2Senders(8, 50*time.Millisecond)

	for i := range errs {
		assert.ErrorIs(t, errs[i], context.DeadlineExceeded)
		assert.Less(t, took[i], 2*time.Second, "a request must return when its deadline passes, not when the dial finishes")
	}
	assert.EqualValues(t, 1, f.d.dials.Load(), "one dial is shared, not one per request")
}

// The dial that requests gave up on goes on, and serves the next request.
func TestH2FirstDialOutlivesTheRequestsThatStartedIt(t *testing.T) {
	f := newFirstDialFixture(t)
	_, errs, _ := f.callH2Senders(4, 20*time.Millisecond)
	for _, err := range errs {
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	require.EqualValues(t, 1, f.d.dials.Load())

	f.d.release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := f.peer.h2Sender(ctx)

	require.NoError(t, err)
	assert.NoError(t, f.get(t, s))
	assert.EqualValues(t, 1, f.d.dials.Load(), "the dial the first requests left behind served the next one")
	assert.Nil(t, f.peer.h2Dialing.Load(), "a finished dial is not kept")
	assert.Len(t, f.peer.loadH2Pool().LoadConns(), 1)
}

func TestH2FirstDialIsSharedByConcurrentRequests(t *testing.T) {
	f := newFirstDialFixture(t)
	time.AfterFunc(100*time.Millisecond, f.d.release)

	senders, errs, _ := f.callH2Senders(32, 0)

	for i := range errs {
		require.NoError(t, errs[i])
		assert.NoError(t, f.get(t, senders[i]))
	}
	assert.EqualValues(t, 1, f.d.dials.Load())
	assert.Len(t, f.peer.loadH2Pool().LoadConns(), 1)
}

// A failed dial fails the requests that were waiting for it together, and the
// next request to need a connection dials again.
func TestH2FirstDialFailureReachesEveryWaiterAndTheNextRequestRetries(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.fail.Store(true)
	time.AfterFunc(100*time.Millisecond, f.d.release)

	_, errs, _ := f.callH2Senders(16, 0)

	for _, err := range errs {
		assert.EqualError(t, err, "test: dial failed")
	}
	assert.EqualValues(t, 1, f.d.dials.Load(), "the waiters share one dial, and so one failure")
	assert.Nil(t, f.peer.h2Dialing.Load())
	assert.Empty(t, f.peer.loadH2Pool().LoadConns())

	f.d.fail.Store(false)
	s, err := f.peer.h2Sender(context.Background())
	require.NoError(t, err)
	assert.NoError(t, f.get(t, s))
	assert.EqualValues(t, 2, f.d.dials.Load(), "the next request dials afresh")
}

// A failure is not remembered: while the destination keeps refusing, every
// request that needs a connection dials once, and fails.
func TestH2FirstDialFailureIsNotRemembered(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.fail.Store(true)
	f.d.release()

	for i := range 5 {
		_, err := f.peer.h2Sender(context.Background())
		assert.EqualError(t, err, "test: dial failed")
		assert.EqualValues(t, i+1, f.d.dials.Load())
	}
}

// When no connection is active but the pool has one that is draining, the next
// request dials, as it did before.
func TestH2FirstDialReplacesAConnectionThatIsDraining(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.release()
	s, err := f.peer.h2Sender(context.Background())
	require.NoError(t, err)
	require.NoError(t, f.get(t, s))
	pool := f.peer.loadH2Pool()
	first := pool.LoadConns()[0]
	require.True(t, first.TransitionState(connpool.StateActive, connpool.StateDraining))

	s, err = f.peer.h2Sender(context.Background())

	require.NoError(t, err)
	assert.NoError(t, f.get(t, s))
	assert.EqualValues(t, 2, f.d.dials.Load())
	assert.NotSame(t, first, pool.PickConn())
}

// A dial that starts after another request has added a connection does not
// dial a second one.
func TestH2FirstDialSkipsTheDialWhenAConnectionAppeared(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.release()
	pool, err := f.peer.createH2Pool()
	require.NoError(t, err)
	_, err = pool.AddConn()
	require.NoError(t, err)
	require.EqualValues(t, 1, f.d.dials.Load())

	dial := &h2Dial{done: make(chan struct{})}
	f.peer.h2Dialing.Store(dial)
	f.peer.dialFirstH2Conn(pool, dial)

	select {
	case <-dial.done:
	default:
		t.Fatal("the dial was not marked finished")
	}
	assert.NoError(t, dial.err)
	assert.EqualValues(t, 1, f.d.dials.Load(), "no second connection is dialed")
	assert.Nil(t, f.peer.h2Dialing.Load())
}

func TestH2FirstDialCreatesOnePoolForConcurrentRequests(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.release()

	pools := make([]*connpool.Pool[*http2.ClientConn], 32)
	var wg sync.WaitGroup
	for i := range pools {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := f.peer.createH2Pool()
			assert.NoError(t, err)
			pools[i] = p
		}()
	}
	wg.Wait()

	for _, p := range pools {
		assert.Same(t, pools[0], p)
	}
}

// Releasing the peer while its first dial is running fails the requests that
// are waiting for it, as released, and the dial goroutine ends.
func TestH2FirstDialReleasedPeerFailsWaiters(t *testing.T) {
	f := newFirstDialFixture(t)
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() {
			_, err := f.peer.h2Sender(context.Background())
			errs <- err
		}()
	}
	f.waitForDials(t, 1)

	f.peer.Release()

	for range cap(errs) {
		select {
		case err := <-errs:
			assert.ErrorIs(t, err, errH2PeerReleased)
		case <-time.After(10 * time.Second):
			t.Fatal("a request kept waiting for a dial of a peer that was released")
		}
	}
	assert.Nil(t, f.peer.h2Dialing.Load())
}

// A request that is waiting for the first dial when its peer is released is
// told so: Unavailable, caused by errH2PeerReleased, which is what keeps the
// outbound from marking the released peer disconnected.
func TestH2PeerSenderTellsAWaiterThatItsPeerWasReleased(t *testing.T) {
	f := newFirstDialFixture(t)
	req, err := http.NewRequest(http.MethodGet, f.url, nil)
	require.NoError(t, err)
	errc := make(chan error, 1)
	go func() {
		_, err := (&h2PeerSender{peer: f.peer}).Do(req)
		errc <- err
	}()
	f.waitForDials(t, 1)

	f.peer.Release()

	select {
	case err := <-errc:
		require.Error(t, err)
		assert.Equal(t, yarpcerrors.CodeUnavailable, yarpcerrors.FromError(err).Code())
		assert.ErrorIs(t, err, errH2PeerReleased)
	case <-time.After(10 * time.Second):
		t.Fatal("a request kept waiting for a dial of a peer that was released")
	}
}

// If the transport is stopping when the pool ends the first dial, the requests
// that were waiting for it are told that.
func TestH2FirstDialTransportStopFailsWaitersAsStopping(t *testing.T) {
	f := newFirstDialFixture(t)
	f.tr.lock.Lock()
	f.tr.peers[peerKey{identifier: f.peer.addr}] = f.peer
	f.tr.lock.Unlock()
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() {
			_, err := f.peer.h2Sender(context.Background())
			errs <- err
		}()
	}
	f.waitForDials(t, 1)

	f.tr.stopPeerH2Pools()

	for range cap(errs) {
		select {
		case err := <-errs:
			assert.ErrorIs(t, err, errH2TransportStopping)
		case <-time.After(10 * time.Second):
			t.Fatal("a request kept waiting for a dial after the transport stopped its pools")
		}
	}
}

// A request whose own deadline passes while it waits for the first dial gets an
// Unavailable error that is caused by the context error, not one that only
// mentions it, so callers can tell the two apart.
func TestH2PeerSenderKeepsTheContextErrorOfAWaiter(t *testing.T) {
	f := newFirstDialFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	require.NoError(t, err)

	_, err = (&h2PeerSender{peer: f.peer}).Do(req)

	require.Error(t, err)
	assert.Equal(t, yarpcerrors.CodeUnavailable, yarpcerrors.FromError(err).Code())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// The lock around pool creation is for creating the pool only: a request on a
// peer that already has its pool does not wait for it.
func TestH2SenderOnAPeerWithAPoolNeverTakesThePoolCreationLock(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.release()
	s, err := f.peer.h2Sender(context.Background())
	require.NoError(t, err)
	require.NoError(t, f.get(t, s))

	f.peer.h2PoolMu.Lock()
	defer f.peer.h2PoolMu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := f.peer.h2Sender(context.Background())
		done <- err
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a request on a peer that has a pool waited for the lock that creates pools")
	}
}

// The pool a peer creates is an HTTP/2 pool: its log lines say so, it learns of
// each connection as it is added, and it can ask a connection how many streams
// are open.
func TestH2FirstDialCreatesAPoolWiredForHTTP2(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.release()
	s, err := f.peer.h2Sender(context.Background())
	require.NoError(t, err)
	require.NoError(t, f.get(t, s))

	pool := f.peer.loadH2Pool()
	require.NotNil(t, pool)
	assert.Equal(t, "http2", pool.LogPrefix)
	assert.NotNil(t, pool.OnConnAdded)
	require.NotNil(t, pool.StreamState)
	active, pending, ok := pool.StreamState(pool.LoadConns()[0].Conn)
	assert.True(t, ok, "an open connection reports its streams")
	assert.Zero(t, active)
	assert.Zero(t, pending)
}

// The scaling monitor starts once the first connection exists, and its first
// pass fills the pool to its minimum at once, without waiting for requests to
// ask for it.
func TestH2FirstDialStartsTheScalingMonitor(t *testing.T) {
	f := newFirstDialFixture(t, MinConnections(3), MaxConnections(3))
	f.d.release()

	_, err := f.peer.h2Sender(context.Background())
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(f.peer.loadH2Pool().LoadConns()) == 3 }, 5*time.Second, time.Millisecond)
	assert.EqualValues(t, 3, f.d.dials.Load())
}

// A release that lands while the pool is being published must not leave a
// running pool behind: Release itself has nothing to stop yet, so the creator
// stops it. The window is a few microseconds wide, so the two run against each
// other with a random delay until the pool has been seen to land in it, or
// until there are enough tries to say it was not stopped.
func TestH2FirstDialPoolCreatedAsThePeerIsReleasedIsStopped(t *testing.T) {
	f := newFirstDialFixture(t)
	f.d.release()
	deadline := time.Now().Add(10 * time.Second)

	for i := 0; i < 40000 && time.Now().Before(deadline); i++ {
		p := newPeer(strings.TrimPrefix(f.url, "http://"), f.tr)
		spins := rand.Intn(300)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = p.createH2Pool()
		}()
		go func() {
			defer wg.Done()
			<-start
			for range spins {
				runtime.Gosched()
			}
			p.Release()
		}()
		close(start)
		wg.Wait()

		pool := p.loadH2Pool()
		if pool == nil {
			continue
		}
		stopped := make(chan struct{})
		go func() { pool.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			pool.Stop()
			t.Fatalf("iteration %d: the peer was released, and its pool is still running", i)
		}
	}
}

func callOutbound(out *Outbound, timeout time.Duration) error {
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
	return res.Body.Close()
}

// Through the Outbound, a request on a cold peer whose dial is slow comes back
// as a client timeout when its deadline passes.
func TestH2FirstDialOutboundCallReturnsAtItsDeadline(t *testing.T) {
	server := newH2TestServer(nil)
	t.Cleanup(server.Close)
	d := newGatedDialer()
	t.Cleanup(d.release)
	tr := NewTransport(DialContext(d.dial))
	out := tr.NewSingleOutbound("http://"+strings.TrimPrefix(server.URL, "http://"), UseHTTP2())
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())
	t.Cleanup(func() {
		assert.NoError(t, out.Stop())
		assert.NoError(t, tr.Stop())
	})

	start := time.Now()
	err := callOutbound(out, 50*time.Millisecond)

	require.Error(t, err)
	assert.Equal(t, yarpcerrors.CodeDeadlineExceeded, yarpcerrors.FromError(err).Code())
	assert.Less(t, time.Since(start), 2*time.Second)

	d.release()
	require.Eventually(t, func() bool { return callOutbound(out, 5*time.Second) == nil }, 10*time.Second, 10*time.Millisecond,
		"the dial that was left running connects the peer")
	assert.EqualValues(t, 1, d.dials.Load())
}

// Stopping the outbound and transport while a request is waiting for the first
// dial ends the wait, and leaves no goroutine behind (the package's leak check
// would fail the run).
func TestH2FirstDialStopWhileDialing(t *testing.T) {
	server := newH2TestServer(nil)
	t.Cleanup(server.Close)
	d := newGatedDialer() // never released
	tr := NewTransport(DialContext(d.dial))
	out := tr.NewSingleOutbound("http://"+strings.TrimPrefix(server.URL, "http://"), UseHTTP2())
	require.NoError(t, tr.Start())
	require.NoError(t, out.Start())

	result := make(chan error, 1)
	go func() { result <- callOutbound(out, time.Minute) }()
	require.Eventually(t, func() bool { return d.dials.Load() == 1 }, 5*time.Second, time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		assert.NoError(t, out.Stop())
		assert.NoError(t, tr.Stop())
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stopping waited for the dial")
	}
	select {
	case err := <-result:
		assert.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the request kept waiting after the transport stopped")
	}
}
