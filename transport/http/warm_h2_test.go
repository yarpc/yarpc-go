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
	"fmt"
	"net"
	"net/http"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/api/peer"
	peerchooser "go.uber.org/yarpc/peer"
	"go.uber.org/yarpc/peer/hostport"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/yarpc/yarpcconfig"
	"go.uber.org/yarpc/yarpcerrors"
	"golang.org/x/net/http2"
)

// scriptedDest is where a transport's dials go. A test can take it down, which
// makes the dials fail, or hold them, and it counts them.
type scriptedDest struct {
	target string
	dials  atomic.Int32
	down   atomic.Bool

	mu   sync.Mutex
	gate chan struct{}
}

func newScriptedDest(target string) *scriptedDest { return &scriptedDest{target: target} }

// dialContext is a transport's DialContext option. The address it is asked for
// is not used: the dial goes to target.
func (d *scriptedDest) dialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	d.dials.Add(1)
	d.mu.Lock()
	gate := d.gate
	d.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if d.down.Load() {
		return nil, errTestDial
	}
	return (&net.Dialer{}).DialContext(ctx, network, d.target)
}

// hold makes the dials from now on wait until open.
func (d *scriptedDest) hold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate = make(chan struct{})
}

func (d *scriptedDest) open() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gate != nil {
		close(d.gate)
		d.gate = nil
	}
}

// peerFor returns the transport's peer for addr.
func peerFor(t *testing.T, tr *Transport, addr string) *httpPeer {
	t.Helper()
	tr.lock.Lock()
	defer tr.lock.Unlock()
	for _, p := range tr.peers {
		if p.addr == addr {
			return p
		}
	}
	t.Fatalf("the transport has no peer for %s", addr)
	return nil
}

func retainedPeerCount(tr *Transport) int {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	return len(tr.peers)
}

func awaitPool(t *testing.T, p *httpPeer) *connpool.Pool[*http2.ClientConn] {
	t.Helper()
	require.Eventually(t, func() bool { return p.loadH2Pool() != nil }, 5*time.Second, time.Millisecond,
		"the peer's HTTP/2 pool was not created")
	return p.loadH2Pool()
}

func awaitReadyConns(t *testing.T, pool *connpool.Pool[*http2.ClientConn], n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		ready := 0
		for _, c := range pool.LoadConns() {
			if c.IsReady() {
				ready++
			}
		}
		return ready == n
	}, 5*time.Second, time.Millisecond, "the pool did not get %d ready connections", n)
}

func startOutbound(t *testing.T, out *Outbound) {
	t.Helper()
	require.NoError(t, out.Start())
	t.Cleanup(func() { assert.NoError(t, out.Stop()) })
}

// getVia sends a GET for url through p's HTTP/2 sender, as an outbound does.
func getVia(ctx context.Context, p *httpPeer, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&h2PeerSender{peer: p}).Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func stopWithin(t *testing.T, tr *Transport, d time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- tr.Stop() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(d):
		t.Fatal("Transport.Stop did not return")
	}
}

// neverHappens waits for d, and fails if cond becomes true meanwhile.
func neverHappens(t *testing.T, cond func() bool, d time.Duration, msg string) {
	t.Helper()
	assert.Never(t, cond, d, 5*time.Millisecond, msg)
}

// --- which peers are warmed ---

type otherPeerTransport struct{}

func (otherPeerTransport) RetainPeer(peer.Identifier, peer.Subscriber) (peer.Peer, error) {
	return nil, nil
}
func (otherPeerTransport) ReleasePeer(peer.Identifier, peer.Subscriber) error { return nil }

