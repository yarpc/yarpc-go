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
	"fmt"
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
	// It is created lazily (see h2PoolForUse) rather than in newPeer, since
	// Pool.Start spawns a goroutine and most peers never use HTTP/2. Read via
	// loadH2Pool.
	h2Pool stdatomic.Pointer[connpool.Pool[*http2.ClientConn]]

	// h2PoolMu serializes creating h2Pool. Dials happen in the background, not
	// under this lock.
	h2PoolMu sync.Mutex

	// h2Counted records whether this peer is currently counted in the
	// transport's h2ActivePeers gauge (set after its first successful dial,
	// cleared by Release), so the gauge is incremented and decremented at
	// most once per peer.
	h2Counted stdatomic.Bool

	// h2WarmRequested ensures warmH2 runs at most once per peer.
	h2WarmRequested stdatomic.Bool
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
	errH2ConnClosed        = errors.New("http2 connection closed or going away")
)

// loadH2Pool returns this peer's HTTP/2 connection pool, or nil if it has not
// been created yet.
func (p *httpPeer) loadH2Pool() *connpool.Pool[*http2.ClientConn] {
	return p.h2Pool.Load()
}

// h2Sender is h2SenderContext with no deadline, so it can block indefinitely.
// Only tests use it.
func (p *httpPeer) h2Sender() (sender, error) {
	return p.h2SenderContext(context.Background())
}

// h2SenderContext returns a sender on one of this peer's HTTP/2 connections,
// creating the pool if needed. If the pool has no connection it starts a
// background dial and waits for it within ctx.
func (p *httpPeer) h2SenderContext(ctx context.Context) (sender, error) {
	return p.h2SenderFor(ctx, false)
}

// h2StreamSenderContext is h2SenderContext that also claims a stream slot
// (see connpool.Pool.AcquireStream). The caller must call Do on the returned
// sender, which releases the slot.
func (p *httpPeer) h2StreamSenderContext(ctx context.Context) (sender, error) {
	return p.h2SenderFor(ctx, true)
}

func (p *httpPeer) h2SenderFor(ctx context.Context, claimStream bool) (sender, error) {
	pool, err := p.h2PoolForUse()
	if err != nil {
		return nil, err
	}
	var w *connpool.Wrapper[*http2.ClientConn]
	if claimStream {
		w, err = pool.AcquireStream(ctx)
	} else {
		w, err = pool.AcquireConn(ctx)
	}
	if err != nil {
		if errors.Is(err, connpool.ErrStopped) {
			select {
			case <-p.released:
				return nil, errH2PeerReleased
			default:
				return nil, errH2TransportStopping
			}
		}
		return nil, err
	}
	p.countH2ActivePeer()
	return &h2ConnSender{
		wrapper:       w,
		pool:          pool,
		observer:      p.transport.h2Observer(w.Conn),
		streamClaimed: claimStream,
	}, nil
}

