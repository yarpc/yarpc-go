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
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// startedPool returns a pool, with a fake watcher, whose connections come from
// dial, and stops it when the test ends. The pool starts empty.
func startedPool(t *testing.T, cfg Config, dial func(context.Context) (*fakeConn, error)) *Pool[*fakeConn] {
	t.Helper()
	p := newPoolWithDial(fixedConfig(cfg), dial)
	require.NoError(t, p.Start(0, false))
	t.Cleanup(func() { p.Stop(); p.Wait() })
	return p
}

// dialCounter returns a dial that always succeeds, and the number of dials.
func dialCounter() (func(context.Context) (*fakeConn, error), *atomic.Int32) {
	var n atomic.Int32
	return func(context.Context) (*fakeConn, error) {
		return &fakeConn{id: int(n.Add(1))}, nil
	}, &n
}

func awaitRemoved(t *testing.T, w *Wrapper[*fakeConn]) {
	t.Helper()
	select {
	case <-w.StoppedC:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not closed and removed from the pool")
	}
}

// --- MarkReady ---

func TestPool_MarkReady(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)
	require.False(t, w.IsReady())
	require.False(t, w.EverReady())
	p.backoff.fail(time.Now(), errors.New("earlier failure"))
	wait := p.waiter()

	p.MarkReady(w)

	assert.True(t, w.IsReady())
	assert.True(t, w.EverReady())
	d, _ := p.backoff.remaining(time.Now())
	assert.Zero(t, d, "a destination that has just shown it can be reached is not backed off from")
	select {
	case <-wait:
	default:
		t.Fatal("callers waiting for a connection must be woken")
	}
}

func TestPool_MarkReadyOnAConnectionThatIsReadyChangesNothing(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn() // no ReadyNow: starts ready
	require.NoError(t, err)
	p.backoff.fail(time.Now(), errors.New("failure of another conn"))
	wait := p.waiter()

	p.MarkReady(w)

	d, _ := p.backoff.remaining(time.Now())
	assert.Greater(t, d, time.Duration(0), "a connection that was already ready says nothing new")
	select {
	case <-wait:
		t.Fatal("nobody waits on a connection that was already ready")
	default:
	}
}

func TestPool_MarkReadyAgainAfterLeavingReady(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)
	w.SetReady(false)

	p.MarkReady(w)

	assert.True(t, w.IsReady())
}

// --- MarkFailed ---

func TestPool_MarkFailed(t *testing.T) {
	root := metrics.New()
	reporter := NewReporter(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "grpc"}))
	core, logs := observer.New(zap.InfoLevel)
	dial, _ := dialCounter()
	p := NewPool(context.Background(), fixedConfig(baseConfig()), dial, zap.New(core), "test-pool", reporter)
	attachFakeWatcher(p)
	p.LogPrefix = "grpc"
	p.ReadyNow = func(*fakeConn) bool { return false }
	require.NoError(t, p.Start(0, false))
	defer func() { p.Stop(); p.Wait() }()
	w, err := p.AddConn()
	require.NoError(t, err)
	wait := p.waiter()
	reason := errors.New("never became ready")

	p.MarkFailed(w, reason)

	d, cause := p.backoff.remaining(time.Now())
	assert.Greater(t, d, time.Duration(0), "it counts as a failed dial, so the pool backs off")
	assert.Equal(t, reason, cause)
	assert.True(t, w.IsActive(), "marking a connection failed does not retire it")
	failures := func() int64 {
		for _, c := range root.Snapshot().Counters {
			if c.Name == "conn_pool_dial_failures_total" {
				return c.Value
			}
		}
		return 0
	}
	assert.EqualValues(t, 1, failures())
	select {
	case <-wait:
	default:
		t.Fatal("callers waiting for a connection must be woken to see the failure")
	}
	entries := logs.FilterMessage("grpc: connection failed to connect").All()
	require.Len(t, entries, 1)
	assert.Equal(t, "test-pool", entries[0].ContextMap()["peer"])
}

func TestPool_MarkFailedCountsAConnectionOnce(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)

	p.MarkFailed(w, errors.New("one"))
	p.MarkFailed(w, errors.New("two"))
	p.MarkFailed(w, errors.New("three"))

	assert.Equal(t, 1, p.backoff.failures)
	_, cause := p.backoff.remaining(time.Now())
	assert.EqualError(t, cause, "one")
}

