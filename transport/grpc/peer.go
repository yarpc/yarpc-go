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
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/yarpc/api/peer"
	"go.uber.org/yarpc/peer/abstractpeer"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/yarpc/yarpcerrors"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

type grpcPeer struct {
	*abstractpeer.Peer

	t *Transport

	// ctx/cancel are the peer's own lifetime context. It is the parent of the
	// pool's context, so cancelling it cascades to the pool and, transitively,
	// to every connection wrapper -- the same single context tree this peer has
	// always had. It is also read directly by monitorConnWrapper to tell "the
	// whole peer is shutting down" apart from "just this connection was
	// evicted" (see the abstractlist.stop() deadlock note there).
	ctx    context.Context
	cancel context.CancelFunc

	// pool owns this peer's gRPC connections: dialing, dynamic scaling, idle
	// cleanup, and the pool metrics/logging for those events. The per-connection
	// health watch is plugged in through pool.OnConnAdded.
	pool *connpool.Pool[*grpc.ClientConn]

	// statusMu makes recomputeConnectionStatus's scan and publish atomic, so
	// concurrent callers (each connection's watcher, reactivation) cannot
	// overwrite a newer status with a stale one.
	statusMu sync.Mutex

	// startupPool is the snapshot at peer creation (TransportOptions, YAML,
	// outbound overlay). livePoolCfg() overlays the live provider on top.
	startupPool          connpool.Config
	outboundLiveProvider LiveConnectionPoolProvider // per-outbound hook; nil uses the global hook
	lastValidLivePool    atomic.Value               // connpool.Config, last snapshot that passed validation
	invalidLiveWarned    atomic.Bool                // warn once per invalid live streak; skip later ticks until valid again

	// outboundLiveSnapshot is outboundLiveProvider for a snapshot provider.
	// At most one of the two is set, and either replaces the global hook.
	outboundLiveSnapshot LiveConnectionPoolSnapshotProvider
	// liveRejections counts the snapshots this peer refuses. It is set only
	// with outboundLiveSnapshot: a plain provider says nothing about what it
	// published, so there is nothing to count.
	liveRejections *connpool.RejectionObserver

	// notReadyTimeout overrides grpcNotReadyTimeout when positive (tests only).
	notReadyTimeout time.Duration
}

