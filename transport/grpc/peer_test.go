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

package grpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/api/backoff"
	"go.uber.org/yarpc/api/peer"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/internal/integrationtest"
	"go.uber.org/yarpc/internal/yarpctest"
	"go.uber.org/yarpc/peer/abstractpeer"
	"go.uber.org/yarpc/peer/hostport"
	"go.uber.org/yarpc/peer/roundrobin"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/yarpc/yarpcerrors"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	grpcbackoff "google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

var spec = integrationtest.TransportSpec{
	Identify: hostport.Identify,
	NewServerTransport: func(t *testing.T, addr string) peer.Transport {
		return NewTransport(BackoffStrategy(backoff.None))
	},
	NewClientTransport: func(t *testing.T) peer.Transport {
		return NewTransport(BackoffStrategy(backoff.None))
	},
	NewUnaryOutbound: func(x peer.Transport, peerChooser peer.Chooser) transport.UnaryOutbound {
		return x.(*Transport).NewOutbound(peerChooser)
	},
	NewInbound: func(t peer.Transport, address string) transport.Inbound {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			panic(err.Error())
		}
		return t.(*Transport).NewInbound(listener)
	},
	Addr: func(_ peer.Transport, inbound transport.Inbound) string {
		return yarpctest.ZeroAddrToHostPort(inbound.(*Inbound).listener.Addr())
	},
}

func TestPeerWithRoundRobin(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	permanent, permanentAddr := spec.NewServer(t, "127.0.0.1:0")
	defer permanent.Stop()

	temporary, temporaryAddr := spec.NewServer(t, "127.0.0.1:0")
	defer temporary.Stop()

	// Construct a client with a bank of peers. We will keep one running all
	// the time. We'll shut one down temporarily.
	// The round robin peer list should only choose peers that have
	// successfully connected.
	client, c := spec.NewClient(t, []string{
		permanentAddr,
		temporaryAddr,
	})
	defer client.Stop()

	integrationtest.Blast(ctx, t, c)

	// Shut down one task in the peer list.
	require.NoError(t, temporary.Stop())

	// One of these requests may fail since one of the peers has gone down but
	// the gRPC transport will not know until a request is attempted.
	integrationtest.Call(ctx, c)
	integrationtest.Call(ctx, c)
	// All subsequent should succeed since the peer should be removed on
	// connection fail.
	integrationtest.Blast(ctx, t, c)

	// Restore the server on the temporary port.
	restored, _ := spec.NewServer(t, temporaryAddr)
	defer restored.Stop()
	integrationtest.Blast(ctx, t, c)
}

func TestPeerIntegration(t *testing.T) {
	t.Skip("Skipping due to test flakiness")
	spec.Test(t)
}

func TestReconnectionCalledForIDLE(t *testing.T) {
	logger := zaptest.NewLogger(t)

	grpcTransport := NewTransport(Logger(logger))
	require.NoError(t, grpcTransport.Start())

	chooser := roundrobin.New(grpcTransport, roundrobin.Logger(logger))
	outbound := grpcTransport.NewOutbound(chooser)
	require.NoError(t, outbound.Start())

	permanent, permanentAddr := spec.NewServer(t, "127.0.0.1:0")
	defer permanent.Stop()

	temporary, temporaryAddr := spec.NewServer(t, "127.0.0.1:0")
	defer temporary.Stop()

	require.NoError(t, chooser.Update(peer.ListUpdates{
		Additions: []peer.Identifier{
			hostport.Identify(permanentAddr),
			hostport.Identify(temporaryAddr),
		},
	}))

	dispatcher := integrationtest.CreateAndStartClientDispatcher(t, outbound)
	defer dispatcher.Stop()

	rawClient := raw.New(dispatcher.ClientConfig(integrationtest.ServiceName))

	makeBlastCall(t, rawClient, 1*time.Second)

	// Shut down one service.
	require.NoError(t, temporary.Stop())

	waitForPeerStatus(t, chooser, temporaryAddr, peer.Unavailable, 2*time.Second)
	makeBlastCall(t, rawClient, 1*time.Second)

	// Restore the server on the temporary port.
	restored, _ := spec.NewServer(t, temporaryAddr)
	defer restored.Stop()

	waitForPeerStatus(t, chooser, temporaryAddr, peer.Available, 2*time.Second)
	makeBlastCall(t, rawClient, 1*time.Second)
}

func waitForPeerStatus(t *testing.T, peerList *roundrobin.List, peerAddr string, status peer.ConnectionStatus, wait time.Duration) {
	peerAvailable := make(chan struct{})
	go func() {
		for {
			for _, p := range peerList.Peers() {
				if p.Identifier() == peerAddr {
					if p.Status().ConnectionStatus == status {
						close(peerAvailable)
						return
					}
				}
			}

			time.Sleep(10 * time.Millisecond)
		}
	}()

	select {
	case <-time.After(wait):
		t.Fatal("failed waiting to connect to peer")
	case <-peerAvailable:
		return
	}
}

func makeBlastCall(t *testing.T, rawClient raw.Client, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	integrationtest.Blast(ctx, t, rawClient)
}

// --- pool unit test helpers ---

const testConnPoolServiceName = "test-svc"

// peerForPool builds a grpcPeer with a connpool.Pool wired up for pool/
// monitor unit tests, mirroring newPeer's wiring. Start(0, false) is used so
// no connection is dialed and no scaling monitor runs automatically -- tests
// add connections explicitly via p.pool.AddConn(), which dials through
// dialTestClientConn (no real server required). meter may be nil to leave
// metrics disabled.
func peerForPool(t *testing.T, cfg connpool.Config, meter *metrics.Scope) *grpcPeer {
	t.Helper()
	return peerForPoolOnTransport(t, NewTransport(), cfg, meter)
}

// peerForPoolOnTransport is peerForPool for a caller-supplied Transport, e.g.
// one with a live pool provider. The transport must be fixed up front: the
// per-connection goroutine reads p.t, so it cannot be reassigned afterwards.
func peerForPoolOnTransport(t *testing.T, tr *Transport, cfg connpool.Config, meter *metrics.Scope) *grpcPeer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	p := &grpcPeer{
		Peer:        abstractpeer.NewPeer(abstractpeer.PeerIdentifier("127.0.0.1:1"), tr),
		t:           tr,
		ctx:         ctx,
		cancel:      cancel,
		startupPool: cfg,
		// A channel that is not ready is retired at its deadline. Tests that
		// close channels as they finish must not see that happen, so unless a
		// test is about the deadline it is far off.
		notReadyTimeout: time.Hour,
	}
	p.lastValidLivePool.Store(cfg)
	dial := func(context.Context) (*grpc.ClientConn, error) {
		return dialTestClientConn(t), nil
	}
	m := connpool.NewMetrics(connpool.MetricsParams{
		Meter:       meter,
		Logger:      tr.options.logger,
		ServiceName: testConnPoolServiceName,
		Transport:   "grpc",
	})
	p.pool = connpool.NewPool(p.ctx, p.livePoolCfg, dial, tr.options.logger, p.HostPort(), connpool.NewReporter(m))
	p.pool.LogPrefix = "grpc"
	// Always wired, matching real newPeer: Pool.AddConn's connWg.Add(1) is only
	// ever balanced by the goroutine OnConnAdded runs, so any test that calls
	// p.pool.AddConn() needs this set or the pool can never finish tearing down.
	p.pool.OnConnAdded = p.monitorConnWrapper
	p.pool.OnConnReactivated = p.recomputeConnectionStatus
	p.pool.ReadyNow = connReadyNow
	p.pool.ConfirmReady = connReadyNow
	require.NoError(t, p.pool.Start(0, false))
	t.Cleanup(func() {
		p.cancel()
		p.pool.Wait()
	})
	return p
}