func TestWarmingPeerTransport(t *testing.T) {
	tr := NewTransport()

	t.Run("an outbound that does not use HTTP/2 retains its peers as it did", func(t *testing.T) {
		dialer := tr.NewDialer()
		assert.Same(t, tr, warmingPeerTransport(tr, false))
		assert.Same(t, dialer, warmingPeerTransport(dialer, false))
	})

	t.Run("an outbound that uses HTTP/2 has the Transport wrapped by a Dialer that marks its peers", func(t *testing.T) {
		got, ok := warmingPeerTransport(tr, true).(*Dialer)

		require.True(t, ok)
		assert.Same(t, tr, got.trans)
		assert.True(t, got.options.warmH2)
		assert.Nil(t, got.connectionScope, "it retains the peers of the Transport itself")
	})

	t.Run("a Dialer is copied, with its options and its scope, and is left as it was", func(t *testing.T) {
		override := ClientConnectionPoolConfig{MinConnections: 4}
		scoped := tr.NewDialer(OutboundConnectionPool(override)).WithConnectionIsolation()

		got, ok := warmingPeerTransport(scoped, true).(*Dialer)

		require.True(t, ok)
		assert.NotSame(t, scoped, got)
		assert.True(t, got.options.warmH2)
		assert.False(t, scoped.options.warmH2, "the Dialer the caller holds is not marked")
		assert.Same(t, scoped.trans, got.trans)
		assert.Same(t, scoped.connectionScope, got.connectionScope, "it retains the same peers")
		assert.Same(t, scoped.options.connPoolOverride, got.options.connPoolOverride, "and with the same options")
	})

	t.Run("another peer.Transport is left alone", func(t *testing.T) {
		other := otherPeerTransport{}
		assert.Equal(t, other, warmingPeerTransport(other, true))
	})
}

func TestNewSingleOutboundAppliesOptionsOnce(t *testing.T) {
	tr := NewTransport()
	var seen []*Outbound
	out := tr.NewSingleOutbound("http://127.0.0.1:1234", func(o *Outbound) {
		require.False(t, o.IsRunning())
		seen = append(seen, o)
	})
	require.Len(t, seen, 1)
	assert.Same(t, out, seen[0])
}

// The marked transport retains, and releases, the peers the Transport does.
func TestWarmingPeerTransportSharesItsPeersWithTheTransport(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	id := testIdentifier{s.addr()}
	warm := warmingPeerTransport(tr, true)

	viaWarm, err := warm.RetainPeer(id, idSubscriber{1})
	require.NoError(t, err)
	viaTransport, err := tr.RetainPeer(id, idSubscriber{2})
	require.NoError(t, err)

	assert.Same(t, viaWarm, viaTransport)
	assert.Equal(t, 1, retainedPeerCount(tr))
	require.NoError(t, warm.ReleasePeer(id, idSubscriber{1}))
	assert.Equal(t, 1, retainedPeerCount(tr), "the other subscriber still holds the peer")
	require.NoError(t, tr.ReleasePeer(id, idSubscriber{2}))
	assert.Zero(t, retainedPeerCount(tr))
}

// --- warming ---

// An outbound that uses HTTP/2 has its peer dialed once the transport is running,
// before any request, and nothing is dialed before that.
func TestHTTP2OutboundWarmsItsPeerOnceTheTransportIsRunning(t *testing.T) {
	s := newRawH2Server(t)
	tr := NewTransport()
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())
	startOutbound(t, out) // retains the peer, with the transport not running
	p := peerFor(t, tr, s.addr())

	neverHappens(t, func() bool { return s.accepted.Load() > 0 || p.loadH2Pool() != nil }, 100*time.Millisecond,
		"nothing is dialed before the transport is running")

	require.NoError(t, tr.Start())

	pool := awaitPool(t, p)
	awaitReadyConns(t, pool, 1)
	assert.EqualValues(t, 1, s.accepted.Load())
	assert.Zero(t, s.requests.Load(), "no request was sent: the connection answered a ping")
}

// Nothing waits for a transport to start on behalf of the peers it will warm:
// Start warms them. A transport that is built and never started, as in the
// tests of a service that builds its dispatcher and does not start it, then has
// no goroutine for goleak to find.
func TestWarmLeavesNoGoroutineWaitingForTheTransportToStart(t *testing.T) {
	s := newRawH2Server(t)
	tr := NewTransport()
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())
	startOutbound(t, out)
	p := peerFor(t, tr, s.addr())
	require.True(t, p.h2WarmRequested.Load(), "the peer is to be warmed")

	neverHappens(t, func() bool { return strings.Contains(goroutineStacks(), ").warmH2Pool(") }, 100*time.Millisecond,
		"no goroutine waits to warm the peer")

	require.NoError(t, tr.Start())
	awaitReadyConns(t, awaitPool(t, p), 1)
}

