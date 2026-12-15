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
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// ErrStopped is returned by AcquireConn once the pool is shutting down.
var ErrStopped = errors.New("connpool: pool stopped")

// Config holds tuning parameters for a Pool.
type Config struct {
	// DynamicScalingEnabled gates automatic pool growth. When false the pool
	// does not grow; connections beyond one are drained and closed via the
	// idle timeout.
	DynamicScalingEnabled bool
	// MaxConcurrentStreams is the maximum number of concurrent
	// streams/requests a single connection is expected to carry (e.g.
	// HTTP/2's SETTINGS_MAX_CONCURRENT_STREAMS, commonly 250).
	MaxConcurrentStreams int32
	// ScaleUpThreshold is the fraction of MaxConcurrentStreams at which a
	// new connection is opened (e.g. 0.8 -> scale up at 200 active
	// streams out of 250).
	ScaleUpThreshold float64
	// ScaleDownGap is subtracted from ScaleUpThreshold to derive the
	// scale-down threshold, creating a hysteresis band that prevents
	// oscillation when the stream count hovers near the scale-up boundary.
	ScaleDownGap float64
	// MinConnections is the minimum number of connections kept in the pool.
	MinConnections int
	// MaxConnections is the maximum number of connections allowed in the
	// pool.
	MaxConnections int
	// IdleTimeout is how long a drained connection stays idle before it is
	// closed and removed from the pool.
	IdleTimeout time.Duration
	// ScalingMonitorInterval is how often the background monitor evaluates
	// the pool for scale-down and idle cleanup.
	ScalingMonitorInterval time.Duration
}

