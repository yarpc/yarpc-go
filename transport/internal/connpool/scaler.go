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

// maxParallelDials is the most connections the pool dials at the same time.
const maxParallelDials = 4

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

// EvaluateScaling runs one monitor pass: fill to the floor, idle cleanup, then
// a scale-down check. The floor is MinConnections when scaling is on and one
// connection otherwise. An empty pool is filled either way.
func (p *Pool[T]) EvaluateScaling() {
	p.ensureMinConnections()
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
// until the pool meets ScaleDownFloor. Scaling on fills to MinConnections.
// Scaling off, or a zero MinConnections, fills to one so the pool is never
// left with nothing.
func (p *Pool[T]) ensureMinConnections() {
	if p.activeConnCount() >= ScaleDownFloor(p.Config()) {
		return
	}
	if !atomic.CompareAndSwapInt32(&p.isScaling, 0, 1) {
		return
	}
	// Deferred first so that it runs after the slot is released.
	defer p.replenishIfWanted()
	defer atomic.StoreInt32(&p.isScaling, 0)
	if p.shutdownStarted.Load() || p.ctx.Err() != nil {
		return
	}
	p.fillToMinConnections()
}

// Replenish refills the pool to ScaleDownFloor in the background and returns
// at once. Idle and draining connections are reactivated before dialing. On
// dial failure it waits out the backoff and retries until the pool reaches
// its floor or stops, so a peer that stays down is redialed indefinitely,
// with the backoff capped at dialBackoffMax.
func (p *Pool[T]) Replenish() {
	if p.activeConnCount() >= ScaleDownFloor(p.Config()) {
		return
	}
	// Set before the CAS so a worker releasing isScaling cannot miss it.
	p.fillWanted.Store(true)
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
		defer p.connWg.Done()
		p.runRefill()
	}()
}

// runRefill runs refills for a worker that holds isScaling, and releases it
// when there is nothing left to do. It goes round again for a Replenish that
// came in while the slot was held. A refill that has to wait out the dial
// backoff ends the worker without releasing the slot: its timer holds it and
// calls runRefill again (see waitOutBackoff).
func (p *Pool[T]) runRefill() {
	for {
		p.fillWanted.Store(false)
		if p.refill() {
			return
		}
		atomic.StoreInt32(&p.isScaling, 0)
		if !p.fillWanted.Load() || p.ctx.Err() != nil {
			return
		}
		if !atomic.CompareAndSwapInt32(&p.isScaling, 0, 1) {
			return
		}
	}
}

// Warm dials the pool up to its floor once, in the background, so the first
// call finds a connection already established.
//
// Unlike Replenish it makes a single attempt: a failed dial is not retried and
// does not start the backoff, so warming a peer that is down costs nothing and
// the first call dials as it would have without Warm. It does nothing if the
// pool is at its floor or a fill or scale-up is already running.
func (p *Pool[T]) Warm() {
	if p.activeConnCount() >= ScaleDownFloor(p.Config()) {
		return
	}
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
		defer p.connWg.Done()
		p.fill(false)
		atomic.StoreInt32(&p.isScaling, 0)
		p.replenishIfWanted()
	}()
}

// replenishIfWanted runs the refill that a Replenish asked for while the slot
// was taken. It is called after the slot is released.
func (p *Pool[T]) replenishIfWanted() {
	if p.fillWanted.Load() {
		p.Replenish()
	}
}

// refill brings the pool up to its floor, going round while dialing is allowed.
// It returns true if it left a timer to resume it when the dial backoff ends
// (see waitOutBackoff): the pool is short and dialing is suspended. The caller
// must then keep isScaling held. It returns false when it is done: the pool is
// at its floor, short of room, or stopping. Caller holds isScaling, which also
// pauses CleanupIdleConns while a refill waits.
func (p *Pool[T]) refill() (waiting bool) {
	for p.ctx.Err() == nil {
		stalled := p.fill(true)
		// Taken before the checks below so a change after them is not missed.
		seen := p.changeCount()
		if p.activeConnCount() >= ScaleDownFloor(p.Config()) {
			return false
		}
		d, _ := p.backoff.remaining(time.Now())
		if d <= 0 {
			if stalled {
				// The backoff has since ended; dial again.
				continue
			}
			// Short because of MaxConnections, not dial failures. The next
			// AcquireConn, Retire or monitor pass refills again.
			return false
		}
		if p.waitOutBackoff(d, seen) {
			return true
		}
	}
	return false
}

