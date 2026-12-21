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
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// gatedDial is a dial a test holds back. While it is held every dial blocks, as
// one to a destination that is slow to answer does; open lets them through, and
// hold holds the ones that come after. A dial fails with the error set by
// failWith, once it is let through.
type gatedDial struct {
	mu     sync.Mutex
	gate   chan struct{}
	opened bool

	dials atomic.Int32
	err   atomic.Pointer[error]
}

// newGatedDial returns a dial that is held.
func newGatedDial() *gatedDial { return &gatedDial{gate: make(chan struct{})} }

func (g *gatedDial) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.opened {
		g.opened = true
		close(g.gate)
	}
}

func (g *gatedDial) hold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.opened {
		g.opened = false
		g.gate = make(chan struct{})
	}
}

func (g *gatedDial) failWith(err error) { g.err.Store(&err) }

func (g *gatedDial) succeed() { g.err.Store(nil) }

func (g *gatedDial) dial(ctx context.Context) (*fakeConn, error) {
	n := g.dials.Add(1)
	g.mu.Lock()
	gate := g.gate
	g.mu.Unlock()
	select {
	case <-gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := g.err.Load(); err != nil {
		return nil, *err
	}
	return &fakeConn{id: int(n)}, nil
}

// settled waits for the pool's background fill to finish: nothing holds the
// scaling slot and no dial is running.
func settled(t *testing.T, p *Pool[*fakeConn]) {
	t.Helper()
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&p.isScaling) == 0 && p.dialing.Load() == 0
	}, 5*time.Second, time.Millisecond)
}

// --- AcquireConn ---

func TestPool_AcquireConnReturnsAnActiveConnAtOnce(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)

	got, err := p.AcquireConn(context.Background())

	require.NoError(t, err)
	assert.Same(t, w, got)
	assert.EqualValues(t, 1, n.Load(), "nothing to dial for")
}

func TestPool_AcquireConnReturnsAConnThatIsNotReadyYet(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)

	got, err := p.AcquireConn(context.Background())

	require.NoError(t, err)
	assert.Same(t, w, got, "a call is sent on a connection that is still connecting, as it was when it was published")
}

func TestPool_AcquireConnPrefersAReadyConn(t *testing.T) {
	dial, _ := dialCounter()
	cfg := baseConfig()
	cfg.MinConnections = 2
	p := startedPool(t, cfg, dial)
	notYet, err := p.AddConn()
	require.NoError(t, err)
	notYet.setInitialReady(false)
	ready, err := p.AddConn()
	require.NoError(t, err)
	for range 5 {
		ready.IncStreamCount()
	}

	got, err := p.AcquireConn(context.Background())

	require.NoError(t, err)
	assert.Same(t, ready, got)
}

// The first call on a cold pool starts the dial, and waits for it.
func TestPool_AcquireConnDialsForAColdPool(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got, err := p.AcquireConn(ctx)

	require.NoError(t, err)
	assert.Equal(t, []*Wrapper[*fakeConn]{got}, p.LoadConns())
	assert.EqualValues(t, 1, n.Load())
}

// Every caller that finds the pool empty waits for the one dial that is under
// way, instead of dialing a connection of its own.
func TestPool_AcquireConnCallersShareOneDial(t *testing.T) {
	g := newGatedDial()
	p := startedPool(t, baseConfig(), g.dial)
	defer g.open()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const callers = 30
	got := make([]*Wrapper[*fakeConn], callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = p.AcquireConn(ctx)
		}()
	}
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	g.open()
	wg.Wait()

	for i := range callers {
		require.NoError(t, errs[i])
		assert.Same(t, got[0], got[i])
	}
	assert.EqualValues(t, 1, g.dials.Load())
	assert.Len(t, p.LoadConns(), 1)
}

// While dialing is suspended, a caller that finds no active connection is told
// of it, unless the pool has a connection to bring back: that takes no dial, so
// the backoff is not in its way, and the caller waits the moment it takes. That
// holds whether the connection is brought back before the caller looks, as it
// can be by the refill that the caller's own look starts, or after it, so many
// callers look at once, in many pools.
func TestPool_AcquireConnDuringBackoffWaitsForAConnectionToBeReactivated(t *testing.T) {
	const (
		rounds  = 500
		callers = 4
	)
	for round := 0; round < rounds; round++ {
		dial, dials := dialCounter()
		p := newPoolWithDial(fixedConfig(baseConfig()), dial) // floor 1
		require.NoError(t, p.Start(0, false))
		retired, err := p.AddConn()
		require.NoError(t, err)
		idle, err := p.AddConn()
		require.NoError(t, err)
		require.True(t, idle.TransitionState(StateActive, StateIdle), "left idle by a scale-down")
		// Pool.Retire would start the refill itself, and with it the reactivation.
		require.True(t, retired.Retire())
		p.backoff.fail(time.Now(), errors.New("refused"))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		got := make([]*Wrapper[*fakeConn], callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], errs[i] = p.AcquireConn(ctx)
			}()
		}
		wg.Wait()
		cancel()
		p.Stop()
		p.Wait()

		for i := range callers {
			require.NoErrorf(t, errs[i], "round %d: caller %d was refused while a connection could be brought back", round, i)
			require.Samef(t, idle, got[i], "round %d: caller %d", round, i)
		}
		require.EqualValuesf(t, 2, dials.Load(), "round %d: nothing was dialed", round)
	}
}