func (t *Transport) newPeer(address string, options *dialOptions) (*grpcPeer, error) {
	dialOptions := append([]grpc.DialOption{
		grpc.WithUserAgent(UserAgent),
		grpc.WithDefaultCallOptions(
			grpc.ForceCodecV2(customCodec{}),
			grpc.MaxCallRecvMsgSize(t.options.clientMaxRecvMsgSize),
			grpc.MaxCallSendMsgSize(t.options.clientMaxSendMsgSize),
		),
	}, options.grpcOptions(t)...)

	if t.options.clientMaxHeaderListSize != nil {
		dialOptions = append(dialOptions, grpc.WithMaxHeaderListSize(*t.options.clientMaxHeaderListSize))
	}

	ctx, cancel := context.WithCancel(context.Background())

	startupPool := options.resolvedPoolConfig(t.baseConnPoolConfig())
	if err := validateResolvedConnPool(startupPool); err != nil {
		cancel()
		return nil, err
	}

	p := &grpcPeer{
		Peer:                 abstractpeer.NewPeer(abstractpeer.PeerIdentifier(address), t),
		t:                    t,
		ctx:                  ctx,
		cancel:               cancel,
		startupPool:          startupPool,
		outboundLiveProvider: options.poolConfigProvider,
		outboundLiveSnapshot: options.poolSnapshotProvider,
	}
	if options.poolSnapshotProvider != nil {
		p.liveRejections = connpool.NewRejectionObserver(t.metrics)
	}
	p.lastValidLivePool.Store(p.startupPool)
	t.options.logger.Debug("grpc: connection pool config resolved",
		zap.String("peer", address),
		zap.Bool("dynamicScalingEnabled", p.startupPool.DynamicScalingEnabled),
		zap.Int("minConnections", p.startupPool.MinConnections),
		zap.Int("maxConnections", p.startupPool.MaxConnections),
		zap.Int32("maxConcurrentStreams", p.startupPool.MaxConcurrentStreams),
		zap.Float64("scaleUpThreshold", p.startupPool.ScaleUpThreshold),
		zap.Float64("scaleDownGap", p.startupPool.ScaleDownGap),
		zap.Duration("idleTimeout", p.startupPool.IdleTimeout),
		zap.Duration("scalingMonitorInterval", p.startupPool.ScalingMonitorInterval),
	)

	dial := func(context.Context) (*grpc.ClientConn, error) {
		//lint:ignore SA1019 grpc.Dial is deprecated
		return grpc.Dial(address, dialOptions...)
	}
	p.pool = connpool.NewPool(p.ctx, p.livePoolCfg, dial, t.options.logger, p.HostPort(), connpool.NewReporter(t.metrics))
	p.pool.LogPrefix = "grpc"
	p.pool.OnConnAdded = p.monitorConnWrapper
	p.pool.OnConnReactivated = p.recomputeConnectionStatus
	// grpc.Dial returns before the channel can serve, so new connections start
	// not ready. The watcher-maintained flag can lag the channel, so
	// scale-down also re-checks the channel directly.
	p.pool.ReadyNow = connReadyNow
	p.pool.ConfirmReady = connReadyNow

	// All connections are created via the pool's AddConn -- no special primary
	// connection. ScaleDownFloor is 1 when scaling is off and min capped by max
	// when on, so an invalid MinConnections > MaxConnections cannot over-dial.
	initialConnCount := connpool.ScaleDownFloor(p.startupPool)

	// Start the monitor when scaling is on at create, or when a live hook may
	// enable it later (and to wind extras down if live turns scaling off).
	startMonitor := p.startupPool.DynamicScalingEnabled || p.hasLiveProvider()

	if err := p.pool.Start(initialConnCount, startMonitor); err != nil {
		p.cancel()
		return nil, err
	}

	return p, nil
}

// pickConn returns the least-loaded active connection, preferring ready ones,
// or nil if there is none.
func (p *grpcPeer) pickConn() *connpool.Wrapper[*grpc.ClientConn] {
	return p.pool.PickConn()
}

// acquireConn is pickConn, but waits within ctx for the pool to supply a
// connection when it has none (see connpool.Pool.AcquireConn).
func (p *grpcPeer) acquireConn(ctx context.Context) (*connpool.Wrapper[*grpc.ClientConn], error) {
	conn, err := p.pool.AcquireConn(ctx)
	if err != nil {
		return nil, p.acquireError(ctx, err)
	}
	return conn, nil
}

// acquireStream is acquireConn that also claims a stream slot (see
// connpool.Pool.AcquireStream). Caller must call conn.DecStreamCount.
func (p *grpcPeer) acquireStream(ctx context.Context) (*connpool.Wrapper[*grpc.ClientConn], error) {
	conn, err := p.pool.AcquireStream(ctx)
	if err != nil {
		return nil, p.acquireError(ctx, err)
	}
	return conn, nil
}

// acquireError maps an acquire failure to a YARPC error. Only the caller's
// own deadline or cancellation maps to DeadlineExceeded/Cancelled; a dial
// error that wraps context.DeadlineExceeded (e.g. a dial timeout) means the
// peer is unavailable.
func (p *grpcPeer) acquireError(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return yarpcerrors.DeadlineExceededErrorf("timed out waiting for a connection to peer %s", p.HostPort())
		}
		return yarpcerrors.CancelledErrorf("canceled while waiting for a connection to peer %s", p.HostPort())
	}
	return yarpcerrors.UnavailableErrorf("no available connections for peer %s: %v", p.HostPort(), err)
}

