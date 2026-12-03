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
	"errors"
	"net"
	"sync"
	stdatomic "sync/atomic"
	"time"

	"go.uber.org/atomic"
	"go.uber.org/yarpc/api/peer"
	"go.uber.org/yarpc/peer/abstractpeer"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
)

type httpPeer struct {
	*abstractpeer.Peer

	transport             *Transport
	addr                  string
	changed               chan struct{}
	released              chan struct{}
	timer                 *time.Timer
	innocentUntilUnixNano *atomic.Int64

	// poolConfig resolves this peer's HTTP/2 pool tuning at every scaling
	// decision: the startup snapshot (transport options, YAML, and the
	// Dialer's OutboundConnectionPool override) overlaid by the live
	// provider when one is set. It is the pool's Config function.
	poolConfig *connpool.ConfigResolver

	// h2Pool manages this peer's HTTP/2 connection(s): every httpPeer gets
	// its own pool (rather than sharing one across peers) so that duplicate
	// peers pointed at the same address end up with independent HTTP/2
	// connections. The pool scales between the configured min and max
	// connections (see ClientConnectionPoolConfig).
	//
	// It is created lazily, on first use of h2Sender, rather than in
	// newPeer: Pool.Start spawns a background teardown-watcher goroutine
	// even with zero initial connections, and most peers (anything not
	// using UseHTTP2) never need one at all. Read via loadH2Pool, which is
	// safe to call concurrently without holding h2PoolMu.
	h2Pool stdatomic.Pointer[connpool.Pool[*http2.ClientConn]]

	// h2PoolMu serializes lazily creating h2Pool, so that concurrent requests
	// to a cold peer cannot each create their own pool.
	h2PoolMu sync.Mutex

	// h2Dialing is the dial of the peer's first connection while one is
	// running, shared by every request that needs a connection meanwhile. It
	// is nil otherwise. See h2Sender.
	h2Dialing stdatomic.Pointer[h2Dial]

	// h2Counted records whether this peer is currently counted in the
	// transport's h2ActivePeers gauge (set after its first successful dial,
	// cleared by Release), so the gauge is incremented and decremented at
	// most once per peer.
	h2Counted stdatomic.Bool
}

// newPeer creates a peer that uses the transport-wide pool config and the
// transport's global live provider.
func newPeer(addr string, t *Transport) *httpPeer {
	return newPeerWithPool(addr, t, t.h2PoolConfig, t.h2PoolProvider)
}

// newPeerWithPool creates a peer whose HTTP/2 pool starts from startupPool,
// which the caller has already validated, and is overlaid at runtime by
// provider (which may be nil).
func newPeerWithPool(addr string, t *Transport, startupPool connpool.Config, provider LiveConnectionPoolProvider) *httpPeer {
	// Create a defused timer for later use.
	timer := time.NewTimer(0)
	if !timer.Stop() {
		// not reachable, but if the timer wins the race, it would mean
		// deadlock later, so best to conditionally drain the channel just in
		// that case.
		<-timer.C
	}

	t.logger.Info("http2: connection pool config resolved",
		zap.String("peer", addr),
		zap.Bool("dynamicScalingEnabled", startupPool.DynamicScalingEnabled),
		zap.Int("minConnections", startupPool.MinConnections),
		zap.Int("maxConnections", startupPool.MaxConnections),
		zap.Int32("maxConcurrentStreams", startupPool.MaxConcurrentStreams),
		zap.Float64("scaleUpThreshold", startupPool.ScaleUpThreshold),
		zap.Float64("scaleDownGap", startupPool.ScaleDownGap),
		zap.Duration("idleTimeout", startupPool.IdleTimeout),
		zap.Duration("scalingMonitorInterval", startupPool.ScalingMonitorInterval),
	)

	return &httpPeer{
		Peer:                  abstractpeer.NewPeer(abstractpeer.PeerIdentifier(addr), t),
		transport:             t,
		addr:                  addr,
		changed:               make(chan struct{}, 1),
		released:              make(chan struct{}),
		timer:                 timer,
		innocentUntilUnixNano: atomic.NewInt64(0),
		poolConfig:            connpool.NewConfigResolver(startupPool, provider.toOverrideFunc(), t.logger, "http2", addr),
	}
}

var (
	errH2TransportStopping = errors.New("http2 transport stopping")
	errH2PeerReleased      = errors.New("http2 peer released")
)