// Peers retained before, while and after the transport starts are all warmed,
// each once.
func TestWarmCoversPeersWhateverTheirTimingAgainstTheTransportStart(t *testing.T) {
	const peers = 16
	s := newRawH2Server(t)
	for round := range 10 {
		d := newScriptedDest(s.addr())
		tr := NewTransport(DialContext(d.dialContext))
		outs := make([]*Outbound, peers)
		for i := range outs {
			// The dial goes to the destination whatever the address.
			outs[i] = tr.NewSingleOutbound(fmt.Sprintf("http://127.0.0.1:%d", 20000+i), UseHTTP2())
		}

		var wg sync.WaitGroup
		wg.Add(peers + 1)
		go func() {
			defer wg.Done()
			assert.NoError(t, tr.Start())
		}()
		for _, out := range outs {
			go func() {
				defer wg.Done()
				assert.NoError(t, out.Start())
			}()
		}
		wg.Wait()

		require.Eventually(t, func() bool { return d.dials.Load() >= peers }, 5*time.Second, time.Millisecond,
			"round %d: a peer was not warmed", round)
		neverHappens(t, func() bool { return d.dials.Load() > peers }, 20*time.Millisecond,
			"a peer is warmed once")
		for _, out := range outs {
			assert.NoError(t, out.Stop())
		}
		stopWithin(t, tr, 5*time.Second)
	}
}

func goroutineStacks() string {
	var stacks bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	return stacks.String()
}

func TestHTTP2OutboundWarmsItsPeerWhenTheTransportIsAlreadyRunning(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())

	startOutbound(t, out)

	p := peerFor(t, tr, s.addr())
	awaitReadyConns(t, awaitPool(t, p), 1)
	assert.EqualValues(t, 1, s.accepted.Load())
}

func TestHTTP1OutboundDoesNotWarmItsPeer(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	out := tr.NewSingleOutbound(s.url())

	startOutbound(t, out)

	p := peerFor(t, tr, s.addr())
	neverHappens(t, func() bool { return s.accepted.Load() > 0 || p.loadH2Pool() != nil }, 200*time.Millisecond,
		"an HTTP/1 outbound sends its peer no HTTP/2")
}

// A peer is shared by the outbounds that dial its address, in whatever order
// they retain it. One that uses HTTP/2 is enough for it to be warmed.
func TestPeerSharedWithAnHTTP1OutboundIsWarmed(t *testing.T) {
	for name, http2First := range map[string]bool{"HTTP/2 outbound first": true, "HTTP/1 outbound first": false} {
		t.Run(name, func(t *testing.T) {
			s := newRawH2Server(t)
			d := newScriptedDest(s.addr())
			tr := startedTransport(t, DialContext(d.dialContext))
			h1Out := tr.NewSingleOutbound(s.url())
			h2Out := tr.NewSingleOutbound(s.url(), UseHTTP2())

			if http2First {
				startOutbound(t, h2Out)
				startOutbound(t, h1Out)
			} else {
				startOutbound(t, h1Out)
				startOutbound(t, h2Out)
			}

			assert.Equal(t, 1, retainedPeerCount(tr), "the outbounds share the peer")
			p := peerFor(t, tr, s.addr())
			awaitReadyConns(t, awaitPool(t, p), 1)
			neverHappens(t, func() bool { return d.dials.Load() > 1 }, 100*time.Millisecond, "the peer is warmed once")
		})
	}
}

func TestPeerRetainedByTwoHTTP2OutboundsIsWarmedOnce(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := startedTransport(t, DialContext(d.dialContext))

	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))
	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))

	awaitReadyConns(t, awaitPool(t, peerFor(t, tr, s.addr())), 1)
	neverHappens(t, func() bool { return d.dials.Load() > 1 }, 100*time.Millisecond, "one dial for the peer")
}