// dialTestClientConn returns a real *grpc.ClientConn to a passthrough address.
// No actual network connection is made; the conn is registered for cleanup.
func dialTestClientConn(t *testing.T) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(
		"passthrough:///localhost:0",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// assertConnPoolMetricTags checks every conn_pool_* series on root carries the
// component/service/transport tags the grpc transport has always used. The live
// config rejection counter also has two constant tags of its own.
func assertConnPoolMetricTags(t *testing.T, root *metrics.Root, serviceName string) {
	t.Helper()
	want := map[string]string{
		"component": "yarpc",
		"service":   serviceName,
		"transport": "grpc",
	}
	wantRejected := map[string]string{
		"component": "yarpc",
		"service":   serviceName,
		"transport": "grpc",
		"source":    "objectconfig",
		"outcome":   "rejected",
	}
	samples := scrapePoolMetrics(t, root)
	require.NotEmpty(t, samples)
	for _, s := range samples {
		labels := make(map[string]string, len(s.labels))
		for k, v := range s.labels {
			// The per-band connection gauges carry one extra variable tag.
			if k == "band" && strings.Contains(s.name, "_connections_by_") {
				continue
			}
			labels[k] = v
		}
		if s.name == "conn_pool_live_config_issues_total" {
			assert.Equal(t, wantRejected, labels, "series %s", s.name)
			continue
		}
		assert.Equal(t, want, labels, "series %s", s.name)
	}
}

// --- newPeer wiring ---
//
// The scaling algorithm itself is exhaustively covered by
// transport/internal/connpool's own test suite. The tests below cover only
// what is specific to grpc: that newPeer feeds the pool the right
// configuration, initial connection count and logging identity.

func startTestPeer(t *testing.T, tr *Transport) *grpcPeer {
	t.Helper()
	p, err := tr.newPeer("127.0.0.1:1", emptyDialOpts)
	require.NoError(t, err)
	t.Cleanup(func() {
		p.stop()
		p.wait()
	})
	return p
}

func TestNewPeerWiresEveryConfigFieldToPool(t *testing.T) {
	tr := NewTransport(
		WithDynamicConnectionScaling(true),
		MaxConcurrentStreams(123),
		ScaleUpThreshold(0.6),
		ScaleDownGap(0.2),
		MinConnections(2),
		MaxConnections(7),
		ConnIdleTimeout(3*time.Minute),
		ScalingMonitorInterval(45*time.Second),
	)
	p := startTestPeer(t, tr)

	want := connpool.Config{
		DynamicScalingEnabled:  true,
		MaxConcurrentStreams:   123,
		ScaleUpThreshold:       0.6,
		ScaleDownGap:           0.2,
		MinConnections:         2,
		MaxConnections:         7,
		IdleTimeout:            3 * time.Minute,
		ScalingMonitorInterval: 45 * time.Second,
	}
	assert.Equal(t, want, p.startupPool, "startup snapshot")
	assert.Equal(t, want, p.pool.Config(), "the pool must read its config through livePoolCfg")
}

func TestNewPeerPoolConfigIsLive(t *testing.T) {
	var mu sync.Mutex
	overlay := ClientConnectionPoolConfig{MaxConnections: 9}
	tr := NewTransport(
		MaxConnections(5),
		WithGlobalLiveConnectionPoolProvider(func() ClientConnectionPoolConfig {
			mu.Lock()
			defer mu.Unlock()
			return overlay
		}),
	)
	p := startTestPeer(t, tr)

	assert.Equal(t, 5, p.startupPool.MaxConnections)
	assert.Equal(t, 9, p.pool.Config().MaxConnections, "pool must see the live overlay")

	mu.Lock()
	overlay = ClientConnectionPoolConfig{MaxConnections: 11}
	mu.Unlock()
	assert.Equal(t, 11, p.pool.Config().MaxConnections, "pool must see later live changes")
}

func TestNewPeerInitialConnCount(t *testing.T) {
	tests := []struct {
		name string
		opts []TransportOption
		want int
	}{
		{"scaling off dials one", []TransportOption{WithDynamicConnectionScaling(false), MinConnections(3), MaxConnections(5)}, 1},
		{"scaling on dials minConnections", []TransportOption{WithDynamicConnectionScaling(true), MinConnections(3), MaxConnections(5)}, 3},
		{"scaling on, min equals max", []TransportOption{WithDynamicConnectionScaling(true), MinConnections(4), MaxConnections(4)}, 4},
		{"scaling on, zero min still dials one", []TransportOption{WithDynamicConnectionScaling(true), MinConnections(0), MaxConnections(5)}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := startTestPeer(t, NewTransport(tt.opts...))
			assert.Len(t, p.pool.LoadConns(), tt.want)
		})
	}
}

// TestPoolLogsKeepGRPCPrefixAndPeerField guards the observable log contract
// the grpc scaler has always had: message text prefixed "grpc: " and the
// address under the "peer" field. The pool is configured to emit these via
// LogPrefix and ID in newPeer.
func TestPoolLogsKeepGRPCPrefixAndPeerField(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	tr := NewTransport(
		Logger(zap.New(core)),
		WithDynamicConnectionScaling(true),
		MinConnections(1),
		MaxConnections(5),
	)
	p := startTestPeer(t, tr)

	_, err := p.pool.AddConn()
	require.NoError(t, err)
	_, err = p.pool.AddConn()
	require.NoError(t, err)
	logs.TakeAll()

	// 3 active connections, 0 streams: the pool can drain one.
	p.pool.EvaluateScaling()

	entries := logs.FilterMessage("grpc: scaling down connection pool; marked connection for draining").All()
	require.Len(t, entries, 1, "all logs: %v", logs.All())
	assert.Equal(t, zapcore.InfoLevel, entries[0].Level)
	assert.Equal(t, "127.0.0.1:1", entries[0].ContextMap()["peer"])
}

// --- pickConn / tryScaleUp delegation ---

func TestPickConnDelegatesToPool(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	assert.Nil(t, p.pickConn(), "empty pool returns nil")

	_, err := p.pool.AddConn()
	require.NoError(t, err)
	assert.Same(t, p.pool.PickConn(), p.pickConn())
}

func TestTryScaleUpDelegatesToPool(t *testing.T) {
	cfg := connpool.Config{
		DynamicScalingEnabled: true,
		MaxConcurrentStreams:  1,
		ScaleUpThreshold:      0.5,
		MaxConnections:        2,
	}
	p := peerForPool(t, cfg, nil)
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	w.IncStreamCount()

	p.tryScaleUp(w)

	require.Eventually(t, func() bool {
		return len(p.pool.LoadConns()) == 2
	}, time.Second, time.Millisecond, "tryScaleUp must delegate to pool.TryScaleUp")
}

// --- monitorConnWrapper ---