// waitOutBackoff arms the timer that resumes the refill after d, and reports
// whether it did. The wait is a timer rather than a parked goroutine, so a pool
// that cannot reach its peer has no goroutine of its own for the backoff, which
// grows to dialBackoffMax. A transport that is started and never stopped, as in
// the tests of a service that leaves its dispatcher running, would otherwise
// leave one for a goroutine-leak check to find.
//
// It arms nothing if the pool changed since the caller saw the change count
// seen, because the caller's look at the pool is out of date and notify had no
// timer to wake, or if the pool is stopping.
func (p *Pool[T]) waitOutBackoff(d time.Duration, seen uint64) bool {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	if p.changes != seen || p.ctx.Err() != nil {
		return false
	}
	p.refillTimer = time.AfterFunc(d, p.resumeRefill)
	return true
}

// resumeRefill continues a refill that was waiting out the backoff. It runs in
// the timer's goroutine, or in one that notify starts when the pool changes
// first. The refill holds isScaling throughout.
func (p *Pool[T]) resumeRefill() {
	p.addingCount.Add(1)
	if p.shutdownStarted.Load() || p.ctx.Err() != nil {
		p.addingCount.Add(-1)
		atomic.StoreInt32(&p.isScaling, 0)
		return
	}
	p.connWg.Add(1)
	p.addingCount.Add(-1)
	defer p.connWg.Done()
	p.runRefill()
}

// stopRefill ends the wait of a refill that is waiting out the backoff, and
// releases the isScaling it held. A timer that has fired is left to
// resumeRefill, which sees that the pool is stopping.
func (p *Pool[T]) stopRefill() {
	p.waitMu.Lock()
	t := p.refillTimer
	p.refillTimer = nil
	p.waitMu.Unlock()
	if t != nil && t.Stop() {
		atomic.StoreInt32(&p.isScaling, 0)
	}
}

// changeCount returns how many times notify has run.
func (p *Pool[T]) changeCount() uint64 {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	return p.changes
}

// dialBatch dials up to min(n, maxParallelDials) connections concurrently and
// returns how many were added and the first error. It dials nothing while the
// backoff is running. A failed dial starts the backoff; a connection that is
// ready on arrival ends it. Caller holds isScaling.
func (p *Pool[T]) dialBatch(n int) (dialed int, firstErr error) {
	return p.dial(n, true)
}