func TestPool_MarkFailedDoesNothingToAConnectionThatHasBeenReady(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)
	p.MarkReady(w)
	w.SetReady(false) // it left Ready: it connected, so that is not a failed dial

	p.MarkFailed(w, errors.New("left Ready"))

	d, _ := p.backoff.remaining(time.Now())
	assert.Zero(t, d)
	assert.Zero(t, p.backoff.failures)
}

func TestPool_MarkFailedDoesNothingOnceThePoolIsStopping(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)
	p.Stop()

	p.MarkFailed(w, errors.New("late"))

	assert.Zero(t, p.backoff.failures)
}

func TestPool_MarkFailedSuspendsAcquireConn(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)
	p.MarkFailed(w, errors.New("stuck"))
	require.True(t, p.Retire(w, errors.New("stuck")))
	awaitRemoved(t, w)
	dials := n.Load()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = p.AcquireConn(ctx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "dialing again in")
	assert.ErrorContains(t, err, "stuck", "the error that suspended dialing is the one callers are told")
	assert.Equal(t, dials, n.Load(), "no dial while the pool backs off")
}

// --- Retire ---

func TestPool_RetireReplacesAConnectionThatBringsThePoolBelowItsFloor(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	old, err := p.AddConn()
	require.NoError(t, err)

	require.True(t, p.Retire(old, errors.New("peer sent GOAWAY")))

	assert.Equal(t, StateRetiring, old.GetState())
	require.Eventually(t, func() bool {
		conns := p.LoadConns()
		return len(conns) == 1 && conns[0] != old && conns[0].IsActive()
	}, 5*time.Second, time.Millisecond, "the pool is back at its floor with a new connection")
	assert.EqualValues(t, 2, n.Load())
}

func TestPool_RetireDoesNotReplaceAConnectionThePoolCanDoWithout(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial) // floor 1
	first, err := p.AddConn()
	require.NoError(t, err)
	_, err = p.AddConn()
	require.NoError(t, err)

	require.True(t, p.Retire(first, errors.New("gone")))
	awaitRemoved(t, first)

	assert.Never(t, func() bool { return n.Load() > 2 }, 100*time.Millisecond, 5*time.Millisecond,
		"the pool is still at its floor with the other connection")
	assert.Len(t, p.LoadConns(), 1)
}

func TestPool_RetireFillsToAFloorOfSeveral(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 3
	dial, n := dialCounter()
	p := startedPool(t, cfg, dial)
	var conns []*Wrapper[*fakeConn]
	for range 3 {
		w, err := p.AddConn()
		require.NoError(t, err)
		conns = append(conns, w)
	}

	require.True(t, p.Retire(conns[0], errors.New("gone")))

	require.Eventually(t, func() bool { return p.activeConnCount() == 3 && len(p.LoadConns()) == 3 }, 5*time.Second, time.Millisecond)
	assert.EqualValues(t, 4, n.Load(), "one replacement for the one that left")
}

// A GOAWAY does not abort what the peer has accepted: calls already on the
// connection run to the end, and nothing new goes to it.
func TestPool_RetireIsGraceful(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	old, err := p.AddConn()
	require.NoError(t, err)
	old.IncStreamCount()

	require.True(t, p.Retire(old, errors.New("peer sent GOAWAY")))

	assert.NoError(t, old.Context().Err(), "a call is still running on it")
	require.Eventually(t, func() bool {
		w := p.PickConn()
		return w != nil && w != old
	}, 5*time.Second, time.Millisecond, "new calls go to the replacement")
	assert.True(t, slices.Contains(p.LoadConns(), old), "it stays in the pool until its call is done")
	assert.False(t, old.IsActive())
	assert.False(t, p.ReactivateIdleConn(), "it is never reactivated")

	old.DecStreamCount()

	awaitRemoved(t, old)
	assert.True(t, old.Conn.closed.Load())
}