func TestMonitorConnWrapperCleanup(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)

	w, err := p.pool.AddConn()
	require.NoError(t, err)
	require.Len(t, p.pool.LoadConns(), 1)

	p.cancel()

	select {
	case <-w.StoppedC:
	case <-time.After(2 * time.Second):
		t.Fatal("StoppedC not closed after context cancellation")
	}

	assert.Empty(t, p.pool.LoadConns(), "wrapper should be removed from pool on cleanup")

	done := make(chan struct{})
	go func() { p.pool.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pool did not finish tearing down after monitorConnWrapper exited")
	}
}

// TestMonitorConnWrapperReconnectsIdleConn verifies the Idle -> Connect()
// nudge: a freshly created ClientConn is Idle and, absent the nudge, would
// stay Idle until the first RPC.
func TestMonitorConnWrapperReconnectsIdleConn(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	w, err := p.pool.AddConn()
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return w.Conn.GetState() != connectivity.Idle
	}, 2*time.Second, 5*time.Millisecond, "monitorConnWrapper must call Connect() on an idle connection")
}

// startEmptyServer starts an in-process gRPC server with no services, which is
// enough for a client channel to reach Ready, and returns its address.
func startEmptyServer(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return lis.Addr().String()
}

// dialReadyClientConnErr returns a *grpc.ClientConn that is already Ready. It
// is for dials the pool makes from its own goroutines, which cannot fail the
// test.
func dialReadyClientConnErr(t *testing.T) (*grpc.ClientConn, error) {
	t.Helper()
	cc, err := grpc.NewClient(startEmptyServer(t), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cc.Connect()
	for state := cc.GetState(); state != connectivity.Ready; state = cc.GetState() {
		if !cc.WaitForStateChange(ctx, state) {
			_ = cc.Close()
			return nil, errors.New("channel did not become ready")
		}
	}
	return cc, nil
}

// dialReadyClientConn returns a *grpc.ClientConn that is already Ready.
func dialReadyClientConn(t *testing.T) *grpc.ClientConn {
	t.Helper()
	cc, err := dialReadyClientConnErr(t)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// flakyDest is a destination, in this process, that a test can take down and
// bring back. It makes a channel leave Ready, and come back, on demand: while
// it is down new connections are refused, and takeDown also breaks the ones
// that are open. A channel dialed through it reconnects within milliseconds
// instead of after grpc-go's default backoff of a second.
type flakyDest struct {
	addr string
	down atomic.Bool
	// hang makes a connection attempt to a destination that is down wait for
	// its timeout instead of being refused, so that the channel stays
	// Connecting for connectTimeout before it fails.
	hang atomic.Bool
	// connectTimeout is how long a channel dialed from now on waits for a
	// connection attempt.
	connectTimeout time.Duration

	mu    sync.Mutex
	conns []net.Conn
}

func newFlakyDest(t *testing.T) *flakyDest {
	t.Helper()
	return &flakyDest{addr: startEmptyServer(t), connectTimeout: time.Second}
}

func (d *flakyDest) dialNet(ctx context.Context, _ string) (net.Conn, error) {
	if d.down.Load() {
		if d.hang.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, errors.New("test: destination is down")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", d.addr)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.conns = append(d.conns, c)
	d.mu.Unlock()
	return c, nil
}

// dial is a pool's Dial: a new channel to the destination, not yet connected.
func (d *flakyDest) dial(context.Context) (*grpc.ClientConn, error) {
	return grpc.NewClient(d.addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(d.dialNet),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: grpcbackoff.Config{
				BaseDelay:  10 * time.Millisecond,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   50 * time.Millisecond,
			},
			MinConnectTimeout: d.connectTimeout,
		}))
}

func (d *flakyDest) setDown(down bool) { d.down.Store(down) }

// breakConns closes the connections that are open. A channel on one leaves
// Ready, and reconnects if the destination is up.
func (d *flakyDest) breakConns() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.conns {
		_ = c.Close()
	}
	d.conns = nil
}

// takeDown is a destination that goes away: new connections are refused and the
// open ones are broken.
func (d *flakyDest) takeDown() {
	d.setDown(true)
	d.breakConns()
}

// dialInOrder returns a pool Dial that gives out channels to dests in turn, and
// then to the last one for any more, and the number of dials made.
func dialInOrder(dests ...*flakyDest) (func(context.Context) (*grpc.ClientConn, error), *atomic.Int32) {
	var n atomic.Int32
	return func(ctx context.Context) (*grpc.ClientConn, error) {
		i := int(n.Add(1)) - 1
		if i >= len(dests) {
			i = len(dests) - 1
		}
		return dests[i].dial(ctx)
	}, &n
}

func waitReady(t *testing.T, w *connpool.Wrapper[*grpc.ClientConn]) {
	t.Helper()
	require.Eventually(t, w.IsReady, 5*time.Second, time.Millisecond, "the connection did not become ready")
}

func waitNotReady(t *testing.T, w *connpool.Wrapper[*grpc.ClientConn]) {
	t.Helper()
	require.Eventually(t, func() bool { return !w.IsReady() }, 5*time.Second, time.Millisecond, "the connection did not leave ready")
}

func waitRemoved(t *testing.T, w *connpool.Wrapper[*grpc.ClientConn]) {
	t.Helper()
	select {
	case <-w.StoppedC:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not closed and removed from the pool")
	}
}

func isRemoved(w *connpool.Wrapper[*grpc.ClientConn]) bool {
	select {
	case <-w.StoppedC:
		return true
	default:
		return false
	}
}

// retired reports whether the watcher has retired w, or w is gone.
func retired(w *connpool.Wrapper[*grpc.ClientConn]) bool {
	return w.GetState() == connpool.StateRetiring || isRemoved(w)
}

// scalingCfg is a pool configuration whose floor is min connections.
func scalingCfg(min int) connpool.Config {
	return connpool.Config{
		DynamicScalingEnabled: true,
		MinConnections:        min,
		MaxConnections:        10,
		MaxConcurrentStreams:  100,
		ScaleUpThreshold:      0.8,
		ScaleDownGap:          0.1,
	}
}

// grpc.Dial returns before the channel can serve, so newPeer must hand the pool
// a hook that reports a channel that has not connected as not ready.
func TestNewPeerWiresReadyNow(t *testing.T) {
	p := startTestPeer(t, NewTransport()) // nothing listens at its address

	require.NotNil(t, p.pool.ReadyNow)
	conns := p.pool.LoadConns()
	require.NotEmpty(t, conns)
	assert.False(t, p.pool.ReadyNow(conns[0].Conn), "a channel that cannot connect is not ready")
	assert.True(t, p.pool.ReadyNow(dialReadyClientConn(t)), "a connected channel is ready")
}

// Scale-down asks the channel whether it is ready, since the ready flag is kept
// by its watcher, which can be late, so newPeer must hand the pool a hook that
// does.
func TestNewPeerWiresConfirmReady(t *testing.T) {
	p := startTestPeer(t, NewTransport()) // nothing listens at its address

	require.NotNil(t, p.pool.ConfirmReady)
	conns := p.pool.LoadConns()
	require.NotEmpty(t, conns)
	assert.False(t, p.pool.ConfirmReady(conns[0].Conn), "a channel that cannot connect is not ready")
	assert.True(t, p.pool.ConfirmReady(dialReadyClientConn(t)), "a connected channel is ready")
}