func TestPool_AcquireConnReturnsAtTheCallersDeadline(t *testing.T) {
	g := newGatedDial()
	p := startedPool(t, baseConfig(), g.dial)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	w, err := p.AcquireConn(ctx)

	assert.Nil(t, w)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second, "it does not wait for the dial")

	// The dial goes on, and is not wasted: the next caller finds the connection.
	g.open()
	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond)
	got, err := p.AcquireConn(context.Background())
	require.NoError(t, err)
	assert.Same(t, p.LoadConns()[0], got)
}

func TestPool_AcquireConnReturnsWhenTheCallerGivesUp(t *testing.T) {
	g := newGatedDial()
	p := startedPool(t, baseConfig(), g.dial)
	defer g.open()
	ctx, cancel := context.WithCancel(context.Background())
	errC := make(chan error, 1)
	go func() {
		_, err := p.AcquireConn(ctx)
		errC <- err
	}()
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)

	cancel()

	select {
	case err := <-errC:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("AcquireConn did not return when its context was cancelled")
	}
}

func TestPool_AcquireConnOnAStoppedPool(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.Stop()
	p.Wait()

	w, err := p.AcquireConn(context.Background())

	assert.Nil(t, w)
	assert.ErrorIs(t, err, ErrStopped)
	assert.Zero(t, n.Load(), "a stopping pool dials nothing")
}

func TestPool_AcquireConnReturnsWhenThePoolStopsWhileItWaits(t *testing.T) {
	g := newGatedDial()
	p := startedPool(t, baseConfig(), g.dial)
	errC := make(chan error, 1)
	go func() {
		_, err := p.AcquireConn(context.Background())
		errC <- err
	}()
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)

	p.Stop()

	select {
	case err := <-errC:
		assert.ErrorIs(t, err, ErrStopped)
	case <-time.After(5 * time.Second):
		t.Fatal("AcquireConn did not return when the pool stopped")
	}
}

// When the dial fails and nothing is being dialed, a caller is told why at once
// instead of waiting for a retry that may be far off.
func TestPool_AcquireConnReturnsTheDialErrorWhileThePoolBacksOff(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	g := newGatedDial()
	g.open()
	dialErr := errors.New("connection refused")
	g.failWith(dialErr)
	p := startedPool(t, baseConfig(), g.dial)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	w, err := p.AcquireConn(ctx)

	assert.Nil(t, w)
	require.Error(t, err)
	assert.ErrorIs(t, err, dialErr)
	assert.ErrorContains(t, err, "dialing again in")
	assert.Less(t, time.Since(start), 5*time.Second, "it does not wait out the backoff")

	dials := g.dials.Load()
	for range 5 {
		_, err := p.AcquireConn(ctx)
		require.ErrorIs(t, err, dialErr)
	}
	assert.Equal(t, dials, g.dials.Load(), "later callers are told at once, without a dial each")
}

