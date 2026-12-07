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

package connpool

import (
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// defaultScalingMonitorInterval is both the default and the minimum allowed
// interval for the scaling monitor. Values below this would cause excessive
// pool churn and are clamped at runtime.
const defaultScalingMonitorInterval = 30 * time.Second

// runScalingMonitor runs as a background goroutine for the lifetime of the
// pool. It periodically evaluates whether connections should be added or
// removed. It exits when the pool's context is cancelled (via Stop).
//
// The caller has already accounted for this goroutine in connWg;
// runScalingMonitor calls connWg.Done on exit.
func (p *Pool[T]) runScalingMonitor() {
	defer p.connWg.Done()

	// Apply live MinConnections / idle cleanup without waiting for the first tick.
	if p.Logger != nil {
		p.EvaluateScaling()
	}

	timer := time.NewTimer(p.scalingMonitorInterval())
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			p.EvaluateScaling()
			timer.Reset(p.scalingMonitorInterval())
		case <-p.ctx.Done():
			return
		}
	}
}

// scalingMonitorInterval returns the wait until the next monitor pass.
// Changes to Config's ScalingMonitorInterval are picked up here; values under
// the minimum are still clamped so a config flap cannot thrash the pool.
func (p *Pool[T]) scalingMonitorInterval() time.Duration {
	interval := p.Config().ScalingMonitorInterval
	switch {
	case interval <= 0:
		return defaultScalingMonitorInterval
	case interval < defaultScalingMonitorInterval:
		if p.Logger != nil && p.intervalClampWarned.CompareAndSwap(false, true) {
			p.Logger.Warn(p.LogPrefix+": scalingMonitorInterval is below the minimum; clamping to avoid pool thrashing",
				zap.Duration("configured", interval),
				zap.Duration("effective", defaultScalingMonitorInterval),
				zap.String("peer", p.ID))
		}
		return defaultScalingMonitorInterval
	default:
		p.intervalClampWarned.Store(false)
		return interval
	}
}

// EvaluateScaling runs one monitor pass: fill to MinConnections (when scaling
// is enabled), idle cleanup, then a scale-down check.
func (p *Pool[T]) EvaluateScaling() {
	cfg := p.Config()
	if cfg.DynamicScalingEnabled {
		p.ensureMinConnections()
	}
	p.CleanupIdleConns()
	p.MaybeScaleDown()
	p.sampleStreamMetrics()
}

// sampleStreamMetrics records the aggregate load metrics once per monitor pass,
// after scaling decisions, so every pool contributes the same number of samples
// per interval per connection rather than one weighted by scale events.
//
// Each active connection's in-flight request count and utilization are banded
// and published to the shared per-band gauges. When the pool has a StreamState,
// the streams open and requests pending on every connection (draining ones
// still carry streams) are published to the shared gauges, and each active
// connection's open streams are banded and published as well.
func (p *Pool[T]) sampleStreamMetrics() {
	maxStreams := p.Config().MaxConcurrentStreams
	var streams, pending int64
	var inFlight []int32
	var open []int
	for _, c := range p.LoadConns() {
		if c.IsActive() {
			inFlight = append(inFlight, c.StreamCount())
		}
		if p.StreamState == nil {
			continue
		}
		active, queued, ok := p.StreamState(c.Conn)
		if !ok {
			continue
		}
		streams += int64(active)
		pending += int64(queued)
		if c.IsActive() {
			open = append(open, active)
		}
	}
	p.metrics.SetLoadBands(LoadBands(inFlight, maxStreams))
	if p.StreamState != nil {
		p.metrics.SetStreams(streams, pending)
		p.metrics.SetStreamBands(StreamBands(open))
	}
}

// StartMonitor starts the background scale-down/idle/min-fill loop if it is
// not already running. It is for pools whose first connection is dialed
// lazily after Start (Start(0, false)): starting the monitor only once that
// connection exists keeps the monitor's immediate min-fill pass from dialing
// concurrently with the caller's own first dial. It is a no-op once the pool
// is stopping or the monitor has already started.
func (p *Pool[T]) StartMonitor() { p.startScalingMonitor() }