// h2PoolForUse returns this peer's HTTP/2 connection pool, creating it empty
// on first use. The pool dials on demand (AcquireConn) or when warmed.
func (p *httpPeer) h2PoolForUse() (*connpool.Pool[*http2.ClientConn], error) {
	if pool := p.loadH2Pool(); pool != nil {
		return pool, nil
	}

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
	// A new connection is not ready until it answers a ping (see
	// watchH2Conn), but may still be used if nothing better is available.
	pool.ReadyNow = func(*http2.ClientConn) bool { return false }
	// Start with no connections: a failed initial dial in Pool.Start would
	// cancel the pool permanently. Start cannot fail with a count of 0.
	_ = pool.Start(0, false)
	p.h2Pool.Store(pool)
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

// warmH2 asks, once per peer, for the peer's HTTP/2 pool to be dialed as soon
// as the transport is running, so the first request does not pay for the dial.
// It is called with the transport's lock held when an HTTP/2 outbound retains
// the peer; peers used only by HTTP/1 outbounds are not warmed, since they may
// not speak HTTP/2.
//
// Before the transport starts it only records the request: Transport.Start
// warms the peers that asked. That way a transport that is never started has
// no goroutine waiting for it to.
func (p *httpPeer) warmH2() {
	if !p.h2WarmRequested.CompareAndSwap(false, true) {
		return
	}
	if p.transport.h2WarmStarted {
		p.startWarmH2()
	}
}

// startWarmH2 starts the goroutine that warms the peer's HTTP/2 pool. The
// transport lock is held, and the transport is starting or running.
func (p *httpPeer) startWarmH2() {
	p.transport.connectorsGroup.Add(1)
	go p.warmH2Pool()
}

// warmH2Pool creates the pool and calls Pool.Warm once the transport is
// running. A failed warm-up leaves the pool empty, as if it had not been
// warmed.
func (p *httpPeer) warmH2Pool() {
	defer p.transport.connectorsGroup.Done()
	// Started only once the transport is starting, so this does not wait for
	// anyone to start it: Start is returning. Stop waits for Start before it
	// waits on connectorsGroup.
	<-p.transport.once.Started()
	select {
	case <-p.released:
		return
	default:
	}
	if !p.transport.once.IsRunning() {
		return
	}
	pool, err := p.h2PoolForUse()
	if err != nil {
		return
	}
	pool.Warm()
}

// startH2Monitor starts the pool's scaling monitor (scale-down, idle cleanup,
// and min-fill). The monitor runs when scaling is on at startup, or when a live
// provider may turn it on later (and, if live config turns scaling off, to wind
// extra connections down). With neither, it would only add an idle per-peer
// ticker.
//
// It is started from watchH2Conn once the pool has its first connection, so
// the monitor's immediate min-fill pass does not race the first dial.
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

// watchH2Conn is h2Pool's OnConnAdded callback and runs for the connection's
// lifetime. It:
//
//   - marks the connection ready once a ping is answered (which also means the
//     peer's SETTINGS have arrived). A connection that never answers is marked
//     failed, starting dial backoff, and retired;
//   - retires the connection on GOAWAY, close, or an unanswered ping. Pings are
//     sent on every poll so a silently vanished peer is noticed within
//     defaultH2ConnHealthPollInterval + defaultHTTP2PingTimeout.
//
// Deaths are signalled immediately by h2ConnDeaths; polling State covers
// anything that is not, since http2.ClientConn has no wait-for-state-change.
// Once the wrapper is cancelled it closes the connection and removes it from
// the pool, per the OnConnAdded contract.
func (p *httpPeer) watchH2Conn(w *connpool.Wrapper[*http2.ClientConn]) {
	pool := p.loadH2Pool()
	p.countH2ActivePeer()
	p.startH2Monitor(pool)
	obs := p.transport.h2Observer(w.Conn)
	if obs != nil {
		// watchH2Conn owns cleanup of the observer so it remains readable
		// after peer close until the watcher exits.
		obs.clearOnClose()
		defer p.transport.forgetH2Observer(w.Conn)
	}
	deaths := p.transport.h2ConnDeaths()
	dead := deaths.watchWithObserver(w.Conn, obs)
	defer deaths.forget(w.Conn)
	pingTimeout := defaultHTTP2PingTimeout
	seenSettingsFrom := func(st http2.ClientConnState) bool {
		if obs != nil {
			return obs.hasSeenSettings()
		}
		return st.MaxConcurrentStreams > 0
	}
	isClosing := func(st http2.ClientConnState) bool {
		return st.Closing || (obs != nil && obs.gotGoAway())
	}

	// Pings and State polls run in their own goroutines: State takes x/net's
	// write mutex, which a write stuck on an unresponsive peer can hold until
	// the connection closes, and that must not block this loop. At most one of
	// each is in flight; both are joined after w.Conn.Close() on exit.
	type pingResult struct {
		err          error
		goAway       bool
		closed       bool
		seenSettings bool
	}
	type pollResult struct {
		closed       bool
		closing      bool
		seenSettings bool
	}
	pinged := make(chan pingResult, 1)
	polled := make(chan pollResult, 1)
	pinging := false
	polling := false
	deadSeen := false
	var bgWg sync.WaitGroup
	ping := func() {
		pinging = true
		bgWg.Add(1)
		go func() {
			defer bgWg.Done()
			err := pingH2Conn(w.Context(), w.Conn, pingTimeout)
			// Skip State on timeout or cancellation: it may block on the write
			// mutex and delay retiring past pingTimeout.
			var goAway, closed, seenSettings bool
			if err != nil && w.Context().Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				st := w.Conn.State()
				goAway, closed, seenSettings = isClosing(st), st.Closed, seenSettingsFrom(st)
			}
			pinged <- pingResult{err: err, goAway: goAway, closed: closed, seenSettings: seenSettings}
		}()
	}
	poll := func() {
		polling = true
		bgWg.Add(1)
		go func() {
			defer bgWg.Done()
			st := w.Conn.State()
			polled <- pollResult{closed: st.Closed, closing: isClosing(st), seenSettings: seenSettingsFrom(st)}
		}()
	}
	ping()

	ticker := time.NewTicker(defaultH2ConnHealthPollInterval)
	defer ticker.Stop()
	for {
		select {
		case r := <-pinged:
			pinging = false
			switch {
			case r.err == nil:
				// Mark ready even if drained meanwhile (it did connect), but not
				// once retiring or closing.
				if st := w.GetState(); st != connpool.StateRetiring && st != connpool.StateClosing {
					pool.MarkReady(w)
				}
			case w.Context().Err() == nil && r.goAway:
				// Same handling as a death notification; whichever comes first
				// wins.
				retireClosedH2ConnState(pool, w, r.closed, r.seenSettings)
			case w.Context().Err() == nil:
				// No answer. Count it as a failed connect (start backoff)
				// unless the peer spoke HTTP/2 and carried a request before
				// breaking the connection: then the peer is alive, and the
				// request's own retry paces what follows. MarkFailed ignores
				// connections that were ever ready.
				err := fmt.Errorf("http2 connection did not answer ping: %w", r.err)
				if errors.Is(r.err, context.DeadlineExceeded) || !w.Used() || !r.seenSettings {
					pool.MarkFailed(w, err)
				}
				pool.Retire(w, err)
			}
		case <-dead:
			dead = nil
			deadSeen = true
			// If seenSettings cannot change the MarkFailed decision, retire
			// now. Otherwise poll State off-loop first, so a connection to a
			// non-HTTP/2 peer is marked failed before Retire's replacement
			// dial.
			if w.EverReady() || !w.Used() {
				retireClosedH2ConnState(pool, w, false, false)
				if w.StreamCount() > 0 && !polling {
					poll()
				}
			} else if !polling {
				poll()
			}
		case r := <-polled:
			polling = false
			// Not CanTakeNewRequest: it is also false for a healthy
			// connection at its stream limit.
			if r.closed || r.closing || deadSeen {
				retireClosedH2ConnState(pool, w, r.closed, r.seenSettings)
			}
		case <-ticker.C:
			if !polling {
				poll()
			}
			// Ping independently of the poll, which may be stuck on the
			// write mutex exactly when the peer has stopped answering.
			if !pinging && w.IsActive() {
				ping()
			}
		case <-w.Context().Done():
			w.Conn.Close()
			bgWg.Wait()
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
	// Tear down this peer's dedicated HTTP/2 connection pool, if h2PoolForUse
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

// retireClosedH2ConnState retires a connection whose peer sent GOAWAY or that
// broke. closed and seenSettings come from the connection's State, which the
// caller reads off the watch loop (State can block on x/net's write mutex).
//
// A never-ready connection is also marked failed if it never carried a request
// or never received SETTINGS (i.e. the peer may not speak HTTP/2), so such a
// peer is not redialed in a tight loop.
//
// A closed connection is cancelled at once rather than waiting for its
// in-flight count to drain: nothing on it can make progress, and a caller that
// never closes a response body would otherwise pin it forever.
func retireClosedH2ConnState(pool *connpool.Pool[*http2.ClientConn], w *connpool.Wrapper[*http2.ClientConn], closed, seenSettings bool) {
	if !w.EverReady() && (!w.Used() || !seenSettings) {
		pool.MarkFailed(w, errH2ConnClosed)
	}
	pool.Retire(w, errH2ConnClosed)
	if closed && w.StreamCount() > 0 {
		w.Cancel()
	}
}

// pingH2Conn sends a ping on cc and waits up to timeout for the answer. It
// returns early, with ctx's error, if ctx is done first.
func pingH2Conn(ctx context.Context, cc *http2.ClientConn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return cc.Ping(ctx)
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