// The dials of a batch fail one at a time. A dial that failed starts the backoff
// while the others are still running, and a caller that arrives then is not told
// of the failure: a connection is about to arrive, and it waits for it.
func TestPool_AcquireConnKeepsWaitingForADialThatIsStillRunningWhileTheBackoffRuns(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	cfg := baseConfig()
	cfg.MinConnections = 2
	var dials atomic.Int32
	release := make(chan struct{})
	dial := func(ctx context.Context) (*fakeConn, error) {
		n := dials.Add(1)
		if n == 1 {
			return nil, errors.New("connection refused")
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &fakeConn{id: int(n)}, nil
	}
	p := startedPool(t, cfg, dial)
	defer close(release)
	p.Replenish()
	require.Eventually(t, func() bool {
		d, _ := p.backoff.remaining(time.Now())
		return d > 0 && p.dialing.Load() == 1
	}, 5*time.Second, time.Millisecond, "one dial failed, and the other is still running")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := make(chan error, 1)
	var w *Wrapper[*fakeConn]
	go func() {
		var err error
		w, err = p.AcquireConn(ctx)
		got <- err
	}()

	select {
	case err := <-got:
		t.Fatalf("a call that arrives while a dial is running must wait for it, got %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release <- struct{}{}

	select {
	case err := <-got:
		require.NoError(t, err)
		assert.NotNil(t, w)
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not get the connection that was dialed")
	}
}

func TestPool_AcquireConnDialsAgainOnceTheBackoffIsOver(t *testing.T) {
	withDialBackoff(t, 40*time.Millisecond, 40*time.Millisecond)
	g := newGatedDial()
	g.open()
	g.failWith(errors.New("connection refused"))
	p := startedPool(t, baseConfig(), g.dial)
	_, err := p.AcquireConn(context.Background())
	require.Error(t, err)

	g.succeed()
	var w *Wrapper[*fakeConn]
	require.Eventually(t, func() bool {
		w, err = p.AcquireConn(context.Background())
		return err == nil
	}, 5*time.Second, 5*time.Millisecond, "once the backoff is over a call dials, and the destination is back")

	assert.NotNil(t, w)
}

// The connection that replaces the only one is what callers wait for.
func TestPool_AcquireConnWaitsForTheReplacementOfTheOnlyConnection(t *testing.T) {
	g := newGatedDial()
	g.open()
	p := startedPool(t, baseConfig(), g.dial)
	old, err := p.AddConn()
	require.NoError(t, err)
	g.hold() // the next dial is slow
	defer g.open()
	require.True(t, p.Retire(old, errors.New("peer sent GOAWAY")))
	require.Eventually(t, func() bool { return g.dials.Load() == 2 }, 5*time.Second, time.Millisecond)

	got := make(chan *Wrapper[*fakeConn], 1)
	go func() {
		w, _ := p.AcquireConn(context.Background())
		got <- w
	}()
	select {
	case <-got:
		t.Fatal("a call must wait for the replacement, not be given the retiring connection")
	case <-time.After(50 * time.Millisecond):
	}
	g.open()

	select {
	case w := <-got:
		require.NotNil(t, w)
		assert.NotSame(t, old, w)
		assert.True(t, w.IsActive())
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not get the replacement")
	}
}

// --- Replenish ---

func TestPool_ReplenishAtTheFloorDoesNothing(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	_, err := p.AddConn()
	require.NoError(t, err)

	p.Replenish()

	assert.Never(t, func() bool { return n.Load() > 1 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestPool_ReplenishFillsAnEmptyPoolWhateverTheScalingConfig(t *testing.T) {
	for _, scaling := range []bool{true, false} {
		cfg := baseConfig()
		cfg.DynamicScalingEnabled = scaling
		cfg.MinConnections = 3
		dial, _ := dialCounter()
		p := startedPool(t, cfg, dial)

		p.Replenish()

		want := 3
		if !scaling {
			want = 1 // the floor with scaling off is one connection
		}
		require.Eventually(t, func() bool { return len(p.LoadConns()) == want }, 5*time.Second, time.Millisecond, "scaling=%v", scaling)
		settled(t, p)
		assert.Len(t, p.LoadConns(), want, "scaling=%v", scaling)
	}
}

// What is missing is dialed together, but not more than four at a time.
func TestPool_ReplenishDialsInParallelUpToFour(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 10
	cfg.MaxConnections = 10
	var inFlight, peak, total atomic.Int32
	dial := func(context.Context) (*fakeConn, error) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return &fakeConn{id: int(total.Add(1))}, nil
	}
	p := startedPool(t, cfg, dial)

	p.Replenish()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 10 }, 10*time.Second, time.Millisecond)
	settled(t, p)
	assert.EqualValues(t, 4, peak.Load(), "four at a time")
	assert.EqualValues(t, 10, total.Load())
}

func TestPool_ReplenishDialsASmallShortfallTogether(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 3
	var inFlight, peak atomic.Int32
	arrived := make(chan struct{}, 3)
	release := make(chan struct{})
	dial := func(ctx context.Context) (*fakeConn, error) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		arrived <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		inFlight.Add(-1)
		return &fakeConn{}, nil
	}
	p := startedPool(t, cfg, dial)
	defer close(release)

	p.Replenish()

	for range 3 {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("the three dials did not run together")
		}
	}
	assert.EqualValues(t, 3, peak.Load())
}

func TestPool_ReplenishRespectsMaxConnections(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 5
	cfg.MaxConnections = 2 // below the minimum: the floor is the maximum
	dial, n := dialCounter()
	p := startedPool(t, cfg, dial)

	p.Replenish()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 2 }, 5*time.Second, time.Millisecond)
	settled(t, p)
	assert.EqualValues(t, 2, n.Load())
}

// A failed dial is retried, on the backoff, until the pool has what it needs.
func TestPool_ReplenishRetriesOnTheBackoffUntilItWorks(t *testing.T) {
	withDialBackoff(t, 10*time.Millisecond, 40*time.Millisecond)
	var calls atomic.Int32
	dial := func(context.Context) (*fakeConn, error) {
		if calls.Add(1) <= 3 {
			return nil, errors.New("connection refused")
		}
		return &fakeConn{}, nil
	}
	p := startedPool(t, baseConfig(), dial)

	p.Replenish()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 10*time.Second, time.Millisecond)
	assert.EqualValues(t, 4, calls.Load(), "three failures, and then the dial that works")
	settled(t, p)
	d, _ := p.backoff.remaining(time.Now())
	assert.Zero(t, d, "a dial that works ends the backoff")
}