// startScalingMonitor starts the background scale-down/idle/min-fill loop once.
func (p *Pool[T]) startScalingMonitor() {
	p.addingCount.Add(1)
	defer p.addingCount.Add(-1)
	if p.ctx.Err() != nil || p.shutdownStarted.Load() {
		return
	}
	if !p.monitorStarted.CompareAndSwap(false, true) {
		return
	}
	p.connWg.Add(1)
	go p.runScalingMonitor()
}

// minConnectionTarget is the fill floor for active connections, capped by
// MaxConnections. It is 0 when scaling is off so fill/scale-up do not grow
// the pool.
func minConnectionTarget(cfg Config) int {
	if !cfg.DynamicScalingEnabled || cfg.MinConnections < 1 {
		return 0
	}
	if cfg.MaxConnections > 0 && cfg.MinConnections > cfg.MaxConnections {
		return cfg.MaxConnections
	}
	return cfg.MinConnections
}

// ScaleDownFloor is how many active connections MaybeScaleDown will keep.
// Scaling on uses MinConnections capped by MaxConnections. Scaling off, or a
// zero MinConnections, keeps a single connection so extras still wind down.
// It is also the natural number of connections to dial at startup.
func ScaleDownFloor(cfg Config) int {
	if n := minConnectionTarget(cfg); n > 0 {
		return n
	}
	return 1
}

func (p *Pool[T]) activeConnCount() int {
	n := 0
	for _, c := range p.LoadConns() {
		if c.IsActive() {
			n++
		}
	}
	return n
}

// ensureMinConnections reactivates idle/draining connections, then dials,
// until the pool meets MinConnections.
func (p *Pool[T]) ensureMinConnections() {
	if p.activeConnCount() >= minConnectionTarget(p.Config()) {
		return
	}
	if !atomic.CompareAndSwapInt32(&p.isScaling, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&p.isScaling, 0)
	if p.shutdownStarted.Load() || p.ctx.Err() != nil {
		return
	}
	p.fillToMinConnections()
}

// fillToMinConnections grows active connections to the MinConnections floor.
// Idle and draining connections are reused before dialing. Caller must hold
// isScaling (or be the only scale-up worker).
func (p *Pool[T]) fillToMinConnections() {
	reactivated := 0
	dialed := 0
	for {
		if p.ctx.Err() != nil {
			return
		}
		cfg := p.Config()
		target := minConnectionTarget(cfg)
		if target < 1 || p.activeConnCount() >= target {
			break
		}
		if p.ReactivateIdleConn() {
			reactivated++
			p.metrics.IncIdleReactivation()
			continue
		}
		if cfg.MaxConnections > 0 && p.connectionCount() >= cfg.MaxConnections {
			break
		}
		if _, err := p.AddConn(); err != nil {
			if p.ctx.Err() != nil {
				// The pool is stopping and cut the dial short; the destination
				// did not refuse it.
				return
			}
			backoff := p.noteDialFailure()
			p.Logger.Warn(p.LogPrefix+": failed to fill connection pool to minConnections",
				zap.String("peer", p.ID),
				zap.Int("minConnections", target),
				zap.Duration("backoff", backoff),
				zap.Error(err))
			return
		}
		p.noteDialSuccess()
		dialed++
		p.metrics.IncScaleUp()
	}
	if reactivated > 0 || dialed > 0 {
		cfg := p.Config()
		p.Logger.Info(p.LogPrefix+": scaling up connection pool; filling minConnections",
			zap.String("peer", p.ID),
			zap.Int("reactivated", reactivated),
			zap.Int("dialed", dialed),
			zap.Int("minConnections", minConnectionTarget(cfg)),
			zap.Int("active_connections", p.activeConnCount()),
			zap.Int("total_connections", p.connectionCount()))
		p.RefreshMetrics()
	}
}