// dial is dialBatch; backoffOnFailure is false only for Warm.
func (p *Pool[T]) dial(n int, backoffOnFailure bool) (dialed int, firstErr error) {
	n = min(n, maxParallelDials)
	if n <= 0 {
		return 0, nil
	}
	if d, _ := p.backoff.remaining(time.Now()); d > 0 {
		return 0, nil
	}
	p.dialing.Add(int32(n))
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 1; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = p.dialOne(backoffOnFailure)
		}()
	}
	errs[0] = p.dialOne(backoffOnFailure)
	wg.Wait()
	// Wake AcquireConn waiters so they can return the error if every dial
	// failed.
	p.notify()
	for _, err := range errs {
		if err == nil {
			dialed++
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return dialed, firstErr
}

// dialOne is one dial of a batch.
func (p *Pool[T]) dialOne(backoffOnFailure bool) error {
	defer p.dialing.Add(-1)
	w, err := p.AddConn()
	if err != nil {
		if backoffOnFailure && p.ctx.Err() == nil {
			p.backoff.fail(time.Now(), err)
		}
		return err
	}
	if w.IsReady() {
		p.backoff.succeed()
	}
	return nil
}

// fillToMinConnections grows active connections to ScaleDownFloor.
// Idle and draining connections are reused before dialing, and what is missing
// is dialed up to maxParallelDials at a time. Caller must hold isScaling (or be
// the only scale-up worker).
func (p *Pool[T]) fillToMinConnections() {
	p.fill(true)
}

// fill is fillToMinConnections; backoffOnFailure is false only for Warm. It
// reports whether it stopped short because a dial failed or the backoff is
// running.
func (p *Pool[T]) fill(backoffOnFailure bool) (stalled bool) {
	reactivated := 0
	dialed := 0
	for {
		if p.ctx.Err() != nil {
			return
		}
		cfg := p.Config()
		target := ScaleDownFloor(cfg)
		short := target - p.activeConnCount()
		if short <= 0 {
			break
		}
		if p.ReactivateIdleConn() {
			reactivated++
			p.metrics.IncIdleReactivation()
			continue
		}
		if cfg.MaxConnections > 0 {
			room := cfg.MaxConnections - p.slotsUsed()
			if room <= 0 {
				break
			}
			short = min(short, room)
		}
		got, err := p.dial(short, backoffOnFailure)
		dialed += got
		for range got {
			p.metrics.IncScaleUp()
		}
		if err != nil && p.ctx.Err() == nil {
			p.logger().Warn(p.LogPrefix+": failed to fill connection pool to minConnections",
				zap.String("peer", p.ID),
				zap.Int("minConnections", target),
				zap.Error(err))
		}
		if got == 0 || err != nil {
			stalled = true
			if dialed == 0 && reactivated == 0 {
				return stalled
			}
			break
		}
	}
	if reactivated > 0 || dialed > 0 {
		cfg := p.Config()
		p.logger().Info(p.LogPrefix+": scaling up connection pool; filling minConnections",
			zap.String("peer", p.ID),
			zap.Int("reactivated", reactivated),
			zap.Int("dialed", dialed),
			zap.Int("minConnections", ScaleDownFloor(cfg)),
			zap.Int("active_connections", p.activeConnCount()),
			zap.Int32("total_connections", p.connCount.Load()))
		p.RefreshMetrics()
	}
	return stalled
}

// MaybeScaleDown checks whether the pool can be reduced by one connection.
// When scaling is on, a connection is marked draining only if the remaining
// active connections can absorb current load without crossing the hysteresis
// band, and never below ScaleDownFloor. When scaling is off, extras drain
// toward 1 regardless of load; in-flight streams finish on the draining
// connection, then the idle timeout closes it.
//
// Connections that have never been ready are drained first. A connection that
// was ready and is now recovering is never drained (its transport retires it
// if recovery fails). A ready connection is drained only if at least
// ScaleDownFloor others are ready, and the load check then counts only those: a
// connection that is not ready cannot take the load, so it does not justify
// draining one that can. When a never-ready connection is drained, every other
// active connection counts as capacity, as in TryScaleUp.
//
// Lock-free read path: loads an immutable snapshot via atomic.Pointer.Load().
// The state mutation uses TransitionState so that concurrent reactivation by
// TryScaleUp is mutually exclusive with the draining transition.
func (p *Pool[T]) MaybeScaleDown() {
	cfg := p.Config()

	conns := p.LoadConns()
	active := make([]*Wrapper[T], 0, len(conns))
	var neverReady, ready []*Wrapper[T]
	for _, c := range conns {
		if !c.IsActive() {
			continue
		}
		active = append(active, c)
		switch {
		case c.IsReady():
			ready = append(ready, c)
		case !c.EverReady():
			neverReady = append(neverReady, c)
		}
	}

	floor := ScaleDownFloor(cfg)
	if len(active) <= floor {
		return
	}

	var totalStreams int32
	for _, c := range active {
		totalStreams += c.StreamCount()
	}

	candidates := neverReady
	// survivors is how many connections take the load once the target drains.
	survivors := len(active) - 1
	if len(candidates) == 0 {
		// Draining a ready connection leaves its load to the ready ones, so at
		// least floor of them must stay, even if recovering ones hold the pool
		// above its floor.
		if len(ready) <= floor {
			return
		}
		candidates = ready
		survivors = len(ready) - 1
	}

	// When scaling is on, only drain if the remaining connections can absorb
	// current load without crossing the hysteresis band (prevents oscillation
	// near the scale-up boundary). When scaling is off, skip that guard so
	// extras still drain toward 1; in-flight streams finish on the draining
	// connection.
	scaleDownThreshold := int32(float64(cfg.MaxConcurrentStreams) * (cfg.ScaleUpThreshold - cfg.ScaleDownGap))
	if cfg.DynamicScalingEnabled {
		capacityAfterDrain := scaleDownThreshold * int32(survivors)
		if totalStreams >= capacityAfterDrain {
			return
		}
	}

	// Scaling on: drain the most-loaded conn so survivors keep burst capacity.
	// Scaling off: drain the least-loaded extra so traffic stays on the busy one.
	var target *Wrapper[T]
	for _, c := range candidates {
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

	if !p.tryDrain(target, floor) {
		return
	}

	// Logged at Info so pool scaling can be debugged from logs: connection pool
	// metrics are aggregated across peers (not tagged by peer), so the per-pool
	// detail lives here instead. Logs can safely carry the pool ID without the
	// cardinality concerns that affect metrics.
	p.logger().Info(p.LogPrefix+": scaling down connection pool; marked connection for draining",
		zap.String("peer", p.ID),
		zap.Int("active_connections_before", len(active)),
		zap.Int("active_connections_after", len(active)-1),
		zap.Int32("total_streams", totalStreams),
		zap.Int32("drained_conn_stream_count", target.StreamCount()),
		zap.Bool("drained_conn_ready", target.IsReady()),
		zap.Int32("scale_down_threshold", scaleDownThreshold))
	p.metrics.IncScaleDown()
	p.RefreshMetrics()
}

func (p *Pool[T]) tryDrain(target *Wrapper[T], floor int) bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()

	// A watcher may have retired a connection since the target was chosen, so
	// recheck the floor and that others can take over.
	if p.activeConnCount() <= floor {
		return false
	}
	if !target.IsReady() {
		return !target.EverReady() && target.TransitionState(StateActive, StateDraining)
	}
	// A ready connection leaves its load to the others that can serve, and at
	// least floor of them must remain.
	others := 0
	for _, c := range p.LoadConns() {
		if c != target && c.IsActive() && p.canServe(c) {
			others++
		}
	}
	return others >= floor && target.TransitionState(StateActive, StateDraining)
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
		p.logger().Info(p.LogPrefix+": scaling down connection pool; closing idle connection after timeout",
			zap.String("peer", p.ID),
			zap.Duration("idle_duration", now.Sub(c.IdleSince())),
			zap.Int32("total_connections", p.connCount.Load()))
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
// over budget and the pool grows by scaleUpNeed connections. It first
// reactivates idle connections (avoiding a dial); only the remainder is
// dialed, subject to MaxConnections and the dial backoff.
// isScaling is atomically set to 1 on entry (via CAS) and reset to 0 when
// the goroutine finishes -- this serves a dual purpose: it ensures at most one
// scale-up goroutine runs at a time, and it signals CleanupIdleConns to hold
// off closing idle connections while a reactivation may be in progress.
func (p *Pool[T]) TryScaleUp(leastLoadedConn *Wrapper[T]) {
	cfg := p.Config()
	if !cfg.DynamicScalingEnabled {
		return
	}

	threshold := int32(float64(cfg.MaxConcurrentStreams) * cfg.ScaleUpThreshold)
	needMin := p.activeConnCount() < minConnectionTarget(cfg)
	if !needMin && !p.overBudget(leastLoadedConn, threshold) {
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
			// A refill asked for while this one held the slot.
			p.replenishIfWanted()
			p.connWg.Done()
		}()

		if p.ctx.Err() != nil {
			return
		}

		p.fillToMinConnections()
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
		need := p.scaleUpNeed(leastLoadedConn, threshold)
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
			p.logger().Info(p.LogPrefix+": scaling up connection pool; reactivated idle connection",
				zap.String("peer", p.ID),
				zap.Int("reactivated", reactivated),
				zap.Int32("active_conn_stream_count", leastLoadedConn.StreamCount()),
				zap.Int32("scale_up_threshold", threshold),
				zap.Int32("total_connections", p.connCount.Load()))
			p.RefreshMetrics()
		}
		need -= reactivated
		if need <= 0 {
			return
		}

		// No idle connection left to reuse; dial new ones if below the cap.
		// Connections that are retiring do not count: they are leaving.
		room := cfg.MaxConnections - p.slotsUsed()
		if room <= 0 {
			p.metrics.IncScaleUpBlocked()
			if p.atMaxConnectionsLogged.CompareAndSwap(false, true) {
				p.logger().Info(p.LogPrefix+": cannot scale up connection pool; at max connections",
					zap.String("peer", p.ID),
					zap.Int32("total_connections", p.connCount.Load()),
					zap.Int("max_connections", cfg.MaxConnections))
			}
			return
		}

		got, err := p.dialBatch(min(need, room))
		for range got {
			p.metrics.IncScaleUp()
		}
		if err != nil && p.ctx.Err() == nil {
			p.logger().Warn(p.LogPrefix+": failed to scale up connection pool",
				zap.String("peer", p.ID),
				zap.Error(err))
		}
		if got > 0 {
			// Logged at Info so pool scaling is debuggable from logs (metrics
			// are aggregated across peers and not tagged by peer).
			p.logger().Info(p.LogPrefix+": scaling up connection pool; opened new connection",
				zap.String("peer", p.ID),
				zap.Int("opened", got),
				zap.Int32("active_conn_stream_count", leastLoadedConn.StreamCount()),
				zap.Int32("scale_up_threshold", threshold),
				zap.Int32("total_connections", p.connCount.Load()))
		}
	}()
}