// The backoff that stops a pass of the refill can end while the pass is
// finishing. The pool is then short of its floor, and dialing is allowed, so the
// refill goes round again: no running backoff must not be taken for a pool that
// is short of room, which has nothing to wait for.
//
// The tests hold the refill at its first look at the pool after the pass, which
// takes the pool's wait lock, until the backoff has ended.

// holdTheRefill takes the pool's wait lock, which stops a refill after its pass
// from going on, until the returned func is called, or the test ends.
func holdTheRefill(t *testing.T, p *Pool[*fakeConn]) (release func()) {
	t.Helper()
	p.waitMu.Lock()
	var once sync.Once
	release = func() { once.Do(p.waitMu.Unlock) }
	t.Cleanup(release) // runs before the pool is stopped, which a held refill could not
	return release
}

func backoffRuns(p *Pool[*fakeConn]) bool {
	d, _ := p.backoff.remaining(time.Now())
	return d > 0
}

// backoffBegan reports whether a failure has been recorded, whether or not the
// backoff it started is still running.
func backoffBegan(p *Pool[*fakeConn]) bool {
	p.backoff.mu.Lock()
	defer p.backoff.mu.Unlock()
	return !p.backoff.next.IsZero()
}

func TestPool_RefillGoesRoundAgainWhenTheBackoffEndsAfterItRefusedThePass(t *testing.T) {
	withDialBackoff(t, 100*time.Millisecond, 100*time.Millisecond)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.backoff.fail(time.Now(), errors.New("connection refused"))
	release := holdTheRefill(t, p)

	p.Replenish() // the pass dials nothing: dialing is suspended
	require.Eventually(t, func() bool { return !p.fillWanted.Load() }, 5*time.Second, time.Millisecond,
		"the refill has begun")
	require.Eventually(t, func() bool { return !backoffRuns(p) }, 5*time.Second, time.Millisecond)
	release()

	require.Eventually(t, func() bool { return n.Load() == 1 }, 5*time.Second, time.Millisecond,
		"dialing is allowed again, and the pool is still empty")
}

func TestPool_RefillGoesRoundAgainWhenTheBackoffEndsAfterItsDialFailed(t *testing.T) {
	withDialBackoff(t, 100*time.Millisecond, 100*time.Millisecond)
	var calls atomic.Int32
	dial := func(context.Context) (*fakeConn, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("connection refused")
		}
		return &fakeConn{}, nil
	}
	p := startedPool(t, baseConfig(), dial)
	release := holdTheRefill(t, p)

	p.Replenish()
	require.Eventually(t, func() bool { return backoffBegan(p) }, 5*time.Second, time.Millisecond,
		"the first dial failed")
	require.Eventually(t, func() bool { return !backoffRuns(p) }, 5*time.Second, time.Millisecond)
	release()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond,
		"dialing is allowed again, and the pool is still empty")
	assert.EqualValues(t, 2, calls.Load())
}

// A dial that works ends the backoff, which a dial of the same batch that failed
// began, if it comes after it. The pool is short by the dial that failed.
func TestPool_RefillDialsTheShortfallOfABatchOneOfWhoseDialsFailed(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	cfg := baseConfig()
	cfg.MinConnections = 2
	var p *Pool[*fakeConn]
	var calls atomic.Int32
	dial := func(ctx context.Context) (*fakeConn, error) {
		switch calls.Add(1) {
		case 1:
			return nil, errors.New("connection refused")
		case 2:
			for !backoffRuns(p) { // works once the other has failed
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Millisecond):
				}
			}
		}
		return &fakeConn{}, nil
	}
	p = startedPool(t, cfg, dial)

	p.Replenish()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 2 }, 5*time.Second, time.Millisecond,
		"the dial that works ended the backoff, so the one that was short is dialed for")
	settled(t, p)
	assert.EqualValues(t, 3, calls.Load())
}

// A pool that is short of room has nothing to wait for, and nothing to go round
// for: the refill ends.
func TestPool_RefillEndsWhenThePoolIsShortOfRoom(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 1
	cfg.MaxConnections = 1
	dial, n := dialCounter()
	p := newPoolWithDial(fixedConfig(cfg), dial)
	leave := make(chan struct{})
	p.OnConnAdded = func(w *Wrapper[*fakeConn]) {
		<-w.Context().Done()
		<-leave // on its way out, and still in the pool, taking the slot
		_ = w.Conn.Close()
		p.Remove(w)
		close(w.StoppedC)
		p.ConnDone()
	}
	require.NoError(t, p.Start(0, false))
	t.Cleanup(func() { p.Stop(); close(leave); p.Wait() })
	w, err := p.AddConn()
	require.NoError(t, err)
	require.True(t, w.TransitionState(StateActive, StateIdle))
	w.Cancel() // nothing to reuse
	require.Zero(t, p.activeConnCount())

	p.Replenish()

	settled(t, p)
	assert.EqualValues(t, 1, n.Load(), "no room to dial in")
	assert.Zero(t, p.activeConnCount())
}