// MaybeScaleDown checks whether the pool can be reduced by one connection.
// A connection that is not ready is given up first, as long as the ready ones
// can carry the load without it (see dropNotReadyConn). Otherwise, when scaling
// is on, a connection is marked draining only if the remaining active
// connections can absorb current load without crossing the hysteresis band, and
// never below ScaleDownFloor. Only connections that are ready count toward
// that. When scaling is off, extras drain toward 1 regardless of load;
// in-flight streams finish on the draining connection, then the idle timeout
// closes it.
// Lock-free read path: loads an immutable snapshot via atomic.Pointer.Load().
// The state mutation uses TransitionState so that concurrent reactivation by
// TryScaleUp is mutually exclusive with the draining transition.
func (p *Pool[T]) MaybeScaleDown() {
	cfg := p.Config()

	// Connections that are not ready carry nothing, so they are not capacity.
	// While some connection is ready they are the first to give up, and the
	// ones that are ready are what the rest of this decision is about. If none
	// is ready, which is what a pool sees while its destination is unreachable,
	// all of them are considered.
	conns := p.LoadConns()
	active := make([]*Wrapper[T], 0, len(conns))
	var ready []*Wrapper[T]
	for _, c := range conns {
		if c.IsActive() {
			active = append(active, c)
			if c.IsReady() {
				ready = append(ready, c)
			}
		}
	}
	floor := ScaleDownFloor(cfg)
	notReady := 0
	if len(ready) > 0 {
		notReady = len(active) - len(ready)
		if notReady > 0 && len(active) > floor && p.dropNotReadyConn(cfg, active, ready) {
			return
		}
		active = ready
	}

	if len(active) <= floor {
		return
	}

	var totalStreams int32
	for _, c := range active {
		totalStreams += c.StreamCount()
	}

	// When scaling is on, only drain if the remaining connections can absorb
	// current load without crossing the hysteresis band (prevents oscillation
	// near the scale-up boundary). When scaling is off, skip that guard so
	// extras still drain toward 1; in-flight streams finish on the draining
	// connection.
	scaleDownThreshold := int32(float64(cfg.MaxConcurrentStreams) * (cfg.ScaleUpThreshold - cfg.ScaleDownGap))
	if cfg.DynamicScalingEnabled {
		capacityAfterDrain := scaleDownThreshold * int32(len(active)-1)
		if totalStreams >= capacityAfterDrain {
			return
		}
	}

	// Scaling on: drain the most-loaded conn so survivors keep burst capacity.
	// Scaling off: drain the least-loaded extra so traffic stays on the busy one.
	var target *Wrapper[T]
	for _, c := range active {
		if target == nil {
			target = c
			continue
		}
		if cfg.DynamicScalingEnabled {
			if c.StreamCount() > target.StreamCount() {
				target = c
			}
		} else if c.StreamCount() < target.StreamCount() {
			target = c
		}
	}
	if target == nil {
		return
	}

	// Use CAS so that a concurrent reactivation by TryScaleUp cannot race
	// with this draining transition on the same connection.
	if !target.TransitionState(StateActive, StateDraining) {
		return
	}

	// Logged at Info so pool scaling can be debugged from logs: connection pool
	// metrics are aggregated across peers (not tagged by peer), so the per-pool
	// detail lives here instead. Logs can safely carry the pool ID without the
	// cardinality concerns that affect metrics.
	p.Logger.Info(p.LogPrefix+": scaling down connection pool; marked connection for draining",
		zap.String("peer", p.ID),
		zap.Int("active_connections_before", len(active)),
		zap.Int("active_connections_after", len(active)-1),
		zap.Int("not_ready_connections", notReady),
		zap.Int32("total_streams", totalStreams),
		zap.Int32("drained_conn_stream_count", target.StreamCount()),
		zap.Int32("scale_down_threshold", scaleDownThreshold))
	p.metrics.IncScaleDown()
	p.RefreshMetrics()
}