// The pool publishes a connection not ready, and the watcher marks it ready
// once the channel is. The dialer is held back so "not ready yet" is certain
// rather than a race against a fast local connect.
func TestMonitorConnWrapperMarksConnReadyOnceChannelIsReady(t *testing.T) {
	addr := startEmptyServer(t)
	release := make(chan struct{})
	dialer := func(ctx context.Context, addr string) (net.Conn, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	p := peerForPool(t, connpool.Config{}, nil)
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
		return grpc.NewClient(addr,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(dialer))
	}

	w, err := p.pool.AddConn()
	require.NoError(t, err)
	assert.False(t, w.IsReady(), "a channel that has not connected yet must be published not ready")
	assert.False(t, w.EverReady())

	close(release)

	waitReady(t, w)
	assert.True(t, w.EverReady())
}

// A channel that is Ready when it is published never has a deadline.
func TestMonitorConnWrapperLeavesAReadyChannelAlone(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 50 * time.Millisecond
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) { return dialReadyClientConnErr(t) }
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	require.True(t, w.IsReady())

	assert.Never(t, func() bool { return retired(w) }, 300*time.Millisecond, 10*time.Millisecond)
	assert.True(t, w.IsReady())
}

// A channel that becomes ready shows that its destination can be reached, which
// ends the pool's dial backoff, as the failure of one that never connected
// began it.
func TestMonitorConnWrapperChannelBecomingReadyEndsTheDialBackoff(t *testing.T) {
	down, up := newFlakyDest(t), newFlakyDest(t)
	down.setDown(true)
	dial, _ := dialInOrder(down, up)
	p := peerForPool(t, connpool.Config{}, nil)
	p.pool.Dial = dial
	stuck, err := p.pool.AddConn()
	require.NoError(t, err)
	p.pool.MarkFailed(stuck, errors.New("test: the first channel never connected"))
	good, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, good)
	// With nothing left to send calls on, the next call waits for a dial, which
	// it only gets once the backoff is over.
	require.True(t, p.pool.Retire(stuck, errors.New("test: retired")))
	require.True(t, p.pool.Retire(good, errors.New("test: retired")))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	w, err := p.pool.AcquireConn(ctx)

	require.NoError(t, err, "the channel that became ready ended the backoff the other began")
	assert.NotSame(t, stuck, w)
	assert.NotSame(t, good, w)
}

// A channel has twenty seconds, grpc-go's own minimum connect timeout, to become
// ready or to become ready again, unless a test overrides it.
func TestNotReadyTimeoutIsTwentySecondsByDefault(t *testing.T) {
	p := startTestPeer(t, NewTransport())

	assert.Equal(t, 20*time.Second, grpcNotReadyTimeout)
	assert.Zero(t, p.notReadyTimeout, "a peer uses the default unless it is overridden")
}

// --- a channel that never becomes ready ---

// A connection that stays not ready for the timeout is retired, and counts as a
// failed dial, when another connection can take calls.
func TestMonitorConnWrapperEvictsNotReadyConnWhenAnotherCanServe(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 50 * time.Millisecond
	var dials atomic.Int32
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
		if dials.Add(1) == 1 {
			return dialReadyClientConnErr(t)
		}
		return dialTestClientConn(t), nil // nothing listens, so it never becomes ready
	}
	serving, err := p.pool.AddConn()
	require.NoError(t, err)
	stuck, err := p.pool.AddConn()
	require.NoError(t, err)
	require.True(t, serving.IsReady())
	require.False(t, stuck.IsReady())

	waitRemoved(t, stuck)

	conns := p.pool.LoadConns()
	require.Len(t, conns, 1)
	assert.Same(t, serving, conns[0])
	assert.True(t, serving.IsActive())
	assert.NoError(t, serving.Context().Err(), "the serving connection must be left alone")
	assert.EqualValues(t, 2, dials.Load(), "the pool is at its floor without it, so nothing replaces it")
}

// Nothing makes an exception of the only connection: a channel that never
// connects is removed after the timeout, counts as a failed dial, and is
// replaced.
func TestMonitorConnWrapperRetiresNeverReadyChannelEvenWhenItIsTheOnlyConnection(t *testing.T) {
	dest := newFlakyDest(t)
	dest.setDown(true)
	dial, dials := dialInOrder(dest)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 150 * time.Millisecond
	p.pool.Dial = dial
	start := time.Now()
	w, err := p.pool.AddConn()
	require.NoError(t, err)

	waitRemoved(t, w)

	assert.GreaterOrEqual(t, time.Since(start), time.Duration(float64(p.notReadyTimeout)*0.8), "not before its time")
	assert.Equal(t, connpool.StateRetiring, w.GetState())
	assert.False(t, w.EverReady())

	// A failed dial: the pool backs off, and tells callers why, rather than
	// dialing the next channel at once. The failure is recorded before the
	// channel is retired, so the replacement it starts is paced by it.
	assert.Never(t, func() bool { return dials.Load() > 1 }, 60*time.Millisecond, 5*time.Millisecond,
		"the replacement waits for the backoff to be over")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = p.pool.AcquireConn(ctx)
	require.Error(t, err)
	assert.ErrorContains(t, err, "dialing again in")
	assert.ErrorContains(t, err, "grpc channel not ready after")

	// And replaced, once the backoff is over.
	require.Eventually(t, func() bool { return dials.Load() >= 2 }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return len(p.pool.LoadConns()) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.NotSame(t, w, p.pool.LoadConns()[0])
}

// The failure is recorded before the channel is retired, because retiring it
// starts its replacement, which the failure has to pace.
func TestMonitorConnWrapperMarksANeverReadyChannelFailedBeforeRetiringIt(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	dest := newFlakyDest(t)
	dest.setDown(true)
	p := peerForPoolOnTransport(t, NewTransport(Logger(zap.New(core))), connpool.Config{}, nil)
	p.notReadyTimeout = 100 * time.Millisecond
	p.pool.Dial = dest.dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)

	waitRemoved(t, w)

	var order []string
	for _, e := range logs.All() {
		switch e.Message {
		case "grpc: connection failed to connect", "grpc: retiring connection":
			order = append(order, e.Message)
		}
	}
	require.GreaterOrEqual(t, len(order), 2, "all logs: %v", logs.All())
	assert.Equal(t, []string{"grpc: connection failed to connect", "grpc: retiring connection"}, order[:2])
}

// State changes while it is trying to connect do not give it more time. The
// channel stays Connecting for 500ms and then fails: a change in the middle of
// the 1000ms it has. Were the deadline moved by it, the channel would be removed
// after 1500ms.
func TestMonitorConnWrapperNeverReadyDeadlineIsNotMovedByStateChanges(t *testing.T) {
	dest := newFlakyDest(t)
	dest.connectTimeout = 500 * time.Millisecond
	dest.setDown(true)
	dest.hang.Store(true)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 1000 * time.Millisecond
	p.pool.Dial = dest.dial
	start := time.Now()
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	var lastChange atomic.Int64
	go func() {
		state := w.Conn.GetState()
		for w.Conn.WaitForStateChange(w.Context(), state) {
			state = w.Conn.GetState()
			lastChange.Store(int64(time.Since(start)))
		}
	}()

	waitRemoved(t, w)

	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond)
	assert.Less(t, elapsed, 1250*time.Millisecond, "the deadline stays where it was set")
	assert.GreaterOrEqual(t, time.Duration(lastChange.Load()), 400*time.Millisecond, "the channel changed state in the middle of the window")
}