// An outbound built on a chooser by hand retains its peers through a
// peer.Transport that this package does not see an outbound behind, so its
// peers are dialed by the first request, as they always were.
func TestOutboundBuiltOnAChooserByHandIsNotWarmed(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	chooser := peerchooser.NewSingle(hostport.PeerIdentifier(s.addr()), tr)
	out := tr.NewOutbound(chooser, UseHTTP2(), URLTemplate(s.url()))

	startOutbound(t, out)

	p := peerFor(t, tr, s.addr())
	neverHappens(t, func() bool { return s.accepted.Load() > 0 || p.loadH2Pool() != nil }, 200*time.Millisecond,
		"nothing asked for a connection")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, getVia(ctx, p, s.url()+"/"))
	assert.EqualValues(t, 1, s.accepted.Load(), "the first request dialed")
}

func TestWarmFloorFollowsThePoolConfig(t *testing.T) {
	tests := []struct {
		name string
		opts []TransportOption
		want int
	}{
		{name: "the default floor is one connection", want: 1},
		{name: "MinConnections", opts: []TransportOption{MinConnections(3)}, want: 3},
		{name: "scaling off keeps one", opts: []TransportOption{WithDynamicConnectionScaling(false), MinConnections(3)}, want: 1},
		{name: "more than are dialed at once", opts: []TransportOption{MinConnections(6)}, want: 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newRawH2Server(t)
			d := newScriptedDest(s.addr())
			tr := startedTransport(t, append(tt.opts, DialContext(d.dialContext))...)

			startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))

			p := peerFor(t, tr, s.addr())
			awaitReadyConns(t, awaitPool(t, p), tt.want)
			neverHappens(t, func() bool { return int(d.dials.Load()) > tt.want }, 100*time.Millisecond,
				"it dials what the floor needs, once")
			assert.Equal(t, tt.want, int(d.dials.Load()))
		})
	}
}

// The pool settings of an outbound's own Dialer apply to the peer that is
// warmed: the warm-up retains the peer through a copy of it.
func TestWarmUsesThePoolSettingsOfTheOutboundsDialer(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := startedTransport(t, DialContext(d.dialContext))
	dialer := tr.NewDialer(OutboundConnectionPool(ClientConnectionPoolConfig{MinConnections: 2})).WithConnectionIsolation()

	startOutbound(t, tr.newSingleOutbound(s.url(), dialer, UseHTTP2()))

	p := peerFor(t, tr, s.addr())
	awaitReadyConns(t, awaitPool(t, p), 2)
	assert.EqualValues(t, 2, d.dials.Load())
	assert.Same(t, dialer.connectionScope, peerKeyScope(t, tr, p), "the isolated peer is the Dialer's own")
}

func peerKeyScope(t *testing.T, tr *Transport, p *httpPeer) *connectionScope {
	t.Helper()
	tr.lock.Lock()
	defer tr.lock.Unlock()
	for key, candidate := range tr.peers {
		if candidate == p {
			return key.connectionScope
		}
	}
	t.Fatal("the peer is not in the transport")
	return nil
}

func TestWarmThroughConfig(t *testing.T) {
	tests := []struct {
		name     string
		outbound func(s *rawH2Server) map[string]interface{}
		want     int
	}{
		{
			name:     "a url",
			outbound: func(s *rawH2Server) map[string]interface{} { return map[string]interface{}{"url": s.url()} },
			want:     1,
		},
		{
			name:     "a peer",
			outbound: func(s *rawH2Server) map[string]interface{} { return map[string]interface{}{"peer": s.addr()} },
			want:     1,
		},
		{
			name: "a url with a connection pool of its own",
			outbound: func(s *rawH2Server) map[string]interface{} {
				return map[string]interface{}{
					"url":                  s.url(),
					"clientConnectionPool": map[string]interface{}{"minConnections": 2},
				}
			},
			want: 2,
		},
		{
			name: "a peer with a connection pool of its own",
			outbound: func(s *rawH2Server) map[string]interface{} {
				return map[string]interface{}{
					"peer":                 s.addr(),
					"clientConnectionPool": map[string]interface{}{"minConnections": 2},
				}
			},
			want: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newRawH2Server(t)
			configurator := yarpcconfig.New()
			calls := make(map[*Outbound]int)
			require.NoError(t, configurator.RegisterTransport(TransportSpec(OutboundOption(func(o *Outbound) {
				require.False(t, o.IsRunning())
				calls[o]++
				UseHTTP2()(o)
			}))))
			cfg, err := configurator.LoadConfig("foo", map[string]interface{}{
				"outbounds": map[string]interface{}{
					"myservice": map[string]interface{}{TransportName: tt.outbound(s)},
				},
			})
			require.NoError(t, err)
			out, ok := cfg.Outbounds["myservice"].Unary.(*Outbound)
			require.True(t, ok)
			require.Equal(t, 1, calls[out])
			for _, count := range calls {
				require.Equal(t, 1, count)
			}
			tr := out.transport
			require.NoError(t, tr.Start())
			t.Cleanup(func() { assert.NoError(t, tr.Stop()) })

			startOutbound(t, out)

			p := peerFor(t, tr, s.addr())
			awaitReadyConns(t, awaitPool(t, p), tt.want)
			assert.EqualValues(t, tt.want, s.accepted.Load())
		})
	}
}