func TestPool_ReplenishBacksOffMoreAndMoreOnAFailingDestination(t *testing.T) {
	withDialBackoff(t, 30*time.Millisecond, time.Minute)
	var stamps []time.Time
	var mu sync.Mutex
	dial := func(context.Context) (*fakeConn, error) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		mu.Unlock()
		return nil, errors.New("connection refused")
	}
	p := startedPool(t, baseConfig(), dial)

	p.Replenish()

	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(stamps) >= 4 }, 10*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	first, second, third := stamps[1].Sub(stamps[0]), stamps[2].Sub(stamps[1]), stamps[3].Sub(stamps[2])
	assert.GreaterOrEqual(t, first, time.Duration(float64(30*time.Millisecond)*0.8))
	assert.GreaterOrEqual(t, second, time.Duration(float64(60*time.Millisecond)*0.8))
	assert.GreaterOrEqual(t, third, time.Duration(float64(120*time.Millisecond)*0.8))
}

// The wait for the backoff to end is cut short when something else gives the
// pool what it was short of.
func TestPool_ReplenishStopsWaitingWhenTheFloorIsMetAnotherWay(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.backoff.fail(time.Now(), errors.New("connection refused"))

	p.Replenish()
	require.Eventually(t, func() bool { return atomic.LoadInt32(&p.isScaling) == 1 }, 5*time.Second, time.Millisecond,
		"the refill is waiting out the backoff")
	_, err := p.AddConn() // someone else dials
	require.NoError(t, err)

	settled(t, p)
	assert.EqualValues(t, 1, n.Load(), "the refill did not dial too")
}

func TestPool_ReplenishStopsWhenThePoolStops(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.backoff.fail(time.Now(), errors.New("connection refused"))
	p.Replenish()
	require.Eventually(t, func() bool { return atomic.LoadInt32(&p.isScaling) == 1 }, 5*time.Second, time.Millisecond)

	p.Stop()
	p.Wait()

	assert.False(t, refillWaiting(p), "the wait is over")
	assert.Zero(t, atomic.LoadInt32(&p.isScaling), "the refill gave up the scaling slot")
}

// refillWaiting reports whether a refill is waiting out the dial backoff.
func refillWaiting(p *Pool[*fakeConn]) bool {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	return p.refillTimer != nil
}

// refillWorkers is how many goroutines are running a refill started by
// Replenish.
func refillWorkers() int {
	var stacks bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&stacks, 2)
	return strings.Count(stacks.String(), ").Replenish.func1(")
}

// A refill that waits out the backoff is a timer, not a goroutine that is parked
// for as long as the backoff lasts, which can be 30 seconds. A pool whose peer is
// down, and that is never stopped, as in the tests of a service that starts a
// transport and leaves it running, then has no goroutine for goleak to find.
func TestPool_ReplenishWaitingOutTheBackoffParksNoGoroutine(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	g := newGatedDial()
	g.failWith(errors.New("connection refused"))
	p := startedPool(t, baseConfig(), g.dial)

	p.Replenish()
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, 1, refillWorkers(), "the refill is a goroutine while it dials")

	g.open() // the dial fails
	require.Eventually(t, func() bool { return refillWaiting(p) }, 5*time.Second, time.Millisecond,
		"the refill waits out the backoff")
	require.Eventually(t, func() bool { return refillWorkers() == 0 }, 5*time.Second, time.Millisecond,
		"and that is not a goroutine")
	assert.EqualValues(t, 1, atomic.LoadInt32(&p.isScaling), "it still holds the scaling slot")
}

// A change in the pool cuts the wait short, and the refill looks again: here a
// connection that became ready has ended the backoff.
func TestPool_ReplenishWaitingOutTheBackoffDialsAtOnceWhenTheBackoffEnds(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.backoff.fail(time.Now(), errors.New("connection refused"))
	p.Replenish()
	require.Eventually(t, func() bool { return refillWaiting(p) }, 5*time.Second, time.Millisecond)

	p.backoff.succeed()
	p.notify()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond,
		"the refill did not wait for the hour")
	settled(t, p)
	assert.EqualValues(t, 1, n.Load())
	assert.False(t, refillWaiting(p))
}

// The end of the backoff, changes in the pool and the stopping of the pool can
// come in any order while a refill waits. Whichever does, the pool stops, and
// nothing keeps the scaling slot or a timer.
func TestPool_ReplenishWaitingOutTheBackoffSurvivesChangesAndStopInAnyOrder(t *testing.T) {
	withDialBackoff(t, time.Millisecond, 2*time.Millisecond)
	dial := func(context.Context) (*fakeConn, error) { return nil, errors.New("connection refused") }
	for i := range 200 {
		p := newPoolWithDial(fixedConfig(baseConfig()), dial)
		require.NoError(t, p.Start(0, false))
		p.Replenish()

		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 20 {
					p.notify()
					runtime.Gosched()
				}
			}()
		}
		time.Sleep(time.Duration(i%5) * 200 * time.Microsecond)
		p.Stop()
		wg.Wait()
		p.Wait()

		require.Eventually(t, func() bool { return atomic.LoadInt32(&p.isScaling) == 0 && !refillWaiting(p) },
			5*time.Second, time.Millisecond, "iteration %d", i)
	}
}