func TestMonitorConnWrapperConnectsAnIdleChannelThatNeverWasReady(t *testing.T) {
	dest := newFlakyDest(t)
	p := peerForPool(t, connpool.Config{}, nil)
	p.pool.Dial = dest.dial

	w, err := p.pool.AddConn()
	require.NoError(t, err)

	waitReady(t, w) // a new channel is Idle, and does not connect until it is told to
}

// --- a channel that was ready and leaves Ready ---

// A short blip is recovered in place: the same channel, in the same wrapper,
// without a replacement being dialed, and the deadline does not outlive it.
func TestMonitorConnWrapperChannelThatLeavesReadyRecoversInPlace(t *testing.T) {
	dest := newFlakyDest(t)
	dial, dials := dialInOrder(dest)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 600 * time.Millisecond
	p.pool.Dial = dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)
	conn := w.Conn

	dest.takeDown()
	waitNotReady(t, w)

	// It is no longer ready, but it is still in the pool, active, and as the only
	// connection it is the one that calls are sent on.
	assert.True(t, w.IsActive())
	assert.True(t, w.EverReady())
	assert.Same(t, w, p.pickConn())
	assert.Equal(t, []*connpool.Wrapper[*grpc.ClientConn]{w}, p.pool.LoadConns())

	dest.setDown(false)
	waitReady(t, w)

	assert.Same(t, conn, w.Conn)
	assert.True(t, w.IsActive())
	assert.EqualValues(t, 1, dials.Load(), "nothing was dialed to replace it")
	// The deadline it had was cleared by recovering: it passes without effect.
	assert.Never(t, func() bool { return retired(w) || !w.IsReady() }, 900*time.Millisecond, 10*time.Millisecond)
}

// A channel that goes Idle is told to connect, as grpc-go does not reconnect it
// by itself; a destination that is up gives a blip too short to see.
func TestMonitorConnWrapperReconnectsAnIdleChannelThatWasReady(t *testing.T) {
	dest := newFlakyDest(t)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 10 * time.Second
	p.pool.Dial = dest.dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)
	conn := w.Conn

	dest.breakConns() // the destination is up: the channel goes Idle, and Connect brings it back

	require.Eventually(t, func() bool {
		return w.Conn.GetState() == connectivity.Ready && w.IsReady() && w.Conn == conn
	}, 5*time.Second, time.Millisecond)
	assert.True(t, w.IsActive())
	assert.False(t, retired(w))
}

// A channel that stays not ready is retired when its deadline passes, without
// counting as a failed dial. Calls already on it finish first, and the pool
// replaces it at once.
func TestMonitorConnWrapperRetiresChannelThatStaysNotReadyWithoutMarkingItFailed(t *testing.T) {
	dest := newFlakyDest(t)
	dial, dials := dialInOrder(dest)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 300 * time.Millisecond
	p.pool.Dial = dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)
	w.IncStreamCount() // a call is running on it

	dest.takeDown()
	waitNotReady(t, w)
	left := time.Now()
	assert.True(t, w.IsActive(), "it stays active while it has time")

	require.Eventually(t, func() bool { return w.GetState() == connpool.StateRetiring }, 5*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(left), time.Duration(float64(p.notReadyTimeout)*0.8), "not before its time")

	// The pool dials its replacement at once. Had the channel been marked
	// failed, the pool would be backing off and would tell callers so instead.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := p.acquireConn(ctx)
	require.NoError(t, err)
	assert.NotSame(t, w, got)
	assert.EqualValues(t, 2, dials.Load())

	// The call that was on it finishes, and then it is closed.
	assert.False(t, isRemoved(w), "a call is still running on it")
	assert.NoError(t, w.Context().Err())
	w.DecStreamCount()
	waitRemoved(t, w)
}

// The deadline is set when the channel leaves Ready, and not moved by what the
// channel does after that. It stays Connecting for 500ms and then fails, in the
// middle of the 1000ms it has; were the deadline moved by that, the channel would
// be retired 1500ms after it left Ready.
func TestMonitorConnWrapperLeftReadyDeadlineIsNotMovedByStateChanges(t *testing.T) {
	dest := newFlakyDest(t)
	dest.connectTimeout = 500 * time.Millisecond
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 1000 * time.Millisecond
	p.pool.Dial = dest.dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)

	dest.hang.Store(true)
	dest.takeDown()
	waitNotReady(t, w)
	left := time.Now()
	var lastChange atomic.Int64
	go func() {
		state := w.Conn.GetState()
		for w.Conn.WaitForStateChange(w.Context(), state) {
			state = w.Conn.GetState()
			lastChange.Store(int64(time.Since(left)))
		}
	}()

	require.Eventually(t, func() bool { return retired(w) }, 5*time.Second, time.Millisecond)

	elapsed := time.Since(left)
	assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond)
	assert.Less(t, elapsed, 1250*time.Millisecond)
	assert.GreaterOrEqual(t, time.Duration(lastChange.Load()), 400*time.Millisecond, "the channel changed state in the middle of the window")
}

// It gets a fresh deadline each time it leaves Ready, and none while it is ready.
func TestMonitorConnWrapperLeavingReadyAgainStartsAFreshDeadline(t *testing.T) {
	dest := newFlakyDest(t)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 500 * time.Millisecond
	p.pool.Dial = dest.dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)

	first := time.Now()
	dest.takeDown()
	waitNotReady(t, w)
	time.Sleep(150 * time.Millisecond)
	dest.setDown(false)
	waitReady(t, w)

	// Wait until the first deadline would have passed.
	time.Sleep(time.Until(first.Add(700 * time.Millisecond)))
	require.False(t, retired(w), "it recovered in time, so the first deadline is gone")

	second := time.Now()
	dest.takeDown()
	waitNotReady(t, w)
	assert.Never(t, func() bool { return retired(w) }, 300*time.Millisecond, 10*time.Millisecond,
		"a deadline left over from the first time would retire it at once")
	require.Eventually(t, func() bool { return retired(w) }, 5*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(second), time.Duration(float64(p.notReadyTimeout)*0.8))
}

// --- which channel that leaves Ready is retired at once ---

// Another connection is ready and the pool has more than its floor: the
// channel is a broken extra, retired at once, and not marked failed.
func TestMonitorConnWrapperRetiresASurplusChannelAtOnce(t *testing.T) {
	destA, destB := newFlakyDest(t), newFlakyDest(t)
	dial, dials := dialInOrder(destA, destB)
	p := peerForPool(t, connpool.Config{}, nil) // the floor is one connection
	p.notReadyTimeout = time.Minute
	p.pool.Dial = dial
	a, err := p.pool.AddConn()
	require.NoError(t, err)
	b, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, a)
	waitReady(t, b)

	destB.takeDown()

	waitRemoved(t, b) // not after a minute
	assert.Equal(t, connpool.StateRetiring, b.GetState())
	assert.True(t, a.IsActive())
	assert.True(t, a.IsReady())
	assert.Equal(t, []*connpool.Wrapper[*grpc.ClientConn]{a}, p.pool.LoadConns())
	assert.EqualValues(t, 2, dials.Load(), "the pool is still at its floor, so nothing is dialed")
	got, err := p.acquireConn(context.Background())
	require.NoError(t, err, "it was not marked failed")
	assert.Same(t, a, got)
}