func TestWarmThroughConfigWithoutHTTP2DoesNotWarm(t *testing.T) {
	s := newRawH2Server(t)
	configurator := yarpcconfig.New()
	require.NoError(t, configurator.RegisterTransport(TransportSpec()))
	cfg, err := configurator.LoadConfig("foo", map[string]interface{}{
		"outbounds": map[string]interface{}{
			"myservice": map[string]interface{}{TransportName: map[string]interface{}{"url": s.url()}},
		},
	})
	require.NoError(t, err)
	out := cfg.Outbounds["myservice"].Unary.(*Outbound)
	tr := out.transport
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })

	startOutbound(t, out)

	p := peerFor(t, tr, s.addr())
	neverHappens(t, func() bool { return s.accepted.Load() > 0 || p.loadH2Pool() != nil }, 200*time.Millisecond, "not warmed")
}

// --- what the warm-up leaves for the first request ---

func TestFirstRequestOnAWarmPeerFindsAReadyConnection(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := startedTransport(t, DialContext(d.dialContext))
	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))
	p := peerFor(t, tr, s.addr())
	pool := awaitPool(t, p)
	awaitReadyConns(t, pool, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, getVia(ctx, p, s.url()+"/"))

	assert.EqualValues(t, 1, d.dials.Load(), "the request used the connection the warm-up dialed")
	assert.EqualValues(t, 1, s.accepted.Load())
	assert.EqualValues(t, 1, s.requests.Load())
}

// The ping the warm-up's connection is sent at once does not hold up the first
// request: it is sent on the connection all the same, as a request is on any
// connection that is not ready yet.
func TestFirstRequestDoesNotWaitForTheWarmConnectionsPing(t *testing.T) {
	s := newRawH2Server(t)
	s.holdPings()
	d := newScriptedDest(s.addr())
	tr := startedTransport(t, DialContext(d.dialContext))
	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))
	p := peerFor(t, tr, s.addr())
	pool := awaitPool(t, p)
	require.Eventually(t, func() bool { return s.pings.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the warm connection is pinged as soon as it is dialed")
	require.Len(t, pool.LoadConns(), 1)
	require.False(t, pool.LoadConns()[0].IsReady(), "and it has not been answered")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, getVia(ctx, p, s.url()+"/"))

	assert.EqualValues(t, 1, d.dials.Load(), "the request used the connection the warm-up dialed")
	assert.EqualValues(t, 1, s.requests.Load())
}

// A request that arrives while the warm-up's dial is running waits for that
// dial, as every request that finds the pool without a connection does.
func TestRequestDuringTheWarmDialWaitsForIt(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	d.hold()
	t.Cleanup(d.open)
	tr := startedTransport(t, DialContext(d.dialContext))
	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))
	require.Eventually(t, func() bool { return d.dials.Load() == 1 }, 5*time.Second, time.Millisecond, "the warm-up's dial")
	p := peerFor(t, tr, s.addr())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- getVia(ctx, p, s.url()+"/") }()

	neverHappens(t, func() bool { return len(done) > 0 || d.dials.Load() > 1 }, 100*time.Millisecond,
		"the request waits, and does not dial a connection of its own")
	d.open()

	require.NoError(t, <-done)
	assert.EqualValues(t, 1, d.dials.Load())
	assert.EqualValues(t, 1, s.accepted.Load())
}

