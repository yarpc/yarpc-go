// Copyright (c) 2026 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons whom the Software is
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
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScaleUpBackoff(t *testing.T) {
	tests := []struct {
		name     string
		failures int
		unit     float64
		want     time.Duration
	}{
		{"first failure, no jitter", 1, 0.5, time.Second},
		{"second failure doubles", 2, 0.5, 2 * time.Second},
		{"third failure doubles again", 3, 0.5, 4 * time.Second},
		{"fifth failure", 5, 0.5, 16 * time.Second},
		{"sixth failure reaches the cap", 6, 0.5, 30 * time.Second},
		{"stays at the cap", 7, 0.5, 30 * time.Second},
		{"far past the cap", 1 << 30, 0.5, 30 * time.Second},
		{"zero failures count as one", 0, 0.5, time.Second},
		{"negative failures count as one", -3, 0.5, time.Second},
		{"lowest jitter shortens by a quarter", 1, 0, 750 * time.Millisecond},
		{"lowest jitter at the cap", 6, 0, 22500 * time.Millisecond},
		{"highest jitter lengthens by a quarter", 1, 1, 1250 * time.Millisecond},
		{"highest jitter at the cap", 6, 1, 37500 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, float64(tt.want), float64(scaleUpBackoff(tt.failures, tt.unit)), float64(time.Millisecond))
		})
	}
}

func TestScaleUpBackoffNeverShrinksAsFailuresGrow(t *testing.T) {
	for _, unit := range []float64{0, 0.25, 0.5, 0.75, 0.999} {
		var prev time.Duration
		for failures := 1; failures <= 12; failures++ {
			got := scaleUpBackoff(failures, unit)
			assert.GreaterOrEqual(t, got, prev, "unit %v, failures %d", unit, failures)
			prev = got
		}
	}
}

func TestNoteDialFailureStartsBackoff(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())

	require.False(t, p.inScaleUpBackoff(), "no backoff before any failure")

	before := time.Since(p.createdAt)
	got := p.noteDialFailure()

	assert.EqualValues(t, 1, p.scaleUpFailures.Load())
	assert.True(t, p.inScaleUpBackoff())
	assert.GreaterOrEqual(t, got, 750*time.Millisecond)
	assert.LessOrEqual(t, got, 1250*time.Millisecond)
	retryAfter := time.Duration(p.retryAfterNano.Load())
	assert.GreaterOrEqual(t, retryAfter, before+750*time.Millisecond)
	assert.LessOrEqual(t, retryAfter, time.Since(p.createdAt)+1250*time.Millisecond)
}

// A backoff is a point on the pool's own clock, which counts from the pool's
// creation on the monotonic clock, not a wall-clock time: setting the wall clock
// back must not extend it. On the wall clock the same value would be about
// 1.7e18 nanoseconds.
func TestNoteDialFailureCountsFromPoolCreation(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())

	p.noteDialFailure()

	assert.Less(t, time.Duration(p.retryAfterNano.Load()), time.Minute)
}

func TestNoteDialFailureInsideBackoffDoesNotLengthenIt(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	p.createdAt = p.createdAt.Add(-time.Hour) // a pool that has been running for a while
	p.noteDialFailure()
	retryAfter := p.retryAfterNano.Load()

	got := p.noteDialFailure()

	assert.EqualValues(t, 1, p.scaleUpFailures.Load(), "the second failure belongs to the same round")
	assert.Equal(t, retryAfter, p.retryAfterNano.Load())
	assert.Positive(t, got, "the remaining backoff is reported")
	assert.LessOrEqual(t, got, 1250*time.Millisecond)
}

func TestNoteDialFailureAfterBackoffLengthensIt(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	for want := 1; want <= 4; want++ {
		// Let the previous backoff run out, as it would after waiting.
		p.retryAfterNano.Store(p.backoffNow() - int64(time.Millisecond))
		require.False(t, p.inScaleUpBackoff())

		got := p.noteDialFailure()

		assert.EqualValues(t, want, p.scaleUpFailures.Load())
		wantBackoff := time.Second << (want - 1)
		assert.InDelta(t, float64(wantBackoff), float64(got), float64(wantBackoff)/4+float64(time.Millisecond))
	}
}