// A replacement is dialed when retiring the channel takes the pool below its
// floor, which here it does not: the pool has a floor of two, and two connections.
func TestMonitorConnWrapperKeepsAChannelThatLeavesReadyWhenThePoolIsAtItsFloor(t *testing.T) {
	destA, destB := newFlakyDest(t), newFlakyDest(t)
	dial, dials := dialInOrder(destA, destB)
	p := peerForPool(t, scalingCfg(2), nil)
	p.notReadyTimeout = 600 * time.Millisecond
	p.pool.Dial = dial
	a, err := p.pool.AddConn()
	require.NoError(t, err)
	b, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, a)
	waitReady(t, b)

	destB.takeDown()
	waitNotReady(t, b)
	left := time.Now()

	// The other connection is ready, but retiring this one would leave the pool
	// short, so it gets its time.
	assert.Never(t, func() bool { return retired(b) }, 300*time.Millisecond, 10*time.Millisecond)
	assert.True(t, b.IsActive())
	assert.True(t, a.IsReady())
	assert.Same(t, a, p.pickConn(), "calls go to the one that is ready")

	// Then it is retired, without being marked failed, and the pool, now below
	// its floor, dials a replacement at once.
	require.Eventually(t, func() bool { return retired(b) }, 5*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(left), time.Duration(float64(p.notReadyTimeout)*0.8))
	require.Eventually(t, func() bool { return dials.Load() == 3 }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return len(p.pool.LoadConns()) == 2 }, 5*time.Second, time.Millisecond,
		"the retired channel is gone and its replacement is in the pool")
	assert.True(t, slices.Contains(p.pool.LoadConns(), a), "the ready channel is kept")
}

// With nothing else ready, the pool has no other way to serve: the channel is
// kept for its time even though the pool has more than its floor.
func TestMonitorConnWrapperKeepsAChannelThatLeavesReadyWhenNoOtherConnectionIsReady(t *testing.T) {
	downDest, destB := newFlakyDest(t), newFlakyDest(t)
	downDest.setDown(true)
	dial, _ := dialInOrder(downDest, destB)
	p := peerForPool(t, connpool.Config{}, nil) // the floor is one connection
	p.notReadyTimeout = time.Minute
	p.pool.Dial = dial
	_, err := p.pool.AddConn() // never ready
	require.NoError(t, err)
	b, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, b)

	destB.takeDown()
	waitNotReady(t, b)

	assert.Never(t, func() bool { return retired(b) }, 400*time.Millisecond, 10*time.Millisecond)
	assert.True(t, b.IsActive())
	assert.Len(t, p.pool.LoadConns(), 2)
}

// A connection that takes no new calls does not count as another that can serve.
func TestMonitorConnWrapperDoesNotCountDrainingConnAsServing(t *testing.T) {
	destA, destB, downDest := newFlakyDest(t), newFlakyDest(t), newFlakyDest(t)
	downDest.setDown(true)
	dial, _ := dialInOrder(destA, destB, downDest)
	p := peerForPool(t, connpool.Config{}, nil) // the floor is one connection
	p.notReadyTimeout = time.Minute
	p.pool.Dial = dial
	draining, err := p.pool.AddConn()
	require.NoError(t, err)
	b, err := p.pool.AddConn()
	require.NoError(t, err)
	_, err = p.pool.AddConn() // never ready, and active, so the pool has more than its floor
	require.NoError(t, err)
	waitReady(t, draining)
	waitReady(t, b)
	require.True(t, draining.TransitionState(connpool.StateActive, connpool.StateDraining))

	destB.takeDown()
	waitNotReady(t, b)

	assert.Never(t, func() bool { return retired(b) }, 400*time.Millisecond, 10*time.Millisecond,
		"the only other ready connection takes no new calls, so nothing can replace this one")
}

// Every connection leaving Ready together, in a pool whose floor is all of
// them, keeps them all until the timeout, and then they are retired and the
// pool refilled.
func TestMonitorConnWrapperEveryConnectionLeavingReadyStaysUntilTheTimeout(t *testing.T) {
	destA, destB := newFlakyDest(t), newFlakyDest(t)
	dial, dials := dialInOrder(destA, destB)
	p := peerForPool(t, scalingCfg(2), nil)
	p.notReadyTimeout = 600 * time.Millisecond
	p.pool.Dial = dial
	a, err := p.pool.AddConn()
	require.NoError(t, err)
	b, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, a)
	waitReady(t, b)

	destA.takeDown()
	destB.takeDown()
	waitNotReady(t, a)
	waitNotReady(t, b)
	left := time.Now()

	assert.Never(t, func() bool { return retired(a) || retired(b) }, 300*time.Millisecond, 10*time.Millisecond,
		"a pool that is down has nowhere better to send calls")
	assert.True(t, a.IsActive())
	assert.True(t, b.IsActive())
	assert.NotNil(t, p.pickConn(), "calls still have a channel to be sent on")

	require.Eventually(t, func() bool { return retired(a) && retired(b) }, 5*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(left), time.Duration(float64(p.notReadyTimeout)*0.8))

	// Neither was marked failed: both are replaced at once.
	require.Eventually(t, func() bool { return dials.Load() == 4 }, 5*time.Second, time.Millisecond)
}

// A peer going down updates the peer's status while its channels wait: it is
// not Available, and is again once the channel recovers.
func TestMonitorConnWrapperPeerStatusFollowsTheChannelThroughTheGrace(t *testing.T) {
	dest := newFlakyDest(t)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 10 * time.Second
	p.pool.Dial = dest.dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)
	require.Eventually(t, func() bool { return p.Peer.Status().ConnectionStatus == peer.Available }, 5*time.Second, time.Millisecond)

	dest.takeDown()
	waitNotReady(t, w)

	require.Eventually(t, func() bool { return p.Peer.Status().ConnectionStatus != peer.Available }, 5*time.Second, time.Millisecond,
		"a channel that cannot serve does not make the peer available")
	assert.True(t, w.IsActive())

	dest.setDown(false)

	require.Eventually(t, func() bool { return p.Peer.Status().ConnectionStatus == peer.Available }, 5*time.Second, time.Millisecond)
}

// The peer is told that a channel has left Ready before the watcher does
// anything else about it: until it is, the peer's list keeps sending calls to a
// connection that cannot serve them, and each one fails. The watcher is held up
// in its decision whether to retire the connection, by a call that holds the
// lock that serializes retirements, and the status must change all the same.
func TestMonitorConnWrapperTellsThePeerThatAChannelLeftReadyBeforeDecidingOnItsRetirement(t *testing.T) {
	dest := newFlakyDest(t)
	p := peerForPool(t, connpool.Config{}, nil)
	p.notReadyTimeout = 10 * time.Second
	p.pool.Dial = dest.dial
	w, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, w)
	require.Eventually(t, func() bool { return p.Peer.Status().ConnectionStatus == peer.Available }, 5*time.Second, time.Millisecond)

	held, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	go p.pool.RetireIf(w, errors.New("held"), func() bool {
		close(held)
		<-release
		return false
	})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the retirement lock was not taken")
	}

	dest.takeDown()
	waitNotReady(t, w)

	require.Eventually(t, func() bool { return p.Peer.Status().ConnectionStatus != peer.Available }, 5*time.Second, time.Millisecond,
		"the peer was not told while the watcher waited to decide on the retirement")
}