// A destination that is down when the transport starts costs nothing: the
// warm-up's dial is not retried, no backoff is left behind, and the first
// request dials as it would have without it.
func TestWarmDialFailureIsNeitherRetriedNorRemembered(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	d.down.Store(true)
	tr := startedTransport(t, DialContext(d.dialContext))

	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))

	p := peerFor(t, tr, s.addr())
	require.Eventually(t, func() bool { return d.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	pool := awaitPool(t, p)
	neverHappens(t, func() bool { return d.dials.Load() > 1 }, 300*time.Millisecond, "a failed warm-up is not retried")
	assert.Empty(t, pool.LoadConns())

	d.down.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, getVia(ctx, p, s.url()+"/"), "the request dials at once: there is no backoff to wait out")
	assert.EqualValues(t, 2, d.dials.Load())
}

// A peer is warmed once, however many outbounds retain it. Once the first
// warm-up's dial has failed, the pool is empty and warming it again would dial
// again, so that a second outbound must not ask.
func TestPeerRetainedAfterAFailedWarmUpIsNotWarmedAgain(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	d.down.Store(true)
	tr := startedTransport(t, DialContext(d.dialContext))

	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))
	require.Eventually(t, func() bool { return d.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	pool := awaitPool(t, peerFor(t, tr, s.addr()))
	neverHappens(t, func() bool { return d.dials.Load() > 1 }, 100*time.Millisecond, "the first warm-up is not retried")
	require.Empty(t, pool.LoadConns())

	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))

	neverHappens(t, func() bool { return d.dials.Load() > 1 }, 300*time.Millisecond,
		"the peer was asked to be warmed once already: a second outbound does not warm it again")
}

// Requests that are the first use of a cold peer, at the same time, share the
// pool the first of them creates.
func TestConcurrentFirstUsesOfAColdPeerCreateOnePool(t *testing.T) {
	tr := startedTransport(t)
	const users = 16
	for round := 0; round < 200; round++ {
		p := newPeer("127.0.0.1:1", tr)
		pools := make([]*connpool.Pool[*http2.ClientConn], users)
		var ready, wg sync.WaitGroup
		ready.Add(1)
		for i := range pools {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ready.Wait()
				pools[i], _ = p.h2PoolForUse()
			}()
		}
		ready.Done()
		wg.Wait()

		for _, pool := range pools {
			if pool != pools[0] {
				p.Release()
				t.Fatalf("round %d: the first uses of a cold peer created more than one pool", round)
			}
		}
		p.Release()
		pools[0].Wait()
	}
}

// Creating a peer's pool dials nothing. Its connections are dialed when it is
// warmed or asked for one, and its scaling monitor, whose first pass fills the
// pool to its floor, is started with the pool's first connection: started
// sooner, it would dial the first connection itself, racing the warm-up's dial
// and counting a failure of it, which the warm-up does not.
func TestCreatingThePoolDialsNothingByItself(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := startedTransport(t, DialContext(d.dialContext))
	p := newPeer(s.addr(), tr)
	t.Cleanup(func() {
		p.Release()
		if pool := p.loadH2Pool(); pool != nil {
			pool.Wait()
		}
	})

	pool, err := p.h2PoolForUse()

	require.NoError(t, err)
	neverHappens(t, func() bool { return d.dials.Load() > 0 }, 200*time.Millisecond, "an empty pool dials nothing by itself")
	assert.Empty(t, pool.LoadConns())
}