func TestPool_RetiringConnectionDoesNotHoldUpItsReplacement(t *testing.T) {
	cfg := baseConfig()
	cfg.MaxConnections = 1
	dial, n := dialCounter()
	p := startedPool(t, cfg, dial)
	old, err := p.AddConn()
	require.NoError(t, err)
	old.IncStreamCount() // it lingers

	require.True(t, p.Retire(old, errors.New("gone")))

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 2 }, 5*time.Second, time.Millisecond,
		"the replacement is dialed although the retiring one is still in the pool")
	assert.Equal(t, 1, p.slotsUsed(), "only the replacement counts toward MaxConnections")
	assert.EqualValues(t, 2, n.Load())
	old.DecStreamCount()
	awaitRemoved(t, old)
}

func TestPool_RetireIsOnlyDoneOnce(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	old, err := p.AddConn()
	require.NoError(t, err)
	old.IncStreamCount()
	require.True(t, p.Retire(old, errors.New("first")))
	require.Eventually(t, func() bool { return len(p.LoadConns()) == 2 }, 5*time.Second, time.Millisecond)

	assert.False(t, p.Retire(old, errors.New("second")))

	assert.Never(t, func() bool { return n.Load() > 2 }, 50*time.Millisecond, 5*time.Millisecond)
	old.DecStreamCount()
	awaitRemoved(t, old)
}

func TestPool_RetireAConnectionThatIsDrainingOrIdle(t *testing.T) {
	for _, state := range []State{StateDraining, StateIdle} {
		dial, _ := dialCounter()
		p := startedPool(t, baseConfig(), dial)
		keep, err := p.AddConn()
		require.NoError(t, err)
		w, err := p.AddConn()
		require.NoError(t, err)
		w.setState(state)

		require.True(t, p.Retire(w, errors.New("gone")), "state %d", state)

		assert.Equal(t, StateRetiring, w.GetState())
		awaitRemoved(t, w)
		assert.Equal(t, []*Wrapper[*fakeConn]{keep}, p.LoadConns())
	}
}

func TestPool_RetireTakesAConnectionOutOfPickConn(t *testing.T) {
	dial, _ := dialCounter()
	cfg := baseConfig()
	cfg.MinConnections = 2
	p := startedPool(t, cfg, dial)
	a, err := p.AddConn()
	require.NoError(t, err)
	b, err := p.AddConn()
	require.NoError(t, err)
	a.IncStreamCount()
	b.IncStreamCount()
	b.IncStreamCount()
	require.Same(t, a, p.PickConn())

	require.True(t, p.Retire(a, errors.New("gone")))

	require.Eventually(t, func() bool {
		w := p.PickConn()
		return w != nil && w != a
	}, 5*time.Second, time.Millisecond)
	a.DecStreamCount()
}

func TestPool_RetireOnAStoppingPoolDoesNotReplace(t *testing.T) {
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)
	w.IncStreamCount()
	p.Stop()

	p.Retire(w, errors.New("late"))

	assert.Never(t, func() bool { return n.Load() > 1 }, 50*time.Millisecond, 5*time.Millisecond)
	w.DecStreamCount()
}

// With the dial backoff running, the replacement waits for it, and the callers
// that are waiting for a connection wait with it.
func TestPool_RetireReplacementWaitsOutTheBackoff(t *testing.T) {
	withDialBackoff(t, 120*time.Millisecond, time.Minute)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)
	start := time.Now()
	p.backoff.fail(start, errors.New("the destination refuses connections"))

	require.True(t, p.Retire(w, errors.New("gone")))

	assert.Never(t, func() bool { return n.Load() > 1 }, 60*time.Millisecond, 5*time.Millisecond,
		"no dial while the pool backs off")
	require.Eventually(t, func() bool { return n.Load() == 2 }, 5*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(start), time.Duration(float64(120*time.Millisecond)*0.8))
}

func TestPool_RetireLogsWhyAndWhatWasInFlight(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	dial, _ := dialCounter()
	p := newPoolWithDial(fixedConfig(baseConfig()), dial)
	p.Logger = zap.New(core)
	p.LogPrefix = "http2"
	p.ID = "10.0.0.1:80"
	require.NoError(t, p.Start(0, false))
	defer func() { p.Stop(); p.Wait() }()
	w, err := p.AddConn()
	require.NoError(t, err)
	w.IncStreamCount()
	reason := errors.New("peer sent GOAWAY")

	require.True(t, p.Retire(w, reason))

	entries := logs.FilterMessage("http2: retiring connection").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	assert.Equal(t, "10.0.0.1:80", fields["peer"])
	assert.Equal(t, true, fields["was_ready"])
	assert.EqualValues(t, 1, fields["in_flight"])
	assert.Equal(t, "peer sent GOAWAY", fields["error"])
	w.DecStreamCount()
}