// dropNotReadyConn gives up one active connection that is not ready, if the
// connections that are ready can carry the load without it, and reports whether
// it did. active holds every active connection, and ready the ones of them that
// are ready. The connection is taken out of rotation and, when no request is
// waiting on it, cancelled at once, so that it is closed and leaves the pool:
// unlike a ready connection it would never be reactivated, so it would only
// hold one of the MaxConnections slots until the idle timeout.
func (p *Pool[T]) dropNotReadyConn(cfg Config, active, ready []*Wrapper[T]) bool {
	perConn := int32(float64(cfg.MaxConcurrentStreams)*cfg.ScaleUpThreshold) - 1
	if perConn < 1 {
		perConn = 1
	}
	var inFlight int32
	for _, c := range ready {
		inFlight += c.StreamCount()
	}
	if int((inFlight+perConn-1)/perConn) > len(ready) {
		return false
	}
	for _, c := range active {
		if c.IsReady() || !c.TransitionState(StateActive, StateDraining) {
			continue
		}
		if c.StreamCount() == 0 {
			c.Cancel()
		}
		p.Logger.Info(p.LogPrefix+": scaling down connection pool; dropped a connection that is not ready",
			zap.String("peer", p.ID),
			zap.Int("active_connections_before", len(active)),
			zap.Int("active_connections_after", len(active)-1),
			zap.Int("ready_connections", len(ready)),
			zap.Int32("total_streams", inFlight))
		p.metrics.IncScaleDown()
		p.RefreshMetrics()
		return true
	}
	return false
}

// CleanupIdleConns advances draining connections with zero streams to the idle
// state, and cancels connections that have exceeded the idle timeout so their
// watcher goroutines can close and remove them.
// It skips closing idle connections while a scale-up is in progress so that
// TryScaleUp can reactivate them instead of dialing a new connection.
// All state transitions use TransitionState so they are mutually exclusive
// with concurrent reactivation by TryScaleUp:
//
//	Time 1 CleanupIdleConns: reads isScaling==0, adds c to toClose
//	Time 2 TryScaleUp:       CAS isScaling 0->1, reactivates c (idle->active)
//	Time 3 CleanupIdleConns: TransitionState(idle->closing) fails -> skips cancel
func (p *Pool[T]) CleanupIdleConns() {
	// If a scale-up goroutine is running, hold off -- idle connections may be
	// reactivated by TryScaleUp instead of being closed.
	if atomic.LoadInt32(&p.isScaling) == 1 {
		return
	}

	now := time.Now()
	idleTimeout := p.Config().IdleTimeout

	conns := p.LoadConns()
	var drained []*Wrapper[T]
	var toClose []*Wrapper[T]
	for _, c := range conns {
		if c.GetState() == StateDraining && c.StreamCount() == 0 {
			drained = append(drained, c)
		} else if c.GetState() == StateIdle && !c.IdleSince().IsZero() &&
			now.Sub(c.IdleSince()) >= idleTimeout {
			toClose = append(toClose, c)
		}
	}

	// Use CAS for the draining->idle transition so a concurrent reactivation
	// by TryScaleUp (idle->active) cannot race on the same connection.
	for _, c := range drained {
		if c.TransitionState(StateDraining, StateIdle) {
			c.setIdleNow()
		}
	}

	for _, c := range toClose {
		// Claim the connection for closure via CAS before calling Cancel.
		// If TryScaleUp wins the CAS first (idle->active), we skip this
		// connection -- it has been reactivated and must not be cancelled.
		if !c.TransitionState(StateIdle, StateClosing) {
			continue
		}
		p.metrics.IncClosed()
		// Info: closing an idle connection shrinks the pool, so surface it in
		// logs for scaling debuggability (metrics are not tagged by peer).
		p.Logger.Info(p.LogPrefix+": scaling down connection pool; closing idle connection after timeout",
			zap.String("peer", p.ID),
			zap.Duration("idle_duration", now.Sub(c.IdleSince())),
			zap.Int("total_connections", p.connectionCount()))
		// Cancelling the wrapper context causes the per-connection watcher to
		// exit, which closes the underlying connection and removes the
		// wrapper from the pool.
		c.Cancel()
	}

	if len(drained) > 0 || len(toClose) > 0 {
		p.RefreshMetrics()
	}
}

