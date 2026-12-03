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
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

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

const (
	// defaultReadyTimeout bounds how long AddReadyConn waits for a new
	// connection to become ready.
	defaultReadyTimeout = 5 * time.Second
	// maxParallelDials bounds how many connections one scale-up dials at once.
	maxParallelDials = 8
)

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

	// Ready, if set, waits until a connection that Dial has just returned is
	// ready to carry requests, and returns an error if it cannot become so
	// (for gRPC, the connection fails to connect). AddReadyConn, which the
	// scaler uses for the connections it adds, publishes a connection only
	// once Ready has returned nil, and closes it instead if Ready fails, so
	// requests are not routed to a connection that is still connecting or
	// never will be usable. ctx is cancelled when the pool stops and after
	// defaultReadyTimeout. Leave it nil for connections that are usable as
	// soon as Dial returns.
	Ready func(ctx context.Context, conn T) error

	// ReadyNow, if set, reports whether a connection can carry requests at this
	// moment. The pool asks it as a connection joins, so that the connection's
	// readiness (see Wrapper.IsReady) is recorded from the start rather than
	// assumed. After that the transport keeps it current with SetReady. Leave
	// it nil for connections that can carry requests as soon as Dial returns.
	ReadyNow func(conn T) bool

	// OnConnAdded, if set, is run in its own goroutine by AddConn immediately
	// after a new connection has been published into the pool. AddConn has
	// already called connWg.Add(1) on this connection's behalf; OnConnAdded
	// must call Remove and then ConnDone exactly once, when it observes
	// w.Context().Done().
	OnConnAdded func(*Wrapper[T])

	// StreamState, if set, reports how many streams are open on a connection
	// and how many requests are waiting for a free one because the connection
	// is at the peer's stream limit; ok is false when the connection cannot say
	// (for example it is closed). The scaling monitor samples it to report the
	// real stream metrics. Unlike the pool's in-flight count, which includes
	// requests still queued, active never exceeds what the peer allows. Leave
	// it nil for transports whose connections cannot report this, which then
	// report only the in-flight metrics. Today only HTTP/2 sets it; grpc-go
	// does not expose per-connection stream counts, so gRPC reports in-flight
	// requests only.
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

	// readyTimeout is how long AddReadyConn waits for Ready.
	readyTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	connsPtr atomic.Pointer[[]*Wrapper[T]]

	// isScaling is a CAS-guarded single-flight flag: at most one scale-up
	// goroutine runs at a time, and its being set also tells CleanupIdleConns
	// to hold off closing idle connections that TryScaleUp might reactivate.
	isScaling              int32
	atMaxConnectionsLogged atomic.Bool

	// scaleUpFailures counts the scale-up rounds in a row in which a dial
	// failed, and retryAfterNano is the time (see backoffNow) before which
	// TryScaleUp does not start another round because of them; 0 means no
	// backoff. Both are written only by the holder of isScaling. See
	// noteDialFailure.
	scaleUpFailures atomic.Int32
	retryAfterNano  atomic.Int64
	// createdAt is when the pool was created: the zero of backoffNow.
	createdAt time.Time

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

		readyTimeout: defaultReadyTimeout,
		createdAt:    time.Now(),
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
// cancels the pool's context and returns the error without starting anything
// else.
func (p *Pool[T]) Start(initialConnCount int, startMonitor bool) error {
	for range initialConnCount {
		if _, err := p.AddConn(); err != nil {
			p.cancel()
			return err
		}
	}
	if startMonitor {
		p.startScalingMonitor()
	}

	// Close stoppedC once all pool goroutines have finished. shutdownStarted
	// gates new connWg.Add(1) calls; addingCount waits for any in-flight
	// AddConn / startScalingMonitor / TryScaleUp before Wait.
	go func() {
		<-p.ctx.Done()
		p.shutdownStarted.Store(true)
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

// connectionCount returns how many connections the pool holds, in any state.
func (p *Pool[T]) connectionCount() int { return len(p.LoadConns()) }

// AddConn dials a new connection to the pool's address using Dial, appends
// it to the pool, and invokes OnConnAdded so the caller can start watching
// it. The connection is published as soon as Dial returns, whether or not it
// is ready to carry requests yet; see AddReadyConn.
func (p *Pool[T]) AddConn() (*Wrapper[T], error) {
	conn, err := p.Dial(p.ctx)
	if err != nil {
		p.metrics.IncDialFailure()
		return nil, err
	}
	p.metrics.IncDial()
	return p.publish(conn)
}

// AddReadyConn is AddConn for a connection that must be usable before
// requests are routed to it: once Dial has returned it waits for Ready, and
// only then publishes the connection. If Ready fails, or the pool stops
// meanwhile, the connection is closed and never becomes visible to PickConn.
// Without a Ready hook it is AddConn.
//
// It blocks for as long as Dial and Ready do, and is safe to call from
// several goroutines at once.
func (p *Pool[T]) AddReadyConn() (*Wrapper[T], error) {
	conn, err := p.Dial(p.ctx)
	if err != nil {
		p.metrics.IncDialFailure()
		return nil, err
	}
	if p.Ready != nil {
		ctx, cancel := context.WithTimeout(p.ctx, p.readyTimeout)
		err := p.Ready(ctx, conn)
		cancel()
		if err != nil {
			_ = conn.Close()
			p.metrics.IncDialFailure()
			return nil, err
		}
	}
	p.metrics.IncDial()
	return p.publish(conn)
}

// publish wraps a dialed connection, appends it to the pool and starts its
// watcher. It closes the connection instead if the pool is shutting down.
func (p *Pool[T]) publish(conn T) (*Wrapper[T], error) {
	w := newWrapper(p.ctx, conn)
	w.metrics = p.metrics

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

	// Record the connection's readiness before anyone can see it.
	if p.ReadyNow != nil {
		w.SetReady(p.ReadyNow(conn))
	}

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
			break
		}
	}

	if p.OnConnAdded != nil {
		go p.OnConnAdded(w)
	}
	p.RefreshMetrics()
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
			return
		}
	}
}

// IncProbeClosed records that a connection of the pool was closed because it did
// not answer a health probe in time (see Wrapper.TryStartProbe).
func (p *Pool[T]) IncProbeClosed() { p.metrics.IncProbeClosed() }

// ConnDone signals that a per-connection watcher goroutine spawned from
// OnConnAdded has finished. Must be called exactly once per such goroutine.
func (p *Pool[T]) ConnDone() { p.connWg.Done() }

// PickConn returns the active connection with the fewest in-flight
// streams/requests, or nil if the pool has no active connections. Connections
// that are not ready are chosen only when no active connection is ready: a
// connection that cannot carry requests has none in flight, so it would
// otherwise look the least loaded and be picked over every connection that
// can. Among equals the first in the pool wins.
func (p *Pool[T]) PickConn() *Wrapper[T] {
	conns := p.LoadConns()
	// With one connection there is nothing to choose between, which is the
	// common case.
	if len(conns) == 1 {
		if c := conns[0]; c.IsActive() {
			return c
		}
		return nil
	}
	var best, bestReady *Wrapper[T]
	var bestCount, bestReadyCount int32
	for _, c := range conns {
		if !c.IsActive() {
			continue
		}
		n := c.StreamCount()
		if best == nil || n < bestCount {
			best, bestCount = c, n
		}
		if (bestReady == nil || n < bestReadyCount) && c.IsReady() {
			bestReady, bestReadyCount = c, n
		}
	}
	if bestReady != nil {
		return bestReady
	}
	return best
}