func TestPool_RetiringConnectionsCountAsDrainingInTheGauges(t *testing.T) {
	shared, reporter := newTestReporter()
	dial := newGatedDial()
	dial.open()
	cfg := baseConfig()
	cfg.MinConnections = 2
	p := NewPool(context.Background(), fixedConfig(cfg), dial.dial, zap.NewNop(), "test-pool", reporter)
	attachFakeWatcher(p)
	require.NoError(t, p.Start(2, false))
	defer func() { dial.open(); p.Stop(); p.Wait() }()
	w := p.LoadConns()[0]
	w.IncStreamCount()
	// The replacement is held back, so that the gauges show the pool without it.
	dial.hold()

	require.True(t, p.Retire(w, errors.New("gone")))

	active, draining, idle := reportedGauges(shared)
	assert.EqualValues(t, 1, active, "the other connection stays")
	assert.EqualValues(t, 1, draining, "it takes no new streams but is still carrying one")
	assert.Zero(t, idle)
	w.DecStreamCount()
}

// A retiring connection that nobody retires through the pool (it is not told
// of the replacement) still leaves the pool when its last stream ends.
func TestPool_RetiringConnectionIsRemovedWhenItsLastStreamEnds(t *testing.T) {
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	a, err := p.AddConn()
	require.NoError(t, err)
	b, err := p.AddConn()
	require.NoError(t, err)
	a.IncStreamCount()
	a.IncStreamCount()
	require.True(t, a.Retire())

	a.DecStreamCount()
	assert.NoError(t, a.Context().Err())
	a.DecStreamCount()

	awaitRemoved(t, a)
	assert.Equal(t, []*Wrapper[*fakeConn]{b}, p.LoadConns())
}

// --- Retire: connections that are retired soon after they are ready ---

// retireAndAwait retires w and waits until it has left the pool.
func retireAndAwait(t *testing.T, p *Pool[*fakeConn], w *Wrapper[*fakeConn], reason string) {
	t.Helper()
	require.True(t, p.Retire(w, errors.New(reason)))
	awaitRemoved(t, w)
}

// soleConn returns the pool's only connection, once it has an active one.
func soleConn(t *testing.T, p *Pool[*fakeConn]) *Wrapper[*fakeConn] {
	t.Helper()
	var w *Wrapper[*fakeConn]
	require.Eventually(t, func() bool {
		conns := p.LoadConns()
		if len(conns) != 1 || !conns[0].IsActive() {
			return false
		}
		w = conns[0]
		return true
	}, 5*time.Second, time.Millisecond, "the pool has one active connection")
	return w
}

// A peer that accepts connections and drops them as soon as they are ready would
// be redialed as fast as it drops them. The first such connection is replaced
// at once, as after a peer restarts. The replacement of the next backs off, as
// after a failed dial, and callers are told why.
func TestPool_RetireBacksOffFromTheSecondConnectionThatDiesYoung(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour) // once begun, the backoff outlasts the test
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	first, err := p.AddConn() // no ReadyNow: it starts ready
	require.NoError(t, err)

	retireAndAwait(t, p, first, "peer sent GOAWAY")
	second := soleConn(t, p)
	assert.EqualValues(t, 2, n.Load(), "the first is replaced at once")
	assert.False(t, backoffRuns(p))

	retireAndAwait(t, p, second, "peer sent GOAWAY again")

	assert.Never(t, func() bool { return n.Load() > 2 }, 200*time.Millisecond, 5*time.Millisecond,
		"the second is not replaced while the pool backs off")
	assert.True(t, backoffRuns(p))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = p.AcquireConn(ctx)
	require.Error(t, err)
	assert.ErrorContains(t, err, "dialing again in")
	assert.ErrorContains(t, err, "peer sent GOAWAY again")
	assert.ErrorContains(t, err, "was retired")
	assert.ErrorContains(t, err, "after it was dialed, having carried no call")
	assert.EqualValues(t, 2, n.Load(), "no dial for the caller either")
}