// TryScaleUp triggers a background goroutine to satisfy the need for more
// connection capacity. It receives leastLoadedConn -- the connection with the
// fewest active streams, as selected by PickConn. If even the least-loaded
// connection is at or above the scale-up threshold then all connections are
// over budget and the pool needs to grow. How many more connections the load
// calls for is worked out from the requests in flight (see connsNeeded). The
// goroutine first reactivates idle connections to meet that, avoiding dials,
// and dials the rest, in parallel and at most maxParallelDials in a round,
// subject to the MaxConnections cap. New connections are published as soon as
// they are dialed, and count toward what the pool has while they connect (see
// connsNeeded). After a failed round of dials it stays away from dialing for a
// growing backoff (see noteDialFailure), so a destination that refuses
// connections is not dialed on every request.
// isScaling is atomically set to 1 on entry (via CAS) and reset to 0 when
// the goroutine finishes, which is after every dial it started has finished.
// This serves a dual purpose: it ensures at most one scale-up goroutine runs
// at a time, and it signals CleanupIdleConns to hold off closing idle
// connections while a reactivation may be in progress.
func (p *Pool[T]) TryScaleUp(leastLoadedConn *Wrapper[T]) {
	cfg := p.Config()
	if !cfg.DynamicScalingEnabled {
		return
	}

	threshold := int32(float64(cfg.MaxConcurrentStreams) * cfg.ScaleUpThreshold)
	needMin := p.activeConnCount() < minConnectionTarget(cfg)
	needLoad := leastLoadedConn != nil && leastLoadedConn.StreamCount() >= threshold
	if !needMin && !needLoad {
		return
	}
	// A destination that just refused a dial is not dialed again on every
	// request (see noteDialFailure). Reusing a connection the pool already has
	// dials nothing, so that stays possible while backing off.
	if p.inScaleUpBackoff() && !p.hasReactivatableConn() {
		return
	}

	// Set isScaling to 1 (from 0) to claim the scale-up slot.
	// If another goroutine already holds it, bail out.
	if !atomic.CompareAndSwapInt32(&p.isScaling, 0, 1) {
		return
	}
	p.addingCount.Add(1)
	defer p.addingCount.Add(-1)
	if p.shutdownStarted.Load() || p.ctx.Err() != nil {
		atomic.StoreInt32(&p.isScaling, 0)
		return
	}

	p.connWg.Add(1)
	go func() {
		defer func() {
			atomic.StoreInt32(&p.isScaling, 0)
			p.connWg.Done()
		}()

		if p.ctx.Err() != nil {
			return
		}

		// A round that starts while backing off is there to reuse a connection
		// (see the gate above), and dials nothing.
		if p.inScaleUpBackoff() {
			p.reactivateWhileBackingOff()
			return
		}

		p.fillToMinConnections()
		// A dial of the fill that failed started a backoff, and the load is not
		// dialed for in the same round: the destination has just refused, and
		// the fill has already reused every connection there was.
		if p.inScaleUpBackoff() {
			return
		}
		cfg := p.Config()
		if !cfg.DynamicScalingEnabled {
			return
		}
		// Min-fill may have reactivated or dialed; re-read the least-loaded
		// active conn so we do not dial again from a stale snapshot.
		leastLoadedConn := p.PickConn()
		if leastLoadedConn == nil {
			return
		}
		threshold := int32(float64(cfg.MaxConcurrentStreams) * cfg.ScaleUpThreshold)
		if leastLoadedConn.StreamCount() < threshold {
			return
		}

		need := p.connsNeeded(cfg)
		if need <= 0 {
			return
		}

		// Prefer reactivating idle connections over dialing new ones.
		reactivated := 0
		for reactivated < need && p.ReactivateIdleConn() {
			reactivated++
			p.metrics.IncIdleReactivation()
		}
		if reactivated > 0 {
			// Logged at Info so pool scaling is debuggable from logs (metrics
			// are aggregated across peers and not tagged by peer).
			p.Logger.Info(p.LogPrefix+": scaling up connection pool; reactivated idle connections",
				zap.String("peer", p.ID),
				zap.Int("reactivated", reactivated),
				zap.Int32("active_conn_stream_count", leastLoadedConn.StreamCount()),
				zap.Int32("scale_up_threshold", threshold),
				zap.Int("total_connections", p.connectionCount()))
			p.RefreshMetrics()
			need -= reactivated
			if need <= 0 {
				return
			}
		}

		// Nothing left to reuse; dial what the load still calls for, if below
		// the cap.
		room := cfg.MaxConnections - p.connectionCount()
		if room <= 0 {
			p.metrics.IncScaleUpBlocked()
			if p.atMaxConnectionsLogged.CompareAndSwap(false, true) {
				p.Logger.Info(p.LogPrefix+": cannot scale up connection pool; at max connections",
					zap.String("peer", p.ID),
					zap.Int("total_connections", p.connectionCount()),
					zap.Int("max_connections", cfg.MaxConnections))
			}
			return
		}

		p.dialConns(min(need, room, maxParallelDials), leastLoadedConn, threshold)
	}()
}