// Pool manages a dynamically-scaled set of connections of type T for a
// single logical peer. Membership is a lock-free copy-on-write slice
// (readers take a single atomic pointer load; writers CAS in a new slice),
// pool lifecycle/shutdown coordination is atomic-only (addingCount,
// shutdownStarted, and connWg -- deliberately no mutex, since this mechanism
// has been performance-tested), and TryScaleUp is single-flighted via the
// isScaling CAS flag. Tuning parameters are read through Config on every
// scaling decision, so changes take effect without recreating the pool.
//
// Pool does not itself watch connection health or spawn a per-connection
// lifecycle goroutine, since that is inherently specific to the kind of
// connection being pooled (e.g. a blocking wait on connectivity changes vs.
// polling a connection's state). A caller supplies OnConnAdded to
// plug in its own watcher: AddConn runs it in a new goroutine immediately
// after publishing the new connection, with the connWg accounting for that
// goroutine already reserved. It is responsible for calling Remove and then
// ConnDone exactly once, when it observes the connection's context has been
// cancelled.
type Pool[T Conn] struct {
	// Dial creates one new underlying connection. Called by AddConn, both
	// for the initial fill (Start) and by the scaler when scaling up.
	Dial func(ctx context.Context) (T, error)

	// OnConnAdded is run in its own goroutine by AddConn immediately after a
	// new connection has been published into the pool. AddConn has already
	// called connWg.Add(1) on this connection's behalf; OnConnAdded must call
	// Remove and then ConnDone exactly once, when it observes
	// w.Context().Done(). Required: without it the pool never finishes
	// tearing down (see Wait).
	OnConnAdded func(*Wrapper[T])

	// OnConnReactivated, if set, runs after an idle or draining connection
	// becomes active again.
	OnConnReactivated func()

	// ReadyNow, if set, gives a freshly dialed connection's initial ready
	// state. Set it for transports whose dial returns before the connection
	// can serve (e.g. gRPC); if nil, every connection starts ready.
	ReadyNow func(conn T) bool

	// ConfirmReady, if set, re-checks with the transport that a connection
	// flagged ready still is, since the flag is updated asynchronously by the
	// connection's watcher. PickConn uses it on the connection it is about to
	// return, ReactivateIdleConn on the spares it considers, and scale-down on
	// the others before it drains a connection. It may run under stateMu, and
	// for every request, so it must be cheap and must not block. If nil, the
	// flag is trusted.
	ConfirmReady func(conn T) bool

	// StreamState, if set, reports a connection's open streams and the
	// requests queued at the peer's stream limit; ok is false if unknown.
	// The scaling monitor samples it for stream metrics. Only HTTP/2 sets it:
	// grpc-go does not expose per-connection stream counts.
	StreamState func(conn T) (active, pending int, ok bool)

	// Config returns the pool's current tuning parameters. It is called on
	// every scaling decision, so a changed return value takes effect on the
	// next decision. It must be safe for concurrent use and return a complete,
	// consistent snapshot rather than a partially updated one.
	Config func() Config

	// Logger is required for scaling to log. When it is nil the monitor skips
	// its immediate first evaluation and the interval-clamp warning.
	Logger *zap.Logger
	// LogPrefix is prepended, followed by ": ", to every log message the pool
	// emits, e.g. the transport's name.
	LogPrefix string
	// ID identifies the pool in log lines, e.g. the peer's address.
	ID string

	metrics *Reporter

	ctx    context.Context
	cancel context.CancelFunc

	connsPtr  atomic.Pointer[[]*Wrapper[T]]
	connCount atomic.Int32

	// stateMu serializes decisions that take an active connection out of
	// service (scale-down draining, RetireIf), so two of them cannot each
	// assume the other's target is still available. Picking connections
	// uses only atomics.
	stateMu sync.Mutex

	// isScaling is a CAS-guarded single-flight flag: at most one scale-up
	// goroutine runs at a time, and its being set also tells CleanupIdleConns
	// to hold off closing idle connections that TryScaleUp might reactivate.
	// That one goroutine dials up to maxParallelDials connections at once. A
	// refill that is waiting out the dial backoff keeps it set with no
	// goroutine, only refillTimer.
	isScaling              int32
	atMaxConnectionsLogged atomic.Bool

	// fillWanted records a Replenish request that arrived while isScaling was
	// held; the holder re-checks it on release so the request is not lost.
	fillWanted atomic.Bool

	// dialing is how many dials are in flight.
	dialing atomic.Int32
	backoff dialBackoff

	// waitC is closed and reset by notify whenever something an AcquireConn
	// waiter may care about changes (a connection is added, becomes ready or
	// is removed, a dial finishes). Allocated lazily by waiter. Guarded by
	// waitMu, as are changes and refillTimer below.
	waitMu sync.Mutex
	waitC  chan struct{}

	// changes counts notify calls, so that a refill can tell whether the pool
	// changed between its looking at it and its arming refillTimer.
	changes uint64

	// refillTimer is set while a refill waits out the dial backoff. The
	// refill holds isScaling for the wait but no goroutine: the timer resumes
	// it when the backoff ends, or notify does when the pool changes first.
	refillTimer *time.Timer

	// monitorStarted ensures the scaling monitor is started at most once.
	monitorStarted atomic.Bool
	// intervalClampWarned limits the "interval below minimum" warning to once
	// while the configured interval stays below the minimum.
	intervalClampWarned atomic.Bool

	// connWg tracks background pool goroutines: per-connection watchers
	// spawned via OnConnAdded, runScalingMonitor, and TryScaleUp workers.
	// stoppedC closes once they have all finished and this pool's metric
	// contribution has been zeroed.
	connWg sync.WaitGroup

	// addingCount tracks goroutines that have passed their entry point but
	// have not yet called connWg.Add(1) or bailed (AddConn,
	// startScalingMonitor, TryScaleUp). The teardown goroutine spins on this
	// counter after setting shutdownStarted so connWg.Wait is not called
	// before any racing Add completes.
	addingCount atomic.Int32

	// shutdownStarted is set to true when the pool begins shutting down.
	// Callers check this after incrementing addingCount to avoid calling
	// connWg.Add(1) after the teardown goroutine has passed its spin.
	shutdownStarted atomic.Bool

	stoppedC chan struct{}
}

// NewPool creates a Pool. The pool does not dial any connections or start
// its background scaler until Start is called.
func NewPool[T Conn](parentCtx context.Context, config func() Config, dial func(ctx context.Context) (T, error), logger *zap.Logger, id string, metrics *Reporter) *Pool[T] {
	ctx, cancel := context.WithCancel(parentCtx)
	p := &Pool[T]{
		Dial:     dial,
		Config:   config,
		Logger:   logger,
		ID:       id,
		metrics:  metrics,
		ctx:      ctx,
		cancel:   cancel,
		stoppedC: make(chan struct{}),
	}
	// Publish a nil slice so LoadConns never returns a non-nil-pointer/nil-
	// slice mismatch before the first AddConn call.
	var empty []*Wrapper[T]
	p.connsPtr.Store(&empty)
	return p
}