func TestNoteDialFailureCountsEachBackoffOnce(t *testing.T) {
	shared, reporter := newTestReporter()
	p := newBarePool(t, baseConfig(), reporter)

	p.noteDialFailure()
	p.noteDialFailure() // inside the backoff it started: not another one
	assert.EqualValues(t, 1, shared.scaleUpBackoffsTotal.Load())

	// Once it has run out, a failed round lengthens it, which counts again.
	p.retryAfterNano.Store(p.backoffNow() - int64(time.Millisecond))
	p.noteDialFailure()
	assert.EqualValues(t, 2, shared.scaleUpBackoffsTotal.Load())

	p.noteDialSuccess()
	assert.EqualValues(t, 2, shared.scaleUpBackoffsTotal.Load(), "ending a backoff is not counted")
}

func TestNoteDialSuccessEndsBackoff(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	p.noteDialFailure()
	require.True(t, p.inScaleUpBackoff())

	p.noteDialSuccess()

	assert.False(t, p.inScaleUpBackoff())
	assert.Zero(t, p.retryAfterNano.Load())
	assert.Zero(t, p.scaleUpFailures.Load())

	// The next failure starts over at the shortest backoff.
	got := p.noteDialFailure()
	assert.EqualValues(t, 1, p.scaleUpFailures.Load())
	assert.LessOrEqual(t, got, 1250*time.Millisecond)
}

func TestNoteDialSuccessWithoutBackoffChangesNothing(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())

	p.noteDialSuccess()

	assert.Zero(t, p.retryAfterNano.Load())
	assert.Zero(t, p.scaleUpFailures.Load())
}

// scaleUpPool builds a pool of one connection, with a scale-up threshold low
// enough that every request wants another connection, whose dials after the
// first fail while fail is set. calls counts every dial.
func scaleUpPool(t *testing.T, fail *atomic.Bool, calls *atomic.Int32) *Pool[*fakeConn] {
	t.Helper()
	cfg := baseConfig()
	cfg.MaxConcurrentStreams = 1
	cfg.ScaleUpThreshold = 0.5
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		if calls.Add(1) > 1 && fail.Load() {
			return nil, errors.New("dial failed")
		}
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(1, false))
	t.Cleanup(func() { p.Stop(); p.Wait() })
	return p
}

func waitScaleUpIdle(t *testing.T, p *Pool[*fakeConn]) {
	t.Helper()
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
}