// Evicting a connection can leave the pool below its minimum; it is refilled
// straight away rather than at the next monitor pass.
func TestMonitorConnWrapperRefillsPoolAfterEviction(t *testing.T) {
	p := peerForPool(t, scalingCfg(2), nil)
	p.notReadyTimeout = 50 * time.Millisecond
	var dials atomic.Int32
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
		if dials.Add(1) == 2 {
			return dialTestClientConn(t), nil // the one that never becomes ready
		}
		return dialReadyClientConnErr(t)
	}
	_, err := p.pool.AddConn()
	require.NoError(t, err)
	stuck, err := p.pool.AddConn()
	require.NoError(t, err)

	waitRemoved(t, stuck)

	require.Eventually(t, func() bool {
		conns := p.pool.LoadConns()
		if len(conns) != 2 {
			return false
		}
		for _, c := range conns {
			if !c.IsReady() {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "the pool must be back at its minimum, with working connections")
	assert.EqualValues(t, 3, dials.Load(), "exactly one replacement dial")
}

// --- isSurplus ---

func TestIsSurplus(t *testing.T) {
	type conn struct {
		ready    bool // whether its channel is Ready
		draining bool
	}
	tests := []struct {
		name  string
		cfg   connpool.Config
		conns []conn // the first is the one that left Ready
		want  bool
	}{
		{name: "the only connection", cfg: connpool.Config{}, conns: []conn{{}}, want: false},
		{name: "another is ready and the pool is above its floor", cfg: connpool.Config{}, conns: []conn{{}, {ready: true}}, want: true},
		{name: "another is not ready", cfg: connpool.Config{}, conns: []conn{{}, {}}, want: false},
		{name: "its own channel is ready again, and no other is", cfg: connpool.Config{}, conns: []conn{{ready: true}, {}}, want: false},
		{name: "another is ready but takes no new calls", cfg: connpool.Config{}, conns: []conn{{}, {ready: true, draining: true}}, want: false},
		{name: "another is ready but the pool is at its floor", cfg: scalingCfg(2), conns: []conn{{}, {ready: true}}, want: false},
		{name: "another is ready and the pool is one above its floor", cfg: scalingCfg(2), conns: []conn{{}, {ready: true}, {}}, want: true},
		{name: "only one of several others is ready", cfg: connpool.Config{}, conns: []conn{{}, {}, {ready: true}, {}}, want: true},
		{name: "draining ones are not counted against the floor", cfg: scalingCfg(2), conns: []conn{{}, {ready: true}, {draining: true}}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := peerForPool(t, tt.cfg, nil)
			var next int
			p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
				c := tt.conns[next]
				next++
				if c.ready {
					return dialReadyClientConnErr(t)
				}
				return dialTestClientConn(t), nil
			}
			var wrappers []*connpool.Wrapper[*grpc.ClientConn]
			for _, c := range tt.conns {
				w, err := p.pool.AddConn()
				require.NoError(t, err)
				if c.draining {
					require.True(t, w.TransitionState(connpool.StateActive, connpool.StateDraining))
				}
				wrappers = append(wrappers, w)
			}

			assert.Equal(t, tt.want, p.isSurplus(wrappers[0]))
		})
	}
}

// Another connection is judged by its channel, not by its ready flag, which its
// own watcher may not have cleared yet when a whole peer goes down at once.
func TestIsSurplusJudgesAnotherConnectionByItsChannel(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	var next int
	p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
		next++
		if next == 1 {
			return dialTestClientConn(t), nil
		}
		return dialReadyClientConnErr(t)
	}
	leaving, err := p.pool.AddConn()
	require.NoError(t, err)
	other, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, other)
	require.True(t, p.isSurplus(leaving))

	// Its channel is gone but its watcher has not noticed.
	_ = other.Conn.Close()
	other.SetReady(true)

	assert.False(t, p.isSurplus(leaving))
}

// heldSubscriber blocks in NotifyStatusChanged for as long as hold says so, as a
// peer list does while someone else holds its lock. The watcher of a connection
// that is notifying is held up there, and does not look at its channel again.
type heldSubscriber struct {
	hold    func() bool
	blocked atomic.Int32
	open    chan struct{}
}

func (h *heldSubscriber) NotifyStatusChanged(peer.Identifier) {
	if h.hold() {
		h.blocked.Add(1)
		<-h.open
	}
}

// Scale-down drains a connection because another can serve, and the other is
// judged by its channel: its ready flag is kept by its watcher, which can be
// late, and while it is, the flag says ready for a channel that has already
// left Ready. Draining on its word leaves the peer with the channel that is down
// and the one that is up out of service.
func TestMaybeScaleDownJudgesAnotherConnectionByItsChannel(t *testing.T) {
	p := peerForPool(t, scalingCfg(1), nil)
	destA := newFlakyDest(t)
	destB := &flakyDest{addr: destA.addr, connectTimeout: time.Second}
	dial, _ := dialInOrder(destA, destB)
	p.pool.Dial = dial

	// b's watcher is held up in the notification that follows its marking b
	// ready, so it does not see b's channel leave Ready.
	var b atomic.Pointer[connpool.Wrapper[*grpc.ClientConn]]
	sub := &heldSubscriber{
		hold: func() bool { w := b.Load(); return w != nil && w.IsReady() },
		open: make(chan struct{}),
	}
	p.Peer.Subscribe(sub)
	t.Cleanup(func() { close(sub.open) })

	a, err := p.pool.AddConn()
	require.NoError(t, err)
	waitReady(t, a)
	destB.setDown(true)
	connB, err := p.pool.AddConn()
	require.NoError(t, err)
	require.False(t, connB.IsReady(), "b cannot connect yet")
	b.Store(connB)

	destB.setDown(false)
	require.Eventually(t, func() bool { return sub.blocked.Load() > 0 }, 5*time.Second, time.Millisecond,
		"b's watcher is held up once b is ready")
	destB.takeDown()
	require.Eventually(t, func() bool { return connB.Conn.GetState() != connectivity.Ready }, 5*time.Second, time.Millisecond)
	require.True(t, connB.IsReady(), "b's flag is stale")

	p.pool.MaybeScaleDown()

	assert.Equal(t, connpool.StateActive, a.GetState(),
		"a is the only connection whose channel is Ready, and is not drained for b")
	assert.Same(t, a, p.pool.PickConn())
}

// --- acquireConn ---