// After a failed warm-up the pool is not special: a request that dials and
// fails starts the backoff, and the requests that follow do not dial.
func TestWarmDialFailureIsFollowedByTheUsualRules(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	d.down.Store(true)
	tr := startedTransport(t, DialContext(d.dialContext))
	startOutbound(t, tr.NewSingleOutbound(s.url(), UseHTTP2()))
	p := peerFor(t, tr, s.addr())
	require.Eventually(t, func() bool { return d.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	awaitPool(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	failedAt := time.Now()
	err := getVia(ctx, p, s.url()+"/")
	require.Error(t, err)
	assert.Equal(t, yarpcerrors.CodeUnavailable, yarpcerrors.FromError(err).Code())
	assert.ErrorContains(t, err, "dialing again in")
	dials := d.dials.Load()

	// The backoff lasts at least 160ms. A machine so slow that these requests
	// come after it is over is not what the test is about, so then they are
	// not asserted on.
	for range 3 {
		require.Error(t, getVia(ctx, p, s.url()+"/"))
		if time.Since(failedAt) > 100*time.Millisecond {
			return
		}
		assert.Equal(t, dials, d.dials.Load(), "no request dials while the pool backs off")
	}
}

func TestWarmCountsThePeerInTheDedicatedTransportsGauge(t *testing.T) {
	root := metrics.New()
	s := newRawH2Server(t)
	tr := startedTransport(t, Meter(root.Scope()), ServiceName("test-svc"))
	gauge := func() int64 { return scrapeGauge(t, root, "http2_peer_dedicated_transports") }
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())
	require.Zero(t, gauge())

	startOutbound(t, out)

	require.Eventually(t, func() bool { return gauge() == 1 }, 5*time.Second, time.Millisecond,
		"the peer holds a connection, whether or not a request used it")
	require.NoError(t, out.Stop())
	require.Eventually(t, func() bool { return gauge() == 0 }, 5*time.Second, time.Millisecond, "releasing the peer uncounts it")
}

// --- lifecycle ---

func TestWarmIsAbandonedWhenThePeerIsReleasedBeforeTheTransportRuns(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := NewTransport(DialContext(d.dialContext))
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())
	require.NoError(t, out.Start())
	p := peerFor(t, tr, s.addr())
	require.NoError(t, out.Stop())

	require.NoError(t, tr.Start())

	neverHappens(t, func() bool { return d.dials.Load() > 0 || p.loadH2Pool() != nil }, 150*time.Millisecond,
		"a released peer is not warmed")
	stopWithin(t, tr, 5*time.Second)
}

func TestWarmIsAbandonedWhenTheTransportIsStoppedWithoutRunning(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := NewTransport(DialContext(d.dialContext))
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())
	require.NoError(t, out.Start())
	p := peerFor(t, tr, s.addr())

	stopWithin(t, tr, 5*time.Second)

	neverHappens(t, func() bool { return d.dials.Load() > 0 || p.loadH2Pool() != nil }, 150*time.Millisecond,
		"a transport that never ran warms nothing")
	require.NoError(t, out.Stop())
}

// Releasing the peer while the warm-up's dial is still running cancels the
// dial, and the transport stops without waiting for it.
func TestReleasingThePeerDuringTheWarmDialCancelsIt(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	d.hold()
	t.Cleanup(d.open)
	tr := startedTransport(t, DialContext(d.dialContext))
	out := tr.NewSingleOutbound(s.url(), UseHTTP2())
	startOutbound(t, out)
	require.Eventually(t, func() bool { return d.dials.Load() == 1 }, 5*time.Second, time.Millisecond)

	require.NoError(t, out.Stop())
	stopWithin(t, tr, 5*time.Second)

	assert.Zero(t, s.accepted.Load(), "the dial was abandoned")
}

// A peer that already has its connection is not dialed again by the warm-up.
func TestWarmOfAPeerThatHasItsConnectionDoesNothing(t *testing.T) {
	s := newRawH2Server(t)
	d := newScriptedDest(s.addr())
	tr := startedTransport(t, DialContext(d.dialContext))
	p := newPeer(s.addr(), tr)
	t.Cleanup(func() {
		p.Release()
		if pool := p.loadH2Pool(); pool != nil {
			pool.Wait()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, getVia(ctx, p, s.url()+"/"))
	require.EqualValues(t, 1, d.dials.Load())

	p.warmH2()
	p.warmH2() // asking again does not start another

	neverHappens(t, func() bool { return d.dials.Load() > 1 }, 150*time.Millisecond, "the pool is at its floor")
}