// tryScaleUp triggers a background goroutine to satisfy the need for more
// connection capacity if leastLoadedConn -- the connection with the fewest
// active streams, as selected by pickConn -- is over the scale-up threshold.
func (p *grpcPeer) tryScaleUp(leastLoadedConn *connpool.Wrapper[*grpc.ClientConn]) {
	p.pool.TryScaleUp(leastLoadedConn)
}

// grpcNotReadyTimeout is how long a channel may stay not Ready (initially, or
// after leaving Ready) before it is retired. It matches grpc-go's default
// minConnectTimeout.
//
// Each replacement channel restarts grpc-go's own reconnect backoff at its
// base delay, so for a peer that stays down this cycle makes connection
// attempts more often than a single long-lived channel would.
const grpcNotReadyTimeout = 20 * time.Second

// connReadyNow is the pool's ReadyNow and ConfirmReady hook.
func connReadyNow(c *grpc.ClientConn) bool { return c.GetState() == connectivity.Ready }

// monitorConnWrapper is the pool's OnConnAdded callback. It watches the
// channel's connectivity state, keeps the peer status current, and:
//
//   - marks the connection ready when the channel reaches Ready;
//   - retires it if it is not Ready within grpcNotReadyTimeout of being added
//     or of leaving Ready. A channel that never connected is also marked
//     failed, so the replacement dial is subject to backoff;
//   - when a channel leaves Ready, retires it at once only if it is surplus
//     (see isSurplus); otherwise grpc-go gets until the deadline to recover it
//     in place.
//
// Retirement is graceful: in-flight calls finish before the channel closes.
// Per the OnConnAdded contract it calls Remove and then ConnDone exactly once,
// after the wrapper's context is cancelled.
func (p *grpcPeer) monitorConnWrapper(w *connpool.Wrapper[*grpc.ClientConn]) {
	defer func() {
		_ = w.Conn.Close()
		p.pool.Remove(w)
		// Skip status notification during peer shutdown: NotifyStatusChanged
		// acquires list.lock, but the caller (abstractlist.stop) already holds
		// it while waiting on p.wait() — deadlock. Metrics are safe to update.
		if p.ctx.Err() == nil {
			p.recomputeConnectionStatus()
		}
		p.pool.RefreshMetrics()
		// Close StoppedC after metrics are updated so that any goroutine
		// waiting on StoppedC (e.g. tests) observes a consistent metric state.
		close(w.StoppedC)
		p.pool.ConnDone()
	}()

	timeout := grpcNotReadyTimeout
	if p.notReadyTimeout > 0 {
		timeout = p.notReadyTimeout
	}
	// deadline is when a not-Ready channel is retired; zero while Ready. It is
	// not extended by intermediate state changes (Connecting, TransientFailure).
	var deadline time.Time
	if !w.IsReady() {
		deadline = time.Now().Add(timeout)
	}
	for {
		state := w.Conn.GetState()
		retired := false
		switch {
		case state == connectivity.Ready:
			p.pool.MarkReady(w)
			deadline = time.Time{}
		default:
			if w.IsReady() {
				// It was ready and has just left Ready.
				w.SetReady(false)
				// Update the peer status first so the peer list stops routing
				// here. Retiring below cannot change it: that requires another
				// Ready connection.
				p.recomputeConnectionStatus()
				deadline = time.Now().Add(timeout)
				reason := fmt.Errorf("grpc channel left Ready for %s, and another connection is ready", state)
				retired = p.pool.RetireIf(w, reason, func() bool {
					return w.IsActive() && p.isSurplus(w)
				})
			}
			if state == connectivity.Idle && !retired {
				// grpc-go does not reconnect an idle channel by itself.
				w.Conn.Connect()
			}
		}
		if retired {
			break
		}

		// If this connection is Ready the peer is Available regardless of
		// other connections — no need to scan the pool.  For any other state
		// (Connecting, TransientFailure, etc.) we must check all connections
		// to derive the correct aggregate status.
		// Skip when shutting down: NotifyStatusChanged acquires list.lock,
		// but the caller (abstractlist.stop) may already hold it while
		// waiting on p.wait().
		if p.ctx.Err() != nil {
			return
		}
		p.recomputeConnectionStatus()

		// Bound the wait by the deadline so a channel stuck in one state is
		// still retired.
		waitCtx, cancelWait := w.Context(), context.CancelFunc(func() {})
		if !deadline.IsZero() {
			waitCtx, cancelWait = context.WithDeadline(waitCtx, deadline)
		}
		changed := w.Conn.WaitForStateChange(waitCtx, state)
		cancelWait()
		if changed {
			continue
		}
		if w.Context().Err() != nil {
			return
		}
		if w.Conn.GetState() != state {
			// Changed just as the deadline passed; re-evaluate.
			continue
		}
		err := fmt.Errorf("grpc channel not ready after %s: %s", timeout, state)
		if !w.EverReady() {
			p.pool.MarkFailed(w, err)
		}
		p.pool.Retire(w, err)
		break
	}

	// Retired: update the peer status, then wait for in-flight calls to drain.
	if p.ctx.Err() == nil {
		p.recomputeConnectionStatus()
	}
	<-w.Context().Done()
}