// The refill looks at the pool, and then arms its timer. A change in between,
// which finds no timer to wake, must be seen when the timer is armed: it keeps
// the refill from waiting on what it saw.
func TestPool_WaitOutBackoffDoesNotWaitAfterAChangeItHasNotSeen(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	atomic.StoreInt32(&p.isScaling, 1) // as the refill holds it
	seen := p.changeCount()
	p.notify()

	assert.False(t, p.waitOutBackoff(time.Hour, seen), "the pool has changed since")
	assert.False(t, refillWaiting(p))

	assert.True(t, p.waitOutBackoff(time.Hour, p.changeCount()))
	assert.True(t, refillWaiting(p))

	p.Stop()
	p.Wait()
	assert.False(t, refillWaiting(p))
	assert.False(t, p.waitOutBackoff(time.Hour, p.changeCount()), "a pool that is stopping does not wait")
	assert.False(t, refillWaiting(p))
}

func TestPool_ReplenishAfterStopDoesNothing(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.Stop()
	p.Wait()

	p.Replenish()

	assert.Never(t, func() bool { return n.Load() > 0 }, 30*time.Millisecond, 5*time.Millisecond)
	assert.Zero(t, atomic.LoadInt32(&p.isScaling))
}

// A refill that is asked for while the scaling slot is taken is not lost: the
// one that holds the slot goes round again when it is done.
func TestPool_ReplenishWhileTheSlotIsTakenAsksTheHolderToGoRoundAgain(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	atomic.StoreInt32(&p.isScaling, 1)

	p.Replenish()

	assert.True(t, p.fillWanted.Load())
	assert.Never(t, func() bool { return n.Load() > 0 }, 30*time.Millisecond, 5*time.Millisecond,
		"the holder of the slot is the one to dial")

	atomic.StoreInt32(&p.isScaling, 0)
	p.replenishIfWanted()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond)
	assert.False(t, p.fillWanted.Load())
}

func TestPool_ReplenishIfWantedDoesNothingUnlessAskedFor(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)

	p.replenishIfWanted()

	assert.Never(t, func() bool { return n.Load() > 0 }, 30*time.Millisecond, 5*time.Millisecond)
}

// A retirement while a refill is running is covered: whichever finishes last,
// the pool ends at its floor.
func TestPool_RetireWhileARefillRunsEndsAtTheFloor(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 2
	g := newGatedDial()
	g.open()
	p := startedPool(t, cfg, g.dial)
	first, err := p.AddConn()
	require.NoError(t, err)
	g.hold()
	defer g.open()

	p.Replenish() // short by one: a dial starts, and is held
	require.Eventually(t, func() bool { return g.dials.Load() == 2 }, 5*time.Second, time.Millisecond)
	require.True(t, p.Retire(first, errors.New("gone"))) // short by two, while a refill runs
	g.open()

	require.Eventually(t, func() bool { return p.activeConnCount() == 2 }, 5*time.Second, time.Millisecond)
	settled(t, p)
	assert.Equal(t, 2, p.activeConnCount())
}

// A retirement that lands after a refill's last look at the pool, while the
// refill still holds the scaling slot, is not lost: Retire's Replenish finds the
// slot taken and leaves only fillWanted behind, and the refill has to go round
// again for it. The refill is held at the log line fill writes once it has had
// its last look at the pool.
func TestPool_ARetirementAfterTheRefillsLastLookIsNotLost(t *testing.T) {
	reached, release := make(chan struct{}), make(chan struct{})
	var once, letGo sync.Once
	hold := zap.Hooks(func(e zapcore.Entry) error {
		if strings.Contains(e.Message, "filling minConnections") {
			once.Do(func() {
				close(reached)
				<-release
			})
		}
		return nil
	})
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(io.Discard), zapcore.DebugLevel)
	dial, dials := dialCounter()
	p := NewPool(context.Background(), fixedConfig(baseConfig()), dial, zap.New(core, hold), "test-pool", nil)
	attachFakeWatcher(p)
	require.NoError(t, p.Start(0, false))
	t.Cleanup(func() {
		letGo.Do(func() { close(release) })
		p.Stop()
		p.Wait()
	})

	p.Replenish() // dials the connection, and the refill is held after its last look
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the refill did not reach its log line")
	}
	require.True(t, p.Retire(p.LoadConns()[0], errors.New("gone")))
	require.True(t, p.fillWanted.Load(), "Retire found the slot taken, and asked its holder to go round again")
	letGo.Do(func() { close(release) })

	require.Eventually(t, func() bool { return p.activeConnCount() == 1 && dials.Load() == 2 }, 5*time.Second, time.Millisecond,
		"the pool is back at its floor without anyone else asking")
}