// connsNeeded returns how many more connections the load on the pool calls for:
// enough that the requests in flight, spread evenly, leave every connection
// below the scale-up threshold, which is the size the pool settles at when it
// adds one connection per trigger. One connection per scale-up trigger would
// ramp too slowly for a load that is far over what the pool can carry, and
// dialing is not free, so the count follows the load rather than a fixed step,
// but it does not ask for more than that size.
//
// Every active connection counts, including one that is still connecting: it
// is capacity on its way, and not counting it would dial again for the same
// load on the next trigger, while the connections dialed for it are still
// coming up. A connection that stays not ready is left to its transport, which
// keeps retrying it (grpc-go reconnects with its own backoff), and is not
// replaced here. The result is zero or less when the connections the pool has
// cover the load. A threshold under two streams per connection cannot be sized
// against, and asks for one.
func (p *Pool[T]) connsNeeded(cfg Config) int {
	// A connection asks for another one once it holds the threshold's worth of
	// streams (see TryScaleUp), so each is given one fewer.
	perConn := int32(float64(cfg.MaxConcurrentStreams)*cfg.ScaleUpThreshold) - 1
	if perConn < 1 {
		return 1
	}
	var active, inFlight int32
	for _, c := range p.LoadConns() {
		if c.IsActive() {
			inFlight += c.StreamCount()
			active++
		}
	}
	want := (inFlight + perConn - 1) / perConn
	return int(want - active)
}

// dialConns dials n connections at once, each published as soon as Dial
// returns, and reports the outcome: successes are counted as scale-ups and end
// any backoff; a round in which every dial failed starts or lengthens one. It
// returns once every dial has finished, so the caller's hold on isScaling
// covers all of them. For a transport whose Dial connects in the background,
// that is as soon as the connections have been started; one that is slow to
// connect is not a failed dial.
func (p *Pool[T]) dialConns(n int, leastLoadedConn *Wrapper[T], threshold int32) {
	errs := make([]error, n)
	if n == 1 {
		_, errs[0] = p.AddConn()
	} else {
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = p.AddConn()
			}()
		}
		wg.Wait()
	}

	opened := 0
	var firstErr error
	for _, err := range errs {
		switch {
		case err == nil:
			opened++
		case firstErr == nil:
			firstErr = err
		}
	}
	if opened > 0 {
		p.noteDialSuccess()
		for range opened {
			p.metrics.IncScaleUp()
		}
		// Logged at Info so pool scaling is debuggable from logs (metrics
		// are aggregated across peers and not tagged by peer).
		p.Logger.Info(p.LogPrefix+": scaling up connection pool; opened new connections",
			zap.String("peer", p.ID),
			zap.Int("opened", opened),
			zap.Int32("active_conn_stream_count", leastLoadedConn.StreamCount()),
			zap.Int32("scale_up_threshold", threshold),
			zap.Int("total_connections", p.connectionCount()))
	}
	// A dial that fails because the pool is stopping was cut short, not
	// refused: it is not a failed round, and not worth a warning.
	if firstErr != nil && p.ctx.Err() == nil {
		var backoff time.Duration
		if opened == 0 {
			backoff = p.noteDialFailure()
		}
		p.Logger.Warn(p.LogPrefix+": failed to scale up connection pool",
			zap.String("peer", p.ID),
			zap.Int("requested", n),
			zap.Int("failed", n-opened),
			zap.Duration("backoff", backoff),
			zap.Error(firstErr))
	}
}