func TestScaler_TryScaleUpBacksOffAfterFailedDial(t *testing.T) {
	var fail atomic.Bool
	var calls atomic.Int32
	fail.Store(true)
	p := scaleUpPool(t, &fail, &calls)
	conn := p.LoadConns()[0]

	p.TryScaleUp(conn)
	require.Eventually(t, func() bool {
		return calls.Load() == 2 && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	require.True(t, p.inScaleUpBackoff())

	for range 1000 {
		p.TryScaleUp(conn)
	}
	// A worker started by mistake would have dialed by now.
	time.Sleep(20 * time.Millisecond)

	assert.EqualValues(t, 2, calls.Load(), "no dial while backing off")
	assert.EqualValues(t, 1, p.scaleUpFailures.Load())
	assert.Len(t, p.LoadConns(), 1)
}

func TestScaler_TryScaleUpDialsAgainOnceBackoffEnds(t *testing.T) {
	var fail atomic.Bool
	var calls atomic.Int32
	fail.Store(true)
	p := scaleUpPool(t, &fail, &calls)
	conn := p.LoadConns()[0]

	p.TryScaleUp(conn)
	waitScaleUpIdle(t, p)
	require.EqualValues(t, 2, calls.Load())

	// Backoff over, destination still refusing: the next round fails too and
	// the backoff doubles.
	p.retryAfterNano.Store(p.backoffNow() - int64(time.Millisecond))
	p.TryScaleUp(conn)
	require.Eventually(t, func() bool {
		return calls.Load() == 3 && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	assert.EqualValues(t, 2, p.scaleUpFailures.Load())
	remaining := time.Duration(p.retryAfterNano.Load() - p.backoffNow())
	assert.InDelta(t, float64(2*time.Second), float64(remaining), float64(600*time.Millisecond))

	// Backoff over, destination accepting again: the pool grows and the
	// backoff is forgotten.
	fail.Store(false)
	p.retryAfterNano.Store(p.backoffNow() - int64(time.Millisecond))
	p.TryScaleUp(conn)
	require.Eventually(t, func() bool {
		return len(p.LoadConns()) == 2 && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	assert.False(t, p.inScaleUpBackoff())
	assert.Zero(t, p.retryAfterNano.Load())
	assert.Zero(t, p.scaleUpFailures.Load())
}

func TestScaler_TryScaleUpGateAppliesToMinConnectionFill(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 1
	var calls atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		calls.Add(1)
		return nil, errors.New("dial failed")
	})
	require.NoError(t, p.Start(0, false))
	defer func() { p.Stop(); p.Wait() }()

	// No connection at all: below MinConnections, with no load to speak of.
	p.TryScaleUp(nil)
	require.Eventually(t, func() bool {
		return calls.Load() >= 1 && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	dialed := calls.Load()
	require.True(t, p.inScaleUpBackoff(), "a failed fill backs off too")

	for range 1000 {
		p.TryScaleUp(nil)
	}
	time.Sleep(20 * time.Millisecond)

	assert.Equal(t, dialed, calls.Load(), "no fill dial while backing off")
}

func TestScaler_MonitorFillIsNotGatedByBackoff(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 2
	var calls atomic.Int32
	p, _ := newTestPool(t, cfg)
	require.NoError(t, p.Start(1, false))
	defer func() { p.Stop(); p.Wait() }()
	p.Dial = func(context.Context) (*fakeConn, error) {
		calls.Add(1)
		return &fakeConn{}, nil
	}
	p.noteDialFailure()
	require.True(t, p.inScaleUpBackoff())

	p.ensureMinConnections()

	assert.EqualValues(t, 1, calls.Load(), "the monitor's own pass runs on its own schedule")
	assert.Len(t, p.LoadConns(), 2)
	assert.False(t, p.inScaleUpBackoff(), "a dial that works ends the backoff")
}

func TestScaler_FillFailureStartsBackoff(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 3
	var calls atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		if calls.Add(1) > 1 {
			return nil, errors.New("dial failed")
		}
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(1, false))
	defer func() { p.Stop(); p.Wait() }()

	p.ensureMinConnections()

	assert.EqualValues(t, 1, p.scaleUpFailures.Load())
	assert.True(t, p.inScaleUpBackoff())
}

// A fill whose dial fails starts a backoff, and the same round does not go on to
// dial for the load: the destination has just refused, so those dials would fail
// the same way, and each would first wait for its connection to become ready.
func TestScaler_FailedFillDoesNotDialForTheLoad(t *testing.T) {
	cfg := engineConfig()
	cfg.MinConnections = 3
	var dials atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		if dials.Add(1) > 1 {
			return nil, errors.New("dial failed")
		}
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(1, false))
	defer func() { p.Stop(); p.Wait() }()
	conn := p.LoadConns()[0]
	setLoad(conn, 600) // a load that calls for several connections

	p.TryScaleUp(conn)

	require.Eventually(t, func() bool {
		return dials.Load() >= 2 && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	assert.EqualValues(t, 2, dials.Load(), "the failed fill dial is the round's only one besides the first connection")
	assert.EqualValues(t, 1, p.scaleUpFailures.Load())
	assert.True(t, p.inScaleUpBackoff())
	assert.Len(t, p.LoadConns(), 1)
}

// A round that starts while backing off is there to reuse a parked connection.
// It must not dial for the part of the load that reuse cannot carry.
func TestScaler_RoundStartedDuringBackoffNeverDialsForTheLoad(t *testing.T) {
	cfg := engineConfig()
	var dials atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		dials.Add(1)
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
	conns[1].setIdleNow()
	setLoad(conns[0], 600) // a load that calls for several connections
	dialsBefore := dials.Load()

	p.noteDialFailure()
	require.True(t, p.inScaleUpBackoff())
	p.TryScaleUp(conns[0])

	require.Eventually(t, func() bool {
		return conns[1].GetState() == StateActive && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	assert.Equal(t, dialsBefore, dials.Load(), "a round during a backoff dials nothing")
	assert.Len(t, p.LoadConns(), 2)
}

func TestHasReactivatableConn(t *testing.T) {
	cancelled := func(w *Wrapper[*fakeConn]) *Wrapper[*fakeConn] {
		w.Cancel()
		return w
	}
	tests := []struct {
		name  string
		conns []*Wrapper[*fakeConn]
		want  bool
	}{
		{"empty pool", nil, false},
		{"only active connections", []*Wrapper[*fakeConn]{makeWrapper(StateActive, 0), makeWrapper(StateActive, 9)}, false},
		{"an idle connection", []*Wrapper[*fakeConn]{makeWrapper(StateActive, 0), makeWrapper(StateIdle, 0)}, true},
		{"a draining connection", []*Wrapper[*fakeConn]{makeWrapper(StateDraining, 3)}, true},
		{"an idle connection already cancelled", []*Wrapper[*fakeConn]{cancelled(makeWrapper(StateIdle, 0))}, false},
		{"a draining connection already cancelled", []*Wrapper[*fakeConn]{cancelled(makeWrapper(StateDraining, 3))}, false},
		{"a connection being closed", []*Wrapper[*fakeConn]{makeWrapper(StateClosing, 0)}, false},
		{"an idle connection that is not ready", []*Wrapper[*fakeConn]{makeNotReady(StateIdle, 0)}, false},
		{"a draining connection that is not ready", []*Wrapper[*fakeConn]{makeNotReady(StateDraining, 3)}, false},
		{"one that is ready among those that are not", []*Wrapper[*fakeConn]{makeNotReady(StateIdle, 0), makeNotReady(StateDraining, 1), makeWrapper(StateDraining, 1)}, true},
		{"one usable among unusable", []*Wrapper[*fakeConn]{makeWrapper(StateClosing, 0), cancelled(makeWrapper(StateIdle, 0)), makeWrapper(StateDraining, 1)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newBarePool(t, baseConfig(), nil, tt.conns...)
			assert.Equal(t, tt.want, p.hasReactivatableConn())
		})
	}
}

// A destination that refuses new connections may still serve the ones the
// pool has. Reactivating an idle or draining connection dials nothing, so it
// must keep working while the pool backs off from dialing.
func TestScaler_BackoffStillReactivatesConnections(t *testing.T) {
	for _, tt := range []struct {
		name  string
		state State
	}{
		{"idle", StateIdle},
		{"draining", StateDraining},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.MaxConcurrentStreams = 1
			cfg.ScaleUpThreshold = 0.5
			var dials atomic.Int32
			p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
				dials.Add(1)
				return &fakeConn{}, nil
			})
			require.NoError(t, p.Start(2, false))
			defer func() { p.Stop(); p.Wait() }()
			conns := p.LoadConns()
			require.True(t, conns[1].TransitionState(StateActive, StateDraining))
			if tt.state == StateIdle {
				require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
				conns[1].setIdleNow()
			}
			dialsBefore := dials.Load()

			p.noteDialFailure()
			retryAfter := p.retryAfterNano.Load()
			require.True(t, p.inScaleUpBackoff())

			p.TryScaleUp(conns[0])

			require.Eventually(t, func() bool {
				return conns[1].GetState() == StateActive && atomic.LoadInt32(&p.isScaling) == 0
			}, 2*time.Second, time.Millisecond)
			assert.Equal(t, dialsBefore, dials.Load(), "a round during a backoff never dials")
			assert.True(t, p.inScaleUpBackoff(), "reactivating does not end the backoff")
			assert.Equal(t, retryAfter, p.retryAfterNano.Load())
			assert.EqualValues(t, 1, p.scaleUpFailures.Load())
		})
	}
}

func TestScaler_BackoffWithNothingToReactivateStartsNoRound(t *testing.T) {
	cfg := baseConfig()
	cfg.MaxConcurrentStreams = 1
	cfg.ScaleUpThreshold = 0.5
	var dials atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		dials.Add(1)
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()
	dialsBefore := dials.Load()
	p.noteDialFailure()

	// With a load that wants another connection and nothing to reactivate, a
	// round that started would dial.
	for range 100 {
		p.TryScaleUp(p.LoadConns()[0])
	}
	time.Sleep(20 * time.Millisecond)

	assert.Equal(t, dialsBefore, dials.Load(), "no round may start while backing off with nothing to reuse")
	assert.Equal(t, int32(0), atomic.LoadInt32(&p.isScaling))

	// Nor does the call start a goroutine to find that out, which would cost
	// every request over the threshold one for as long as the backoff lasts.
	// With a single P a goroutine that was started cannot have run, and so
	// cannot have finished, by the time the call returns.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	p.TryScaleUp(p.LoadConns()[0])
	assert.Equal(t, int32(0), atomic.LoadInt32(&p.isScaling), "no goroutine is started to find nothing to do")
}

// A round that starts while backing off reuses one parked connection and stops.
// Even when that leaves the pool short of its minimum it does not dial for the
// rest: the destination has just refused, and the monitor refills on its own
// schedule.
func TestScaler_RoundDuringBackoffDoesNotDialToFillTheMinimum(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 3
	var dials atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		dials.Add(1)
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
	conns[1].setIdleNow()
	dialsBefore := dials.Load()
	p.noteDialFailure()

	p.TryScaleUp(conns[0])

	require.Eventually(t, func() bool {
		return conns[1].GetState() == StateActive && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	assert.Equal(t, dialsBefore, dials.Load(), "the pool is a connection short of its minimum, and stays so until the backoff ends")
	assert.Len(t, p.LoadConns(), 2)
}

func TestScaler_BackoffMinFillStillReactivates(t *testing.T) {
	// Below MinConnections with an idle connection to spare: the round may
	// not dial, but it brings the idle one back.
	cfg := baseConfig()
	cfg.MinConnections = 2
	var dials atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		dials.Add(1)
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
	conns[1].setIdleNow()
	dialsBefore := dials.Load()
	p.noteDialFailure()

	p.TryScaleUp(conns[0])

	require.Eventually(t, func() bool {
		return conns[1].GetState() == StateActive && atomic.LoadInt32(&p.isScaling) == 0
	}, 2*time.Second, time.Millisecond)
	assert.Equal(t, dialsBefore, dials.Load())
}

func TestScaler_ReactivateWhileBackingOffReportsMetrics(t *testing.T) {
	shared, reporter := newTestReporter()
	cfg := baseConfig()
	idle := makeIdleWrapper(time.Now())
	p := newBarePool(t, cfg, reporter, makeWrapper(StateActive, 0), idle)

	p.reactivateWhileBackingOff()

	assert.Equal(t, StateActive, idle.GetState())
	assert.EqualValues(t, 1, shared.idleReactivationTotal.Load())
	assert.Zero(t, shared.scaleUpTotal.Load(), "a reactivation is not a scale-up dial")
	active, draining, idleCount := reportedGauges(shared)
	assert.EqualValues(t, 2, active, "the connection gauges follow the reactivation")
	assert.Zero(t, draining)
	assert.Zero(t, idleCount)
}

func TestScaler_ReactivateWhileBackingOffWithNothingToReactivate(t *testing.T) {
	shared, reporter := newTestReporter()
	p := newBarePool(t, baseConfig(), reporter, makeWrapper(StateActive, 0))

	p.reactivateWhileBackingOff()

	assert.Zero(t, shared.idleReactivationTotal.Load())
}

// TestScaler_TryScaleUpDialStormDuringOutage is the regression test for the
// retry storm: every request over the threshold used to start a dial the
// moment the previous one failed, so a destination refusing connections was
// dialed as fast as the dials failed.
func TestScaler_TryScaleUpDialStormDuringOutage(t *testing.T) {
	var fail atomic.Bool
	var calls atomic.Int32
	fail.Store(true)
	cfg := baseConfig()
	cfg.MaxConcurrentStreams = 1
	cfg.ScaleUpThreshold = 0.5
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		if calls.Add(1) > 1 && fail.Load() {
			time.Sleep(time.Millisecond)
			return nil, errors.New("connection refused")
		}
		return &fakeConn{}, nil
	})
	require.NoError(t, p.Start(1, false))
	defer func() { p.Stop(); p.Wait() }()
	conn := p.LoadConns()[0]

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				conn.IncStreamCount()
				p.TryScaleUp(conn)
				conn.DecStreamCount()
			}
		}()
	}
	wg.Wait()
	waitScaleUpIdle(t, p)

	assert.EqualValues(t, 2, calls.Load(), "one dial for the first connection, one failed scale-up dial")
	assert.Len(t, p.LoadConns(), 1)
}