// isSurplus reports whether w can be retired without leaving the peer short:
// another active connection's channel is Ready and the pool is above its
// floor. It checks channels directly because other watchers' ready flags may
// lag when a whole peer goes down at once. It runs under the pool's stateMu
// (via RetireIf).
func (p *grpcPeer) isSurplus(w *connpool.Wrapper[*grpc.ClientConn]) bool {
	active, otherReady := 0, false
	for _, c := range p.pool.LoadConns() {
		if !c.IsActive() {
			continue
		}
		active++
		if c != w && c.Conn.GetState() == connectivity.Ready {
			otherReady = true
		}
	}
	return otherReady && active > connpool.ScaleDownFloor(p.livePoolCfg())
}

// recomputeConnectionStatus derives the YARPC peer status from the aggregate
// gRPC connectivity state across all active pool connections and publishes it.
// The peer is Available if any connection is Ready, Connecting if any is
// connecting (and none are Ready), and Unavailable if the pool is empty or
// all connections are in a terminal/unknown state.
func (p *grpcPeer) recomputeConnectionStatus() {
	if p.ctx.Err() != nil {
		return
	}
	// Serialize the scan with publication, so that a scan started before
	// reactivation cannot later overwrite the restored peer status.
	p.statusMu.Lock()
	conns := p.pool.LoadConns()
	best := peer.Unavailable
	for _, c := range conns {
		if !c.IsActive() {
			continue
		}
		s := grpcStatusToYARPCStatus(c.Conn.GetState())
		if s == peer.Available {
			best = peer.Available
			break
		}
		if s == peer.Connecting && best == peer.Unavailable {
			best = peer.Connecting
		}
	}
	p.Peer.SetStatus(best)
	p.statusMu.Unlock()
	p.Peer.NotifyStatusChanged()
	p.t.options.logger.Debug(
		"peer status change",
		zap.String("status", best.String()),
		zap.String("peer", p.Peer.Identifier()),
		zap.String("transport", "grpc"),
	)
}

// StartRequest and EndRequest are no-ops now.
// They previously aggregated pending request count from all subscibed peer
// lists and distributed change notifications.
// This was fraught with concurrency hazards so we moved pending request count
// tracking into the lists themselves.

func (p *grpcPeer) StartRequest() {}

func (p *grpcPeer) EndRequest() {}

func (p *grpcPeer) stop() {
	p.cancel()
}

func (p *grpcPeer) wait() {
	p.pool.Wait()
}

func grpcStatusToYARPCStatus(grpcStatus connectivity.State) peer.ConnectionStatus {
	switch grpcStatus {
	case connectivity.Ready:
		return peer.Available
	case connectivity.Connecting:
		return peer.Connecting
	default:
		return peer.Unavailable
	}
}