func TestPool_RetireReplacementsResumeWhenTheBackoffOfYoungDeathsEnds(t *testing.T) {
	withDialBackoff(t, 50*time.Millisecond, 50*time.Millisecond)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	first, err := p.AddConn()
	require.NoError(t, err)
	retireAndAwait(t, p, first, "peer sent GOAWAY")
	second := soleConn(t, p)
	start := time.Now()

	retireAndAwait(t, p, second, "peer sent GOAWAY")

	require.Eventually(t, func() bool { return n.Load() == 3 }, 5*time.Second, time.Millisecond,
		"the pool dials again when the backoff ends, with no caller to ask it to")
	assert.GreaterOrEqual(t, time.Since(start), time.Duration(float64(50*time.Millisecond)*0.8))
	soleConn(t, p)
}

// A connection that carried a call shows that the peer serves, so a peer that
// closes connections after a call or two is not backed off from.
func TestPool_RetireOfAConnectionThatCarriedACallDoesNotBackOff(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)

	for range 4 {
		w.IncStreamCount()
		w.DecStreamCount()
		retireAndAwait(t, p, w, "peer sent GOAWAY")
		w = soleConn(t, p)
	}

	assert.EqualValues(t, 5, n.Load(), "every one is replaced at once")
	assert.False(t, backoffRuns(p))
}

func TestPool_RetireOfAConnectionThatLivedLongEnoughDoesNotBackOff(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	withMinStableConnAge(t, 10*time.Millisecond)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)

	for range 4 {
		time.Sleep(15 * time.Millisecond)
		retireAndAwait(t, p, w, "peer closed the connection")
		w = soleConn(t, p)
	}

	assert.EqualValues(t, 5, n.Load())
	assert.False(t, backoffRuns(p))
}

// A connection that never became ready is not a young death: MarkFailed backs
// off for it, and does so by itself.
func TestPool_RetireOfAConnectionThatNeverWasReadyIsNotAYoungDeath(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	p.ReadyNow = func(*fakeConn) bool { return false }
	w, err := p.AddConn()
	require.NoError(t, err)

	for range 4 {
		retireAndAwait(t, p, w, "peer closed the connection")
		w = soleConn(t, p)
	}

	assert.EqualValues(t, 5, n.Load())
	assert.False(t, backoffRuns(p))
	assert.Zero(t, p.backoff.youngDeaths)
}

// Each connection of a run is ready for a moment. That does not end the
// backoff, as it ends the backoff of failed dials.
func TestPool_ReadyAgainDoesNotEndTheBackoffOfYoungDeaths(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, _ := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	w, err := p.AddConn()
	require.NoError(t, err)
	retireAndAwait(t, p, w, "peer sent GOAWAY")
	w = soleConn(t, p)
	retireAndAwait(t, p, w, "peer sent GOAWAY")
	require.True(t, backoffRuns(p))

	p.ReadyNow = func(*fakeConn) bool { return false }
	fresh, err := p.AddConn()
	require.NoError(t, err)
	p.MarkReady(fresh)

	assert.True(t, fresh.IsReady())
	assert.True(t, backoffRuns(p))
}

// Another connection that retires after it has proved itself ends the run, and
// the replacement that was waiting is dialed.
func TestPool_ARetirementOfAStableConnectionEndsTheBackoffOfYoungDeaths(t *testing.T) {
	withDialBackoff(t, time.Hour, time.Hour)
	dial, n := dialCounter()
	p := startedPool(t, baseConfig(), dial)
	stable, err := p.AddConn()
	require.NoError(t, err)
	stable.IncStreamCount() // it carried a call
	for range 2 {           // the pool has the stable one, so these are not replaced
		w, err := p.AddConn()
		require.NoError(t, err)
		retireAndAwait(t, p, w, "peer sent GOAWAY")
	}
	require.True(t, backoffRuns(p))
	require.EqualValues(t, 3, n.Load())

	require.True(t, p.Retire(stable, errors.New("peer sent GOAWAY")))

	require.Eventually(t, func() bool { return n.Load() == 4 }, 5*time.Second, time.Millisecond,
		"the pool is empty, and dials at once")
	assert.False(t, backoffRuns(p))
	stable.DecStreamCount()
}