// loadH2Pool returns this peer's HTTP/2 connection pool, or nil if h2Sender
// has never been called for this peer.
func (p *httpPeer) loadH2Pool() *connpool.Pool[*http2.ClientConn] {
	return p.h2Pool.Load()
}

// h2Dial is the dial of a peer's first HTTP/2 connection. It is shared by every
// request that needs a connection while it runs.
type h2Dial struct {
	// done is closed once the dial has finished.
	done chan struct{}
	// err is the dial's outcome, set before done is closed.
	err error
}

// h2Sender returns a sender that routes through this peer's HTTP/2
// connection pool, creating the pool and dialing its first connection
// lazily on demand.
//
// The first connection is dialed once however many requests are waiting for
// it, in a goroutine of its own, and a request waits for it only as long as its
// context allows: one that gives up leaves the dial running for the rest. If
// the dial fails, every request that was waiting for it fails with its error,
// and the next request to need a connection starts another dial.
func (p *httpPeer) h2Sender(ctx context.Context) (sender, error) {
	pool := p.loadH2Pool()
	if pool == nil {
		var err error
		if pool, err = p.createH2Pool(); err != nil {
			return nil, err
		}
	}
	for {
		if w := pool.PickConn(); w != nil {
			return &h2ConnSender{wrapper: w, pool: pool, probeTimeout: p.transport.h2ProbeTimeout}, nil
		}
		dial := p.joinH2Dial(pool)
		select {
		case <-dial.done:
			if dial.err != nil {
				return nil, dial.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// createH2Pool returns this peer's HTTP/2 connection pool, creating it first if
// no request has yet.
func (p *httpPeer) createH2Pool() (*connpool.Pool[*http2.ClientConn], error) {
	p.h2PoolMu.Lock()
	defer p.h2PoolMu.Unlock()

	if pool := p.loadH2Pool(); pool != nil {
		return pool, nil
	}

	// Publish the first pool under the same lock that ReleasePeer and
	// Stop use to snapshot it. Once Stop freezes pool creation, a cold
	// peer cannot create a pool that neither shutdown path will join.
	p.transport.lock.Lock()
	if p.transport.h2PoolsStopping {
		p.transport.lock.Unlock()
		return nil, errH2TransportStopping
	}
	select {
	case <-p.released:
		p.transport.lock.Unlock()
		return nil, errH2PeerReleased
	default:
	}
	pool := connpool.NewPool(
		context.Background(),
		p.poolConfig.Get,
		func(ctx context.Context) (*http2.ClientConn, error) { return p.transport.dialH2Conn(ctx, p.addr) },
		p.transport.logger,
		p.addr,
		connpool.NewReporter(p.transport.h2PoolMetrics),
	)
	pool.LogPrefix = "http2"
	pool.OnConnAdded = p.watchH2Conn
	pool.StreamState = h2StreamState
	// initialConnCount is 0, not the pool's minimum: unlike gRPC's Dial,
	// a raw HTTP/2 dial can fail synchronously on a genuinely down
	// destination, and Pool.Start cancels (permanently disables) the pool
	// if any initial dial fails -- eagerly dialing here would take the
	// peer's HTTP/2 path out permanently instead of retrying on the next
	// request. The first connection is dialed in h2Sender instead, and the
	// scaling monitor (started once it exists) fills the pool up to
	// minConnections. startMonitor is false for the same reason: the
	// monitor's immediate first pass would otherwise race the first dial
	// and could dial a duplicate. This call cannot itself fail with
	// count 0.
	_ = pool.Start(0, false)
	p.h2Pool.Store(pool)
	// Dial only after releasing the transport lock, so a slow destination
	// does not block unrelated peer retention, release or shutdown.
	p.transport.lock.Unlock()
	// Direct Release calls can still race pool publication without going
	// through the transport's peer map.
	select {
	case <-p.released:
		pool.Stop()
	default:
	}
	return pool, nil
}

// joinH2Dial returns the dial of the peer's first connection that is running,
// starting one if there is none.
func (p *httpPeer) joinH2Dial(pool *connpool.Pool[*http2.ClientConn]) *h2Dial {
	for {
		if dial := p.h2Dialing.Load(); dial != nil {
			return dial
		}
		dial := &h2Dial{done: make(chan struct{})}
		if p.h2Dialing.CompareAndSwap(nil, dial) {
			go p.dialFirstH2Conn(pool, dial)
			return dial
		}
	}
}

// dialFirstH2Conn dials a connection for pool, unless one has been added since
// the request that started this dial looked, and records the outcome in dial.
func (p *httpPeer) dialFirstH2Conn(pool *connpool.Pool[*http2.ClientConn], dial *h2Dial) {
	if pool.PickConn() == nil {
		if _, dial.err = pool.AddConn(); dial.err == nil {
			p.countH2ActivePeer()
			p.startH2Monitor(pool)
		}
	}
	// Clear the dial before announcing it, so a request that finds it
	// finished never takes its outcome for the next attempt's.
	p.h2Dialing.CompareAndSwap(dial, nil)
	close(dial.done)
}

// startH2Monitor starts the pool's scaling monitor (scale-down, idle cleanup,
// and min-fill) once the pool has a connection. The monitor runs when scaling
// is on at startup, or when a live provider may turn it on later (and, if live
// config turns scaling off, to wind extra connections down). With neither, it
// would only add an idle per-peer ticker: watchH2Conn already evicts broken
// connections itself.
func (p *httpPeer) startH2Monitor(pool *connpool.Pool[*http2.ClientConn]) {
	if p.poolConfig.Startup().DynamicScalingEnabled || p.poolConfig.HasProvider() {
		pool.StartMonitor()
	}
}

// countH2ActivePeer counts this peer in the h2ActivePeers gauge once its first
// connection has been dialed successfully, so a peer whose dials keep failing
// (a pool with no connection) is not reported as holding a dedicated
// connection. Release removes the count again.
func (p *httpPeer) countH2ActivePeer() {
	if !p.h2Counted.CompareAndSwap(false, true) {
		return
	}
	p.transport.h2ActivePeers.Inc()
	// Release may have run between the dial and the count above; it would
	// have seen h2Counted unset and skipped the decrement, so undo the count.
	select {
	case <-p.released:
		p.uncountH2ActivePeer()
	default:
	}
}

func (p *httpPeer) uncountH2ActivePeer() {
	if p.h2Counted.CompareAndSwap(true, false) {
		p.transport.h2ActivePeers.Dec()
	}
}

// retireH2Conn takes w out of service once its connection can no longer carry
// new requests, and does nothing while it can. Only a connection that is closed
// or closing (a GOAWAY, shutdown, or its idle timeout) is retired.
// CanTakeNewRequest is not used: it is also false for a healthy connection that
// is merely at its stream limit, and tearing that down under load would abort
// its in-flight requests and add a re-dial to an already busy server.
//
// A closed connection has nothing left to protect, so it is cancelled at once.
// A closing one is still finishing the requests that were already on it, which
// the server has said it will answer after a GOAWAY, and cancelling it would
// abort them. So it is only taken out of rotation, and is cancelled once none
// are left. It is marked not ready so that the pool does not bring it back to
// reuse it. Callers run this again when that may have happened: the connection's
// watcher on every health poll, and a request that fails on it.
func retireH2Conn(pool *connpool.Pool[*http2.ClientConn], w *connpool.Wrapper[*http2.ClientConn]) {
	st := w.Conn.State()
	if !st.Closed && !st.Closing {
		return
	}
	// Transition state first so a concurrent PickConn can't hand this
	// connection to another request in the window before the pool's watcher
	// goroutine observes Cancel and removes it.
	retired := w.TransitionState(connpool.StateActive, connpool.StateDraining)
	w.SetReady(false)
	if st.Closed || (st.StreamsActive == 0 && w.StreamCount() == 0) {
		w.Cancel()
	}
	if retired && pool != nil {
		// Moving a connection to draining does not refresh the pool's
		// connection-state gauges, and one that is still finishing requests
		// can stay that way for a while.
		pool.RefreshMetrics()
	}
}

// probeH2Conn checks, in the background, that w's connection still answers,
// after a request on it has run out of time. A request that times out says
// nothing about the connection when the server is merely slow, but it is also
// how a connection looks that has silently died, or that the server accepted
// and never served, and requests sent on such a connection keep waiting for
// their own deadlines until the transport's idle health check closes it, which
// takes longer than this does. So the connection is sent a PING, which a server
// answers whatever its handlers are doing, and is closed and removed if there
// is no answer within timeout. That fails the requests on it at once, and the
// next ones get a new connection. A timeout of zero or less turns the probe off.
//
// A server that is stalled altogether, so that it does not answer a PING for
// that long, looks the same as a dead connection, and its connection is closed
// too: the requests on it were not being answered anyway.
//
// At most one probe runs at a time on a connection, and it is not probed again
// until defaultH2ProbeInterval after, so a connection whose requests keep timing
// out is not flooded with PINGs. A connection that is already out of service is
// not probed.
func probeH2Conn(pool *connpool.Pool[*http2.ClientConn], w *connpool.Wrapper[*http2.ClientConn], timeout time.Duration) {
	if timeout <= 0 || !w.IsActive() || !w.TryStartProbe() {
		return
	}
	interval := defaultH2ProbeInterval
	go func() {
		ctx, cancel := context.WithTimeout(w.Context(), timeout)
		err := w.Conn.Ping(ctx)
		cancel()
		// If the connection was removed meanwhile, that is why the PING failed.
		if err != nil && w.Context().Err() == nil {
			if pool != nil {
				pool.IncProbeClosed()
				if pool.Logger != nil {
					pool.Logger.Warn(pool.LogPrefix+": closing connection that did not answer a PING after a request on it timed out",
						zap.String("peer", pool.ID),
						zap.Duration("timeout", timeout),
						zap.Error(err))
				}
			}
			_ = w.Conn.Close()
			retireH2Conn(pool, w)
		}
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-w.Context().Done():
		}
		w.EndProbe()
	}()
}

// watchH2Conn is h2Pool's OnConnAdded callback. http2.ClientConn has no
// blocking wait-for-state-change primitive (unlike grpc.ClientConn's
// WaitForStateChange, see transport/grpc/peer.go), so health is polled
// instead: once the connection is closed or closing, it is scheduled for
// removal, and this goroutine (as required by
// connpool.Pool.OnConnAdded's contract) closes it and removes it from the
// pool once that removal is observed.
//
// AddConn already runs OnConnAdded in its own goroutine, so this blocks for
// the connection's lifetime rather than spawning another.
func (p *httpPeer) watchH2Conn(w *connpool.Wrapper[*http2.ClientConn]) {
	ticker := time.NewTicker(defaultH2ConnHealthPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			retireH2Conn(p.loadH2Pool(), w)
		case <-w.Context().Done():
			w.Conn.Close()
			pool := p.loadH2Pool()
			pool.Remove(w)
			// AddConn refreshes the pool's connection-state gauges after
			// publishing a new connection, but Remove itself does not (see
			// Remove's doc comment) -- without this, a connection removed
			// here would leave the shared gauges reporting it as
			// active/draining until the pool's next AddConn, understating
			// a leak if one never comes (e.g. this goroutine failing to
			// reach this point at all).
			pool.RefreshMetrics()
			close(w.StoppedC)
			pool.ConnDone()
			return
		}
	}
}

// The HTTP transport polls for whether a peer is available by attempting to
// connect. The transport does not preserve the connection because HTTP servers
// may behave oddly if they don't receive a request immediately.
// Instead, we treat the peer as available until proven otherwise with a fresh
// connection attempt.
func (p *httpPeer) isAvailable() bool {
	// If there's no open connection, we probe by connecting.
	dialer := &net.Dialer{Timeout: p.transport.connTimeout}
	conn, err := dialer.Dial("tcp", p.addr)
	if conn != nil {
		conn.Close()
	}
	if conn != nil && err == nil {
		return true
	}

	p.transport.logger.Debug(
		"unable to connect to peer, marking as unavailable",
		zap.String("peer", p.addr),
		zap.String("transport", "http"),
	)

	return false
}

// StartRequest and EndRequest are no-ops now.
// They previously aggregated pending request count from all subscibed peer
// lists and distributed change notifications.
// This was fraught with concurrency hazards so we moved pending request count
// tracking into the lists themselves.

func (p *httpPeer) StartRequest() {}

func (p *httpPeer) EndRequest() {}

func (p *httpPeer) notifyStatusChanged() {
	// Kick the state change channel (if it hasn't been kicked already).
	// The peer connection management loop broadcasts status changes, to avoid
	// deadlock on the stack.
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *httpPeer) onSuspect() {
	now := time.Now().UnixNano()
	innocentUntil := p.innocentUntilUnixNano.Load()

	// Do not check for connectivity after every request timeout.
	// Spread them out so they only occur once in every innocence window.
	if now < innocentUntil {
		return
	}

	// Extend the window of innocence from the current time.
	// Use Store instead of CAS since races at worst extend the innocence
	// window to relatively similar distant times.
	innocentDurationUnixNano := p.transport.jitter(p.transport.innocenceWindow.Nanoseconds())
	p.innocentUntilUnixNano.Store(now + innocentDurationUnixNano)

	p.transport.logger.Debug(
		"peer marked suspicious due to timeout",
		zap.String("peer", p.addr),
		zap.Duration("duration", time.Duration(innocentDurationUnixNano)),
		zap.Time("until", time.Unix(0, innocentDurationUnixNano)),
		zap.String("transport", "http"),
	)

	p.notifyStatusChanged()
}

func (p *httpPeer) onDisconnected() {
	p.Peer.SetStatus(peer.Connecting)
	p.notifyStatusChanged()
}

func (p *httpPeer) Release() {
	close(p.released)
	// Tear down this peer's dedicated HTTP/2 connection pool, if h2Sender
	// ever created one; nothing else references it once the peer is
	// released. Async, like the rest of Release -- Transport.Stop's
	// stopPeerH2Pools is what actually waits for pool teardown to complete.
	if pool := p.loadH2Pool(); pool != nil {
		pool.Stop()
	}
	p.uncountH2ActivePeer()
}

func (p *httpPeer) MaintainConn() {
	var attempts uint

	backoff := p.transport.connBackoffStrategy.Backoff()

	// Wait for start (so we can be certain that we have a channel).
	<-p.transport.once.Started()

	// Attempt to retain an open connection to each peer so long as it is
	// retained.
	p.setStatus(peer.Connecting)
	for {
		// Invariant: Status is Connecting initially, or after exponential
		// back-off, or after onDisconnected, but still Available after
		// onSuspect.
		if p.isAvailable() {
			p.setStatus(peer.Available)
			// Reset on success
			attempts = 0
			if !p.waitForChange() {
				break
			}
			// Invariant: the status is Connecting if change is triggered by
			// onDisconnected, but remains Available if triggered by onSuspect.
		} else {
			p.setStatus(peer.Unavailable)
			// Back-off on fail
			dur := backoff.Duration(attempts)
			p.transport.logger.Debug(
				"peer connect retry back-off",
				zap.String("peer", p.addr),
				zap.Duration("sleep", dur),
				zap.Time("until", time.Now().Add(dur)),
				zap.Int("attempt", int(attempts)),
				zap.String("transport", "http"),
			)
			if !p.sleep(dur) {
				break
			}
			attempts++
			p.setStatus(peer.Connecting)
		}
	}
	p.setStatus(peer.Unavailable)

	p.transport.connectorsGroup.Done()
}

func (p *httpPeer) setStatus(status peer.ConnectionStatus) {
	p.transport.logger.Debug(
		"peer status change",
		zap.String("status", status.String()),
		zap.String("peer", p.Peer.Identifier()),
		zap.String("transport", "http"),
	)
	p.Peer.SetStatus(status)
	p.Peer.NotifyStatusChanged()
}

// waitForChange waits for the transport to send a peer connection status
// change notification, but exits early if the transport releases the peer or
// stops.  waitForChange returns whether it is resuming due to a connection
// status change event.
func (p *httpPeer) waitForChange() (changed bool) {
	for {
		select {
		case <-p.changed:
			return true
		case <-p.released:
			return false
		}
	}
}

// sleep waits for a duration, but exits early if the transport releases the
// peer or stops.  sleep returns whether it successfully waited the entire
// duration.
func (p *httpPeer) sleep(delay time.Duration) (completed bool) {
	p.timer.Reset(delay)

	select {
	case <-p.timer.C:
		return true
	case <-p.released:
	case <-p.transport.once.Stopping():
	}

	if !p.timer.Stop() {
		// This branch is very difficult to reach, as stopping a timer almost
		// always succeeds.
		<-p.timer.C
	}
	return false
}

// h2StreamState reports the streams open on an HTTP/2 connection and the
// requests waiting for a free one because it is at the peer's stream limit.
func h2StreamState(c *http2.ClientConn) (active, pending int, ok bool) {
	st := c.State()
	if st.Closed {
		return 0, 0, false
	}
	return st.StreamsActive, st.StreamsPending, true
}