// overBudget reports whether the load calls for another connection.
func (p *Pool[T]) overBudget(leastLoaded *Wrapper[T], threshold int32) bool {
	return p.scaleUpNeed(leastLoaded, threshold) > 0
}

// scaleUpNeed is how many more connections are needed to bring the average
// in-flight load under threshold; zero or less means none. It is zero unless
// the least-loaded connection is at the threshold.
//
// Not-yet-ready connections count as capacity: otherwise a slow dial would
// leave the ready ones looking saturated and every call would dial more, up
// to MaxConnections. When all are ready the result is at least one.
func (p *Pool[T]) scaleUpNeed(leastLoaded *Wrapper[T], threshold int32) int {
	if leastLoaded == nil || leastLoaded.StreamCount() < threshold {
		return 0
	}
	if threshold <= 0 {
		return 1
	}
	var active, streams int64
	allReady := true
	for _, c := range p.LoadConns() {
		if !c.IsActive() {
			continue
		}
		active++
		streams += int64(c.StreamCount())
		allReady = allReady && c.IsReady()
	}
	need := int(streams/int64(threshold)+1) - int(active)
	if allReady {
		need = max(need, 1)
	}
	return need
}

// ReactivateIdleConn finds a connection to bring back to active, avoiding an
// unnecessary dial. It prefers connections that can serve over ones that
// cannot yet, and within each, idle connections (zero in-flight streams) over
// draining ones (streams still in flight). It uses CAS so that a concurrent
// CleanupIdleConns cannot cancel a connection that is being reactivated.
// Only one ReactivateIdleConn call runs at a time (guarded by the isScaling
// CAS in TryScaleUp).
// Returns true if a connection was reactivated.
func (p *Pool[T]) ReactivateIdleConn() bool {
	conns := p.LoadConns()

	// A spare that cannot serve (still connecting, or recovering) is taken only
	// when no spare can, so it does not stand in for a ready one.
	for _, ready := range []bool{true, false} {
		// First pass: prefer idle connections (no in-flight streams, cheapest to
		// reactivate).
		for _, c := range conns {
			// Only reactivate if the connection context is still live; a cancelled
			// context means CleanupIdleConns has already scheduled it for closure.
			if c.GetState() == StateIdle && c.ctx.Err() == nil && p.canServe(c) == ready {
				if c.TransitionState(StateIdle, StateActive) {
					atomic.StoreInt64(&c.lastIdleAtNano, 0)
					p.connReactivated()
					return true
				}
			}
		}

		// Second pass: reactivate a draining connection if no idle one is
		// available. A draining connection still has in-flight streams but can
		// accept new ones once reactivated, preventing accumulation of stuck
		// draining connections under sustained load.
		for _, c := range conns {
			if c.GetState() == StateDraining && c.ctx != nil && c.ctx.Err() == nil && p.canServe(c) == ready {
				if c.TransitionState(StateDraining, StateActive) {
					p.connReactivated()
					return true
				}
			}
		}
	}

	return false
}

// hasConnToReactivate reports whether ReactivateIdleConn would find a
// connection. Reactivation needs no dial, so it is not subject to backoff.
func (p *Pool[T]) hasConnToReactivate() bool {
	for _, c := range p.LoadConns() {
		if s := c.GetState(); (s == StateIdle || s == StateDraining) && c.ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (p *Pool[T]) connReactivated() {
	p.notify()
	if p.OnConnReactivated != nil {
		p.OnConnReactivated()
	}
}

// RefreshMetrics scans the pool and updates the active, draining, and idle
// connection gauges. Retiring connections are counted as draining.
func (p *Pool[T]) RefreshMetrics() {
	conns := p.LoadConns()
	var active, draining, idle int64
	retiring := 0
	for _, c := range conns {
		switch c.GetState() {
		case StateActive:
			active++
		case StateDraining:
			draining++
		case StateIdle:
			idle++
		case StateRetiring:
			draining++
			retiring++
		}
	}
	p.metrics.SetCounts(active, draining, idle)
	if len(conns)-retiring < p.Config().MaxConnections {
		p.atMaxConnectionsLogged.Store(false)
	}
}