// --- dial ---

func TestPool_DialSkipsWhileTheBackoffRuns(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.backoff.fail(time.Now(), errors.New("connection refused"))

	got, err := p.dial(3, true)

	assert.Zero(t, got)
	assert.NoError(t, err)
	assert.Zero(t, n.Load())
}

func TestPool_DialRecordsFailuresOnlyWhenAsked(t *testing.T) {
	dialErr := errors.New("connection refused")
	for _, record := range []bool{true, false} {
		p := startedPool(t, baseConfig(), func(context.Context) (*fakeConn, error) { return nil, dialErr })

		got, err := p.dial(2, record)

		assert.Zero(t, got)
		assert.ErrorIs(t, err, dialErr)
		d, _ := p.backoff.remaining(time.Now())
		if record {
			assert.Greater(t, d, time.Duration(0), "a failed dial starts the backoff")
		} else {
			assert.Zero(t, d, "a failed dial leaves nothing behind")
		}
	}
}

func TestPool_DialOfAReadyConnectionEndsTheBackoff(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.backoff.fail(time.Now().Add(-time.Hour), errors.New("an old failure")) // over, but remembered
	require.Equal(t, 1, p.backoff.failures)

	got, err := p.dial(1, true)

	require.NoError(t, err)
	assert.Equal(t, 1, got)
	assert.Zero(t, p.backoff.failures, "a connection that is ready has shown the destination works")
}

func TestPool_DialOfAConnectionNotReadyYetLeavesTheBackoffToItsTransport(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	p.backoff.fail(time.Now().Add(-time.Hour), errors.New("an old failure"))

	got, err := p.dial(1, true)

	require.NoError(t, err)
	assert.Equal(t, 1, got)
	assert.Equal(t, 1, p.backoff.failures, "that is for MarkReady, or MarkFailed, to say")
}

// --- Warm ---

func TestPool_WarmDialsTheFloorInTheBackground(t *testing.T) {
	g := newGatedDial()
	p := startedPool(t, baseConfig(), g.dial)
	defer g.open()

	done := make(chan struct{})
	go func() { p.Warm(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Warm must return without waiting for the dial")
	}
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	assert.Empty(t, p.LoadConns())
	g.open()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond)
	settled(t, p)
	assert.EqualValues(t, 1, g.dials.Load())
}

func TestPool_WarmDialsAFloorOfSeveral(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 6
	cfg.MaxConnections = 10
	dial, n := dialCounter()
	p := startedPool(t, cfg, dial)

	p.Warm()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 6 }, 5*time.Second, time.Millisecond,
		"more than the four at a time, one batch after another")
	settled(t, p)
	assert.EqualValues(t, 6, n.Load())
}

func TestPool_WarmAtTheFloorDoesNothing(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	_, err := p.AddConn()
	require.NoError(t, err)

	p.Warm()

	assert.Never(t, func() bool { return n.Load() > 1 }, 50*time.Millisecond, 5*time.Millisecond)
}

func TestPool_WarmDoesNothingWhileAFillRuns(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	atomic.StoreInt32(&p.isScaling, 1)

	p.Warm()

	assert.Never(t, func() bool { return n.Load() > 0 }, 50*time.Millisecond, 5*time.Millisecond)
	atomic.StoreInt32(&p.isScaling, 0)
}

func TestPool_WarmAfterStopDoesNothing(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.Stop()
	p.Wait()

	p.Warm()

	assert.Never(t, func() bool { return n.Load() > 0 }, 30*time.Millisecond, 5*time.Millisecond)
	assert.Zero(t, atomic.LoadInt32(&p.isScaling))
}

// A destination that is down when the pool is warmed costs nothing: no backoff,
// and no retry. The first call dials as it would have without Warm.
func TestPool_WarmFailureLeavesNothingBehind(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	g := newGatedDial()
	g.open()
	g.failWith(errors.New("connection refused"))
	p := startedPool(t, baseConfig(), g.dial)

	p.Warm()
	settled(t, p)

	assert.EqualValues(t, 1, g.dials.Load())
	d, _ := p.backoff.remaining(time.Now())
	assert.Zero(t, d, "no backoff")
	assert.Never(t, func() bool { return g.dials.Load() > 1 }, 100*time.Millisecond, 10*time.Millisecond, "no retry")
	assert.Empty(t, p.LoadConns())

	// The destination is back: the first call that needs a connection dials one.
	g.succeed()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := p.AcquireConn(ctx)
	require.NoError(t, err)
	assert.NotNil(t, w)
}

// After Warm failed the pool is not special: a call that dials and fails
// starts the backoff, and the pool's usual rules apply from then on.
func TestPool_WarmFailureIsFollowedByTheUsualRules(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	g := newGatedDial()
	g.open()
	g.failWith(errors.New("connection refused"))
	p := startedPool(t, baseConfig(), g.dial)
	p.Warm()
	settled(t, p)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := p.AcquireConn(ctx)

	require.Error(t, err)
	assert.ErrorContains(t, err, "dialing again in")
	assert.EqualValues(t, 2, g.dials.Load(), "the warm-up's dial, and the call's own")
}