// Start dials initialConnCount connections and, if startMonitor is true,
// starts the background scaling monitor. It also starts the goroutine that
// tears the pool down once Stop is called. If any initial dial fails, Start
// cancels the pool's context, which tears down the connections already dialed,
// and returns the error without starting anything else.
func (p *Pool[T]) Start(initialConnCount int, startMonitor bool) error {
	// Close stoppedC once all pool goroutines have finished. shutdownStarted
	// gates new connWg.Add(1) calls; addingCount waits for any in-flight
	// AddConn / startScalingMonitor / TryScaleUp before Wait. It runs from the
	// start so that a pool whose Start fails can be waited for as well.
	go func() {
		<-p.ctx.Done()
		p.shutdownStarted.Store(true)
		p.stopRefill()
		for p.addingCount.Load() > 0 {
			runtime.Gosched()
		}
		p.connWg.Wait()
		// Zero this pool's contribution after every pool goroutine has
		// stopped so a late RefreshMetrics snapshot cannot leave residual
		// values on the shared gauges.
		if p.metrics != nil {
			p.metrics.SetCounts(0, 0, 0)
			p.metrics.SetStreams(0, 0)
			p.metrics.SetLoadBands(nil, nil)
			p.metrics.SetStreamBands(nil)
		}
		close(p.stoppedC)
	}()

	for range initialConnCount {
		if _, err := p.AddConn(); err != nil {
			p.cancel()
			return err
		}
	}
	if startMonitor {
		p.startScalingMonitor()
	}
	return nil
}

// Stop begins asynchronous teardown of the pool. It does not block; use Wait
// to block until teardown completes.
func (p *Pool[T]) Stop() { p.cancel() }

// Wait blocks until the pool has fully torn down (all connections closed,
// background goroutines exited) after Stop.
func (p *Pool[T]) Wait() { <-p.stoppedC }

// LoadConns returns the current immutable connection snapshot. Safe to call
// from any goroutine without holding any lock.
func (p *Pool[T]) LoadConns() []*Wrapper[T] {
	ptr := p.connsPtr.Load()
	if ptr == nil {
		return nil
	}
	return *ptr
}

// AddConn dials a new connection to the pool's address using Dial, appends
// it to the pool, and invokes OnConnAdded so the caller can start watching
// it.
func (p *Pool[T]) AddConn() (*Wrapper[T], error) {
	conn, err := p.Dial(p.ctx)
	if err != nil {
		p.metrics.IncDialFailure()
		return nil, err
	}
	p.metrics.IncDial()
	w := newWrapper(p.ctx, conn)
	w.metrics = p.metrics
	if p.ReadyNow != nil {
		w.setInitialReady(p.ReadyNow(conn))
	}

	// Enter the critical window: increment addingCount so the teardown
	// goroutine's spin waits for us to either bail or call connWg.Add(1).
	p.addingCount.Add(1)
	if p.ctx.Err() != nil || p.shutdownStarted.Load() {
		p.addingCount.Add(-1)
		_ = conn.Close()
		return nil, p.ctx.Err()
	}
	p.connWg.Add(1)
	p.addingCount.Add(-1)

	// CAS loop: copy the slice, append the new wrapper, publish atomically.
	for {
		old := p.connsPtr.Load()
		var oldSlice []*Wrapper[T]
		if old != nil {
			oldSlice = *old
		}
		next := make([]*Wrapper[T], len(oldSlice)+1)
		copy(next, oldSlice)
		next[len(oldSlice)] = w
		if p.connsPtr.CompareAndSwap(old, &next) {
			p.connCount.Add(1)
			break
		}
	}

	if p.OnConnAdded != nil {
		go p.OnConnAdded(w)
	}
	p.RefreshMetrics()
	p.notify()
	return w, nil
}

// Remove removes w from the pool by pointer identity. It only mutates pool
// membership: it does not close the connection, refresh metrics, or signal
// StoppedC -- callers (typically a per-connection watcher spawned from
// OnConnAdded) sequence those themselves, in whatever order suits that
// transport's own cleanup needs (e.g. recomputing aggregate peer status).
func (p *Pool[T]) Remove(w *Wrapper[T]) {
	for {
		old := p.connsPtr.Load()
		if old == nil {
			return
		}
		oldSlice := *old
		idx := -1
		for i, c := range oldSlice {
			if c == w {
				idx = i
				break
			}
		}
		if idx < 0 {
			return
		}
		next := make([]*Wrapper[T], len(oldSlice)-1)
		copy(next, oldSlice[:idx])
		copy(next[idx:], oldSlice[idx+1:])
		if p.connsPtr.CompareAndSwap(old, &next) {
			p.connCount.Add(-1)
			// Frees a MaxConnections slot that a refill may be waiting on.
			p.notify()
			return
		}
	}
}