// ReactivateIdleConn finds a connection to bring back to active, avoiding an
// unnecessary dial. It prefers idle connections (zero in-flight streams) over
// draining ones (streams still in flight), and uses CAS so that a concurrent
// CleanupIdleConns cannot cancel a connection that is being reactivated.
// Only one ReactivateIdleConn call runs at a time (guarded by the isScaling
// CAS in TryScaleUp).
//
// A connection that is not ready (see Wrapper.IsReady) is never reactivated:
// it could not carry the requests the reactivation is for, and one that was
// given up because it was not ready would otherwise be brought back to take
// requests again.
// Returns true if a connection was reactivated.
func (p *Pool[T]) ReactivateIdleConn() bool {
	conns := p.LoadConns()

	// First pass: prefer idle connections (no in-flight streams, cheapest to
	// reactivate).
	for _, c := range conns {
		// Only reactivate if the connection context is still live; a cancelled
		// context means CleanupIdleConns has already scheduled it for closure.
		if c.GetState() == StateIdle && c.ctx.Err() == nil && c.IsReady() {
			if c.TransitionState(StateIdle, StateActive) {
				atomic.StoreInt64(&c.lastIdleAtNano, 0)
				return true
			}
		}
	}

	// Second pass: reactivate a draining connection if no idle one is available.
	// A draining connection still has in-flight streams but can accept new ones
	// once reactivated, preventing accumulation of stuck draining connections
	// under sustained load.
	for _, c := range conns {
		if c.GetState() == StateDraining && c.ctx != nil && c.ctx.Err() == nil && c.IsReady() {
			if c.TransitionState(StateDraining, StateActive) {
				return true
			}
		}
	}

	return false
}

// reactivateWhileBackingOff is a scale-up round during a backoff: it brings
// back one idle or draining connection, if there is one, and dials nothing.
func (p *Pool[T]) reactivateWhileBackingOff() {
	if !p.ReactivateIdleConn() {
		return
	}
	p.Logger.Info(p.LogPrefix+": scaling up connection pool; reactivated idle connection",
		zap.String("peer", p.ID),
		zap.Int("total_connections", p.connectionCount()))
	p.metrics.IncIdleReactivation()
	p.RefreshMetrics()
}

// hasReactivatableConn reports whether ReactivateIdleConn has a connection to
// bring back: an idle or draining one that is ready and whose context is still
// live.
func (p *Pool[T]) hasReactivatableConn() bool {
	for _, c := range p.LoadConns() {
		if s := c.GetState(); (s == StateIdle || s == StateDraining) && c.ctx != nil && c.ctx.Err() == nil && c.IsReady() {
			return true
		}
	}
	return false
}

// RefreshMetrics scans the pool and updates the active, draining, and idle
// connection gauges.
func (p *Pool[T]) RefreshMetrics() {
	conns := p.LoadConns()
	var active, draining, idle int64
	for _, c := range conns {
		switch c.GetState() {
		case StateActive:
			active++
		case StateDraining:
			draining++
		case StateIdle:
			idle++
		}
	}
	p.metrics.SetCounts(active, draining, idle)
	if p.connectionCount() < p.Config().MaxConnections {
		p.atMaxConnectionsLogged.Store(false)
	}
}