// A call that arrives while the warm dial is running waits for it.
func TestPool_CallArrivingDuringWarmWaitsForItsDial(t *testing.T) {
	g := newGatedDial()
	p := startedPool(t, baseConfig(), g.dial)
	defer g.open()
	p.Warm()
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)

	type result struct {
		w   *Wrapper[*fakeConn]
		err error
	}
	got := make(chan result, 1)
	go func() {
		w, err := p.AcquireConn(context.Background())
		got <- result{w, err}
	}()
	select {
	case <-got:
		t.Fatal("the call must wait for the dial")
	case <-time.After(30 * time.Millisecond):
	}
	g.open()

	select {
	case r := <-got:
		require.NoError(t, r.err)
		assert.Equal(t, []*Wrapper[*fakeConn]{r.w}, p.LoadConns())
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not get the warm connection")
	}
	assert.EqualValues(t, 1, g.dials.Load(), "no second dial")
}

// If the warm dial fails while a call waits, the call is not left waiting for
// nothing: it gets the pool's refill, which is the usual one.
func TestPool_CallWaitingOnAFailedWarmDialIsGivenTheUsualRefill(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	g := newGatedDial()
	g.failWith(errors.New("connection refused"))
	p := startedPool(t, baseConfig(), g.dial)
	defer g.open()
	p.Warm()
	require.Eventually(t, func() bool { return g.dials.Load() == 1 }, 5*time.Second, time.Millisecond)
	errC := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := p.AcquireConn(ctx)
		errC <- err
	}()
	time.Sleep(20 * time.Millisecond)
	g.open()

	select {
	case err := <-errC:
		require.Error(t, err)
		assert.ErrorContains(t, err, "connection refused")
	case <-time.After(10 * time.Second):
		t.Fatal("the call was left waiting")
	}
}

func TestPool_WarmedConnectionNotReadyYetStillServesCalls(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }

	p.Warm()
	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond)
	w, err := p.AcquireConn(context.Background())

	require.NoError(t, err)
	assert.False(t, w.IsReady())
	assert.Same(t, p.LoadConns()[0], w)
}

func TestPool_AcquireStreamRacingRetire(t *testing.T) {
	withMinStableConnAge(t, 0) // the connections are retired at once, as fast as they come
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	_, err := p.AddConn()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	// Repeatedly retire whatever active connection exists while callers acquire
	// streams concurrently. Every returned wrapper must remain uncancelled
	// until DecStreamCount is called.
	stopRetiring := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopRetiring:
				return
			default:
				for _, c := range p.LoadConns() {
					p.Retire(c, errors.New("retire"))
				}
			}
		}
	}()

	var callers sync.WaitGroup
	for range 8 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for range 50 {
				w, err := p.AcquireStream(ctx)
				if !assert.NoError(t, err) {
					return
				}
				assert.NoError(t, w.Context().Err(), "connection must not be cancelled while stream is claimed")
				assert.GreaterOrEqual(t, w.StreamCount(), int32(1))
				w.DecStreamCount()
			}
		}()
	}
	callers.Wait()
	close(stopRetiring)
	wg.Wait()
}

// The count must follow the connections however their adds and removes
// interleave. Storing the length of the list a goroutine published instead
// lets a store land after a later one's and leave the count wrong for good, but
// only when the publications are within nanoseconds of each other, so every
// round starts all the workers together and the check follows each burst. The
// race is rare (a few rounds in thousands), so this guards against its return
// rather than proving it away.
func TestPool_ParallelAddAndRemoveKeepsConnCountExact(t *testing.T) {
	const workers, rounds = 16, 3000
	dial, _ := dialCounter()
	cfg := baseConfig()
	cfg.MaxConnections = workers
	p := startedPool(t, cfg, dial)

	conns := make([]*Wrapper[*fakeConn], workers)
	burst := func(f func(i int)) {
		var ready, done sync.WaitGroup
		ready.Add(1)
		for i := range workers {
			done.Add(1)
			go func() {
				defer done.Done()
				ready.Wait()
				f(i)
			}()
		}
		ready.Done()
		done.Wait()
	}

	for round := range rounds {
		burst(func(i int) {
			if w, err := p.AddConn(); assert.NoError(t, err) {
				conns[i] = w
			}
		})
		if !assert.EqualValues(t, workers, p.connCount.Load(), "round %d: after the adds", round) {
			return
		}
		burst(func(i int) {
			conns[i].Cancel()
			<-conns[i].StoppedC
		})
		if !assert.EqualValues(t, 0, p.connCount.Load(), "round %d: after the removes", round) {
			return
		}
	}
	assert.Empty(t, p.LoadConns())
}