// ConnDone signals that a per-connection watcher goroutine spawned from
// OnConnAdded has finished. Must be called exactly once per such goroutine.
func (p *Pool[T]) ConnDone() { p.connWg.Done() }

// PickConn returns the least-loaded active connection, preferring ready ones.
// If none is ready it still returns an active one, so callers can use a
// connection that is still connecting. Returns nil only when the pool has no
// active connection.
//
// A connection counts as ready only if the transport still says so when it can
// (see ConfirmReady): the ready flag is kept by the connection's watcher and
// can be late in noticing that it has stopped being ready. Only the connection
// that would be returned is asked about, as ConfirmReady may take a lock; one
// that the transport does not confirm is passed over for the next least loaded.
func (p *Pool[T]) PickConn() *Wrapper[T] {
	conns := p.LoadConns()
	var passedOver []*Wrapper[T]
	for {
		var ready, fallback *Wrapper[T]
		for _, c := range conns {
			if !c.IsActive() {
				continue
			}
			if fallback == nil || c.StreamCount() < fallback.StreamCount() {
				fallback = c
			}
			if !c.IsReady() || slices.Contains(passedOver, c) {
				continue
			}
			if ready == nil || c.StreamCount() < ready.StreamCount() {
				ready = c
			}
		}
		if ready == nil {
			return fallback
		}
		if p.ConfirmReady == nil || p.ConfirmReady(ready.Conn) {
			return ready
		}
		passedOver = append(passedOver, ready)
	}
}

// canServe reports whether c is flagged ready and, if the transport can say,
// still is.
func (p *Pool[T]) canServe(c *Wrapper[T]) bool {
	return c.IsReady() && (p.ConfirmReady == nil || p.ConfirmReady(c.Conn))
}

// AcquireConn is PickConn, but when the pool has no active connection it
// starts a background refill and waits for it until ctx is done. Concurrent
// callers share the same dials.
//
// If dialing is suspended by backoff and nothing is in flight or available to
// reactivate, it fails fast with the last dial error instead of waiting. It
// returns ErrStopped once the pool is stopping.
func (p *Pool[T]) AcquireConn(ctx context.Context) (*Wrapper[T], error) {
	for {
		if w := p.PickConn(); w != nil {
			return w, nil
		}
		if p.ctx.Err() != nil {
			return nil, ErrStopped
		}
		// Take the channel before looking again, so that a connection
		// published in between is seen by the second look or wakes the wait.
		wait := p.waiter()
		if w := p.PickConn(); w != nil {
			return w, nil
		}
		p.Replenish()
		if p.dialing.Load() == 0 && !p.hasConnToReactivate() {
			if d, err := p.backoff.remaining(time.Now()); d > 0 {
				// Replenish may have just reactivated a connection.
				if w := p.PickConn(); w != nil {
					return w, nil
				}
				return nil, backoffError(p.ID, d, err)
			}
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.ctx.Done():
			return nil, ErrStopped
		}
	}
}

// AcquireStream is AcquireConn that also claims a stream slot (see
// TryIncStreamCount), so the connection cannot be retired and closed before
// the caller uses it. The caller must call w.DecStreamCount when done.
func (p *Pool[T]) AcquireStream(ctx context.Context) (*Wrapper[T], error) {
	for {
		w, err := p.AcquireConn(ctx)
		if err != nil {
			return nil, err
		}
		if w.TryIncStreamCount() {
			return w, nil
		}
	}
}

// backoffError describes why dialing to id is suspended for d.
func backoffError(id string, d time.Duration, cause error) error {
	d = d.Round(time.Millisecond)
	if cause == nil {
		return fmt.Errorf("connpool: no connection to %s, dialing again in %s", id, d)
	}
	return fmt.Errorf("connpool: no connection to %s, dialing again in %s: %w", id, d, cause)
}

// MarkReady records that w can take calls (e.g. a gRPC channel reached Ready,
// or an HTTP/2 ping was answered). It ends any dial backoff and wakes
// AcquireConn waiters.
func (p *Pool[T]) MarkReady(w *Wrapper[T]) {
	if w.ready.Swap(true) {
		return
	}
	w.everReady.Store(true)
	p.backoff.succeed()
	p.notify()
}