func TestAcquireConn(t *testing.T) {
	t.Run("an active connection is returned at once", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		w, err := p.pool.AddConn()
		require.NoError(t, err)

		got, err := p.acquireConn(context.Background())

		require.NoError(t, err)
		assert.Same(t, w, got)
	})

	t.Run("a pool with none waits for the one it dials", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		got, err := p.acquireConn(ctx)

		require.NoError(t, err)
		assert.Equal(t, []*connpool.Wrapper[*grpc.ClientConn]{got}, p.pool.LoadConns())
	})

	t.Run("a deadline that passes while it waits is a deadline exceeded", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		release := make(chan struct{})
		defer close(release)
		p.pool.Dial = func(ctx context.Context) (*grpc.ClientConn, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return dialTestClientConn(t), nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		_, err := p.acquireConn(ctx)

		require.Error(t, err)
		assert.True(t, yarpcerrors.IsDeadlineExceeded(err), "got %v", err)
		assert.Contains(t, err.Error(), "127.0.0.1:1")
	})

	t.Run("a call cancelled while it waits is cancelled", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		release := make(chan struct{})
		defer close(release)
		p.pool.Dial = func(ctx context.Context) (*grpc.ClientConn, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return dialTestClientConn(t), nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()

		_, err := p.acquireConn(ctx)

		require.Error(t, err)
		assert.True(t, yarpcerrors.IsCancelled(err), "got %v", err)
	})

	t.Run("a pool that cannot dial is unavailable", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) { return nil, errors.New("no route to host") }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := p.acquireConn(ctx)

		require.Error(t, err)
		assert.True(t, yarpcerrors.IsUnavailable(err), "got %v", err)
		assert.Contains(t, err.Error(), "no available connections for peer 127.0.0.1:1")
		assert.Contains(t, err.Error(), "no route to host")
	})

	t.Run("a dial error wrapping DeadlineExceeded is unavailable, not caller deadline exceeded", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) {
			return nil, fmt.Errorf("dial timed out: %w", context.DeadlineExceeded)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := p.acquireStream(ctx)

		require.Error(t, err)
		assert.True(t, yarpcerrors.IsUnavailable(err), "got %v", err)
		assert.False(t, yarpcerrors.IsDeadlineExceeded(err), "got %v", err)
	})

	t.Run("acquireStream claims a stream slot", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		w, err := p.pool.AddConn()
		require.NoError(t, err)

		got, err := p.acquireStream(context.Background())

		require.NoError(t, err)
		assert.Same(t, w, got)
		assert.EqualValues(t, 1, got.StreamCount())
		got.DecStreamCount()
		assert.EqualValues(t, 0, got.StreamCount())
	})

	t.Run("a stopped peer is unavailable", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		p.cancel()
		p.pool.Wait()

		_, err := p.acquireConn(context.Background())

		require.Error(t, err)
		assert.True(t, yarpcerrors.IsUnavailable(err), "got %v", err)
	})
}

// --- grpcStatusToYARPCStatus ---

func TestGrpcStatusToYARPCStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		grpcStatus connectivity.State
		wantYARPC  peer.ConnectionStatus
	}{
		{connectivity.Ready, peer.Available},
		{connectivity.Connecting, peer.Connecting},
		{connectivity.Idle, peer.Unavailable},
		{connectivity.TransientFailure, peer.Unavailable},
		{connectivity.Shutdown, peer.Unavailable},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.wantYARPC, grpcStatusToYARPCStatus(tt.grpcStatus), "grpcStatus=%v", tt.grpcStatus)
	}
}

// --- recomputeConnectionStatus ---

func TestRecomputeConnectionStatus(t *testing.T) {
	t.Run("empty pool sets unavailable", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		p.recomputeConnectionStatus()
		assert.Equal(t, peer.Unavailable, p.Peer.Status().ConnectionStatus)
	})

	t.Run("all non-active conns sets unavailable", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		w1, err := p.pool.AddConn()
		require.NoError(t, err)
		require.True(t, w1.TransitionState(connpool.StateActive, connpool.StateDraining))

		w2, err := p.pool.AddConn()
		require.NoError(t, err)
		require.True(t, w2.TransitionState(connpool.StateActive, connpool.StateDraining))
		require.True(t, w2.TransitionState(connpool.StateDraining, connpool.StateIdle))

		p.recomputeConnectionStatus()
		assert.Equal(t, peer.Unavailable, p.Peer.Status().ConnectionStatus)
	})

	t.Run("a ready channel that takes no new calls does not make the peer available", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		p.pool.Dial = func(context.Context) (*grpc.ClientConn, error) { return dialReadyClientConnErr(t) }
		w, err := p.pool.AddConn()
		require.NoError(t, err)
		waitReady(t, w)
		p.recomputeConnectionStatus()
		require.Equal(t, peer.Available, p.Peer.Status().ConnectionStatus)
		require.True(t, w.TransitionState(connpool.StateActive, connpool.StateDraining))

		p.recomputeConnectionStatus()

		assert.Equal(t, peer.Unavailable, p.Peer.Status().ConnectionStatus)
	})

	t.Run("active conn in non-ready state sets unavailable or connecting", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)
		_, err := p.pool.AddConn()
		require.NoError(t, err)

		p.recomputeConnectionStatus()

		// A freshly created ClientConn is Idle; grpcStatusToYARPCStatus(Idle)
		// = Unavailable.  Either way it must not be Available since no server
		// is listening.
		status := p.Peer.Status().ConnectionStatus
		assert.NotEqual(t, peer.Available, status,
			"no server is listening so the connection cannot be Ready")
	})

	t.Run("monitorConnWrapper defer sets unavailable after removal", func(t *testing.T) {
		p := peerForPool(t, connpool.Config{}, nil)

		w, err := p.pool.AddConn()
		require.NoError(t, err)

		p.cancel()

		select {
		case <-w.StoppedC:
		case <-time.After(2 * time.Second):
			t.Fatal("monitorConnWrapper did not exit")
		}

		// After the connection is removed, recomputeConnectionStatus sets
		// the peer to Unavailable.
		assert.Equal(t, peer.Unavailable, p.Peer.Status().ConnectionStatus)
	})
}

// The scan of the connections and the publication of the status it finds are
// one step: a scan that began before a connection came back into service must
// not publish after the status that connection's return published.
func TestRecomputeConnectionStatusWaitsForStatusMu(t *testing.T) {
	p := peerForPool(t, connpool.Config{}, nil)
	p.statusMu.Lock()
	done := make(chan struct{})
	go func() {
		p.recomputeConnectionStatus()
		close(done)
	}()

	select {
	case <-done:
		p.statusMu.Unlock()
		t.Fatal("the status was scanned and published while another scan was publishing")
	case <-time.After(100 * time.Millisecond):
	}
	p.statusMu.Unlock()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the status was not published once the other scan was done")
	}
}

// A connection that leaves while the pool goes on is dropped from the gauges by
// the watcher that closes it, which is the only one that knows it is gone.
func TestMonitorConnWrapperRefreshesTheGaugesWhenAConnectionLeaves(t *testing.T) {
	root := metrics.New()
	p := peerForPool(t, connpool.Config{}, root.Scope())
	leaving, err := p.pool.AddConn()
	require.NoError(t, err)
	_, err = p.pool.AddConn()
	require.NoError(t, err)
	g, _ := poolMetricValues(t, root)
	require.Equal(t, int64(2), g["conn_pool_active_connections"])

	leaving.Cancel()
	waitRemoved(t, leaving)

	g, _ = poolMetricValues(t, root)
	assert.Equal(t, int64(1), g["conn_pool_active_connections"])
}

// TestMonitorConnWrapperMetrics verifies that the monitorConnWrapper defer
// calls pool.RefreshMetrics so gauges drop to zero after the connection exits.
func TestMonitorConnWrapperMetrics(t *testing.T) {
	root := metrics.New()
	p := peerForPool(t, connpool.Config{}, root.Scope())

	w, err := p.pool.AddConn()
	require.NoError(t, err)

	// AddConn already refreshed the gauges for this connection, and already
	// started the monitorConnWrapper goroutine (OnConnAdded) for it.
	g, _ := poolMetricValues(t, root)
	assert.Equal(t, int64(1), g["conn_pool_active_connections"])

	p.cancel()

	select {
	case <-w.StoppedC:
	case <-time.After(2 * time.Second):
		t.Fatal("monitorConnWrapper did not exit")
	}

	// After removal the gauge must drop to zero.
	g, _ = poolMetricValues(t, root)
	assert.Equal(t, int64(0), g["conn_pool_active_connections"])
	assertConnPoolMetricTags(t, root, testConnPoolServiceName)
}