// MarkFailed records that w was dialed but never became usable, and counts it
// as a failed dial so the pool backs off before dialing again. Without this, a
// destination that accepts TCP but never serves would be redialed per call.
//
// It is a no-op for a connection that has ever been ready, or was already
// marked. It does not retire w: call it before Retire, so the replacement
// dial that Retire starts is already subject to the backoff.
func (p *Pool[T]) MarkFailed(w *Wrapper[T], reason error) {
	if w.everReady.Load() || !w.failed.CompareAndSwap(false, true) || p.ctx.Err() != nil {
		return
	}
	p.metrics.IncDialFailure()
	p.backoff.fail(time.Now(), reason)
	p.logger().Info(p.LogPrefix+": connection failed to connect",
		zap.String("peer", p.ID),
		zap.Error(reason))
	p.notify()
}

// Retire gracefully takes w out of service (see Wrapper.Retire) and, if the
// pool is now below its floor, starts a background replacement, subject to
// dial backoff. reason is logged. Retiring connections do not count toward
// MaxConnections, so the replacement need not wait for w to drain.
//
// A connection that was ready and is retired within minStableConnAge of being
// dialed, having carried no call, is a young death. The first replacement of a
// run of them is dialed at once; later ones back off, as after failed dials,
// until a connection that was ready carries a call or lives minStableConnAge.
//
// It reports whether this call retired w.
func (p *Pool[T]) Retire(w *Wrapper[T], reason error) bool {
	return p.RetireIf(w, reason, nil)
}

// RetireIf is Retire, but only if allowed returns true. allowed runs under
// stateMu, atomically with the retirement and serialized with scale-down, so
// it must not block or call back into methods that take stateMu.
func (p *Pool[T]) RetireIf(w *Wrapper[T], reason error, allowed func() bool) bool {
	p.stateMu.Lock()
	retired := (allowed == nil || allowed()) && w.Retire()
	p.stateMu.Unlock()
	if !retired {
		return false
	}
	if p.ctx.Err() == nil {
		p.logger().Info(p.LogPrefix+": retiring connection",
			zap.String("peer", p.ID),
			zap.Bool("was_ready", w.everReady.Load()),
			zap.Int32("in_flight", w.StreamCount()),
			zap.Error(reason))
		p.paceReplacement(w, reason)
	}
	p.RefreshMetrics()
	p.Replenish()
	p.notify()
	return true
}

// paceReplacement tells the dial backoff how w, which has just been retired,
// ended, so that a peer that drops connections soon after they become ready is
// not redialed as fast as it drops them. A connection that carried a call, or
// was dialed minStableConnAge ago, ends any run of such deaths. A connection
// that was never ready says nothing: MarkFailed backs off for it.
func (p *Pool[T]) paceReplacement(w *Wrapper[T], reason error) {
	if !w.EverReady() {
		return
	}
	age := time.Since(w.createdAt)
	if w.Used() || age >= minStableConnAge {
		p.backoff.settled()
		return
	}
	cause := "unknown"
	if reason != nil {
		cause = reason.Error()
	}
	p.backoff.youngDeath(time.Now(), fmt.Errorf("a ready connection was retired %s after it was dialed, having carried no call: %s",
		age.Round(time.Millisecond), cause))
}

// waiter returns the channel that the next notify closes.
func (p *Pool[T]) waiter() <-chan struct{} {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	if p.waitC == nil {
		p.waitC = make(chan struct{})
	}
	return p.waitC
}

// notify wakes the callers waiting in AcquireConn, and a refill that is waiting
// out the dial backoff, so that it looks at the pool again.
func (p *Pool[T]) notify() {
	p.waitMu.Lock()
	c := p.waitC
	p.waitC = nil
	p.changes++
	t := p.refillTimer
	p.refillTimer = nil
	p.waitMu.Unlock()
	if c != nil {
		close(c)
	}
	if t != nil && t.Stop() {
		go p.resumeRefill()
	}
}

// logger returns the pool's logger, or a no-op logger if none was set.
func (p *Pool[T]) logger() *zap.Logger {
	if p.Logger == nil {
		return zap.NewNop()
	}
	return p.Logger
}

// slotsUsed is how many connections count toward MaxConnections: all but
// retiring ones, so they do not block their own replacement.
func (p *Pool[T]) slotsUsed() int {
	n := 0
	for _, c := range p.LoadConns() {
		if c.GetState() != StateRetiring {
			n++
		}
	}
	return n
}
