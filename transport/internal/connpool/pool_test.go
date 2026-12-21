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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/zap"
)

// fakeConn is a minimal Conn implementation for tests.
type fakeConn struct {
	id     int
	closed atomic.Bool
}

func (c *fakeConn) Close() error {
	c.closed.Store(true)
	return nil
}

// attachFakeWatcher wires a fake per-connection watcher goroutine onto
// OnConnAdded: it waits for the wrapper's context to be cancelled, then
// closes the connection, removes it from the pool, refreshes metrics, closes
// StoppedC, and finally reports itself done to the pool's connWg. Without
// this, Stop/Wait would hang forever, since AddConn's connWg.Add(1) is only
// ever balanced by a watcher calling ConnDone.
func attachFakeWatcher(p *Pool[*fakeConn]) {
	p.OnConnAdded = func(w *Wrapper[*fakeConn]) {
		<-w.Context().Done()
		_ = w.Conn.Close()
		p.Remove(w)
		p.RefreshMetrics()
		close(w.StoppedC)
		p.ConnDone()
	}
}

// liveConfig is a Config source whose value can be swapped while a pool is
// running, to exercise config changes taking effect on the next decision.
type liveConfig struct{ v atomic.Pointer[Config] }

func newLiveConfig(c Config) *liveConfig {
	l := &liveConfig{}
	l.set(c)
	return l
}

func (l *liveConfig) get() Config  { return *l.v.Load() }
func (l *liveConfig) set(c Config) { l.v.Store(&c) }

// fixedConfig returns a Config accessor that always yields cfg.
func fixedConfig(cfg Config) func() Config {
	return func() Config { return cfg }
}

// newTestPool builds a Pool with a no-op logger and a fake watcher wired via
// attachFakeWatcher.
func newTestPool(t *testing.T, cfg Config) (*Pool[*fakeConn], *atomic.Int32) {
	t.Helper()
	return newTestPoolLive(t, newLiveConfig(cfg))
}

// newTestPoolLive is newTestPool with a config the test can change later.
func newTestPoolLive(t *testing.T, lc *liveConfig) (*Pool[*fakeConn], *atomic.Int32) {
	t.Helper()
	var nextID atomic.Int32
	dial := func(_ context.Context) (*fakeConn, error) {
		return &fakeConn{id: int(nextID.Add(1))}, nil
	}
	p := NewPool(context.Background(), lc.get, dial, zap.NewNop(), "test-pool", nil)
	attachFakeWatcher(p)
	return p, &nextID
}

func baseConfig() Config {
	return Config{
		DynamicScalingEnabled:  true,
		MaxConcurrentStreams:   250,
		ScaleUpThreshold:       0.8,
		ScaleDownGap:           0.1,
		MinConnections:         1,
		MaxConnections:         5,
		IdleTimeout:            15 * time.Minute,
		ScalingMonitorInterval: 30 * time.Second,
	}
}

// The background work of a pool, which no caller can recover from, logs through
// a logger that is nil-safe: a pool without one must not panic at any site that
// logs.
func TestPool_WithoutALoggerNothingThatLogsPanics(t *testing.T) {
	cfg := baseConfig()
	cfg.MinConnections = 2
	cfg.MaxConnections = 3
	cfg.MaxConcurrentStreams = 10
	cfg.ScaleUpThreshold = 0.5 // scales up from 5 streams
	cfg.IdleTimeout = time.Nanosecond

	twoLoaded := func(t *testing.T, p *Pool[*fakeConn]) *Wrapper[*fakeConn] {
		t.Helper()
		a, err := p.AddConn()
		require.NoError(t, err)
		b, err := p.AddConn()
		require.NoError(t, err)
		for range 6 {
			a.IncStreamCount()
			b.IncStreamCount()
		}
		return a
	}

	tests := []struct {
		name string
		run  func(t *testing.T, p *Pool[*fakeConn], refuse *atomic.Bool)
	}{
		{"filling the pool", func(t *testing.T, p *Pool[*fakeConn], _ *atomic.Bool) {
			p.Warm()
			settled(t, p)
			assert.Len(t, p.LoadConns(), 2)
		}},
		{"failing to fill the pool", func(t *testing.T, p *Pool[*fakeConn], refuse *atomic.Bool) {
			refuse.Store(true)
			p.Warm()
			settled(t, p)
		}},
		{"scaling up, and being at the maximum", func(t *testing.T, p *Pool[*fakeConn], _ *atomic.Bool) {
			a := twoLoaded(t, p)
			p.TryScaleUp(a)
			settled(t, p)
			require.Len(t, p.LoadConns(), 3)
			for _, w := range p.LoadConns() {
				for w.StreamCount() < 6 {
					w.IncStreamCount()
				}
			}
			p.TryScaleUp(a)
			settled(t, p)
		}},
		{"failing to scale up", func(t *testing.T, p *Pool[*fakeConn], refuse *atomic.Bool) {
			a := twoLoaded(t, p)
			refuse.Store(true)
			p.TryScaleUp(a)
			settled(t, p)
		}},
		{"scaling up by reactivating", func(t *testing.T, p *Pool[*fakeConn], _ *atomic.Bool) {
			a := twoLoaded(t, p)
			c, err := p.AddConn()
			require.NoError(t, err)
			require.True(t, c.TransitionState(StateActive, StateDraining))
			p.TryScaleUp(a)
			settled(t, p)
			assert.True(t, c.IsActive())
		}},
		{"scaling down, and closing the idle connection", func(t *testing.T, p *Pool[*fakeConn], _ *atomic.Bool) {
			for range 3 {
				_, err := p.AddConn()
				require.NoError(t, err)
			}
			p.MaybeScaleDown()
			require.Equal(t, 1, stateCount(p.LoadConns(), StateDraining))
			p.CleanupIdleConns() // draining to idle
			time.Sleep(time.Millisecond)
			p.CleanupIdleConns() // idle for longer than its timeout
		}},
		{"a connection that failed to connect, and a retirement", func(t *testing.T, p *Pool[*fakeConn], _ *atomic.Bool) {
			p.ReadyNow = func(*fakeConn) bool { return false }
			w, err := p.AddConn()
			require.NoError(t, err)
			p.MarkFailed(w, errors.New("never ready"))
			p.Retire(w, errors.New("gone"))
			settled(t, p)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var refuse atomic.Bool
			dial := func(context.Context) (*fakeConn, error) {
				if refuse.Load() {
					return nil, errors.New("refused")
				}
				return &fakeConn{}, nil
			}
			p := NewPool(context.Background(), fixedConfig(cfg), dial, nil, "test-pool", nil)
			attachFakeWatcher(p)
			require.NoError(t, p.Start(0, false))
			t.Cleanup(func() { p.Stop(); p.Wait() })
			tt.run(t, p, &refuse)
		})
	}
}

func TestPool_StartDialsInitialConns(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(3, false))
	defer func() { p.Stop(); p.Wait() }()

	assert.Len(t, p.LoadConns(), 3)
	assert.EqualValues(t, 3, p.connCount.Load())
}

func TestPool_StartPropagatesDialError(t *testing.T) {
	dial := func(_ context.Context) (*fakeConn, error) {
		return nil, errors.New("dial failed")
	}
	p := NewPool(context.Background(), fixedConfig(baseConfig()), dial, zap.NewNop(), "test-pool", nil)
	err := p.Start(1, false)
	assert.Error(t, err)
	assert.ErrorIs(t, p.ctx.Err(), context.Canceled, "a failed initial dial must cancel the pool")
}

// Wait returns for a pool whose Start failed, as it does after Stop, and what
// the connections dialed before the failure had reported is gone with them.
func TestPool_WaitReturnsAfterAFailedStart(t *testing.T) {
	shared, reporter := newTestReporter()
	var dials atomic.Int32
	dial := func(context.Context) (*fakeConn, error) {
		if dials.Add(1) == 2 {
			return nil, errors.New("refused")
		}
		return &fakeConn{}, nil
	}
	p := NewPool(context.Background(), fixedConfig(baseConfig()), dial, zap.NewNop(), "test-pool", reporter)
	attachFakeWatcher(p)

	require.Error(t, p.Start(2, false))

	waited := make(chan struct{})
	go func() {
		p.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Start failed")
	}
	active, draining, idle := reportedGauges(shared)
	assert.Zero(t, active+draining+idle, "the connection dialed before the failure is not left counted")
	assert.Empty(t, p.LoadConns())
}

func TestPool_PickConnPicksLeastLoaded(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(3, false))
	defer func() { p.Stop(); p.Wait() }()

	conns := p.LoadConns()
	conns[0].IncStreamCount()
	conns[0].IncStreamCount()
	conns[1].IncStreamCount()
	// conns[2] has zero load; PickConn should choose it.

	picked := p.PickConn()
	require.NotNil(t, picked)
	assert.Same(t, conns[2], picked)
}

func TestPool_PickConnIgnoresInactive(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()

	conns := p.LoadConns()
	require.True(t, conns[0].TransitionState(StateActive, StateDraining))

	picked := p.PickConn()
	require.NotNil(t, picked)
	assert.Same(t, conns[1], picked)
}

func TestPool_PickConnNilWhenEmpty(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(0, false))
	defer func() { p.Stop(); p.Wait() }()

	assert.Nil(t, p.PickConn())
}

func TestPool_AddConnReadyStateComesFromReadyNow(t *testing.T) {
	tests := []struct {
		desc      string
		readyNow  func(*fakeConn) bool
		wantReady bool
	}{
		{desc: "no hook starts ready", readyNow: nil, wantReady: true},
		{desc: "hook reporting ready", readyNow: func(*fakeConn) bool { return true }, wantReady: true},
		{desc: "hook reporting not ready", readyNow: func(*fakeConn) bool { return false }, wantReady: false},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			p, _ := newTestPool(t, baseConfig())
			p.ReadyNow = tt.readyNow
			require.NoError(t, p.Start(0, false))
			defer func() { p.Stop(); p.Wait() }()

			w, err := p.AddConn()
			require.NoError(t, err)

			assert.Equal(t, tt.wantReady, w.IsReady())
		})
	}
}

// The hook decides the initial state from the connection that was just dialed.
func TestPool_ReadyNowReceivesTheDialedConn(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	var seen *fakeConn
	p.ReadyNow = func(c *fakeConn) bool { seen = c; return false }
	require.NoError(t, p.Start(0, false))
	defer func() { p.Stop(); p.Wait() }()

	w, err := p.AddConn()
	require.NoError(t, err)

	assert.Same(t, w.Conn, seen)
}

// A connection that starts not ready must never be picked ahead of a ready one,
// including in the window before any watcher has run: the state is set before
// the connection is published.
func TestPool_NewConnIsNotPickedAheadOfReadyConnWhileConnecting(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(1, false))
	defer func() { p.Stop(); p.Wait() }()
	first := p.LoadConns()[0]
	for range 50 {
		first.IncStreamCount()
	}

	p.ReadyNow = func(*fakeConn) bool { return false }
	fresh, err := p.AddConn()
	require.NoError(t, err)
	require.Zero(t, fresh.StreamCount(), "the new conn is far less loaded than the first")

	assert.Same(t, first, p.PickConn())

	fresh.SetReady(true)
	assert.Same(t, fresh, p.PickConn(), "once ready, the less-loaded conn wins")
}

func TestPool_PickConnPrefersReadyOverLessLoadedNotReady(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(3, false))
	defer func() { p.Stop(); p.Wait() }()

	conns := p.LoadConns()
	conns[0].SetReady(false) // idle, but not ready
	conns[1].SetReady(false)
	for range 9 {
		conns[2].IncStreamCount()
	}

	assert.Same(t, conns[2], p.PickConn())
}

func TestPool_PickConnFallsBackToLeastLoadedActiveWhenNoneReady(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(3, false))
	defer func() { p.Stop(); p.Wait() }()

	conns := p.LoadConns()
	for _, c := range conns {
		c.SetReady(false)
	}
	conns[0].IncStreamCount()
	conns[0].IncStreamCount()
	conns[1].IncStreamCount()
	// A draining conn is never picked, ready or not.
	require.True(t, conns[2].TransitionState(StateActive, StateDraining))

	picked := p.PickConn()

	require.NotNil(t, picked, "a pool that is still connecting must still hand out a conn")
	assert.Same(t, conns[1], picked)
}

// The ready flag is kept by a connection's watcher and can be late. When the
// transport can say whether a connection is ready, PickConn takes its word, so
// a connection that has stopped being ready does not beat one that is.
func TestPool_PickConnTakesTheTransportsWordOverTheReadyFlag(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()

	conns := p.LoadConns()
	for range 5 {
		conns[1].IncStreamCount()
	}
	// Both are flagged ready, but the first, which is the less loaded, has
	// stopped being ready and its watcher has not noticed.
	p.ConfirmReady = func(c *fakeConn) bool { return c != conns[0].Conn }
	assert.Same(t, conns[1], p.PickConn())

	p.ConfirmReady = func(*fakeConn) bool { return false }
	assert.Same(t, conns[0], p.PickConn(), "with none ready, the least loaded active conn is still handed out")

	p.ConfirmReady = nil
	assert.Same(t, conns[0], p.PickConn(), "without the hook the flag is trusted")
}

// PickConn runs for every request, and ConfirmReady may take a lock, so PickConn
// asks the transport about the connection it is going to return, not about all
// of them. One that the transport does not confirm is passed over for the next
// least loaded.
func TestPool_PickConnAsksTheTransportAboutTheConnectionItReturnsOnly(t *testing.T) {
	conns := []*Wrapper[*fakeConn]{
		makeWrapper(StateActive, 1),
		makeWrapper(StateActive, 2),
		makeWrapper(StateActive, 3),
		makeWrapper(StateActive, 4),
	}
	p := newBarePool(t, baseConfig(), nil, conns...)
	var asked []*fakeConn
	ask := func(confirmed func(*fakeConn) bool) func(*fakeConn) bool {
		asked = nil
		return func(c *fakeConn) bool {
			asked = append(asked, c)
			return confirmed(c)
		}
	}

	p.ConfirmReady = ask(func(*fakeConn) bool { return true })
	assert.Same(t, conns[0], p.PickConn())
	assert.Equal(t, []*fakeConn{conns[0].Conn}, asked, "the least loaded confirms, so it is the only one asked")

	p.ConfirmReady = ask(func(c *fakeConn) bool { return c != conns[0].Conn && c != conns[1].Conn })
	assert.Same(t, conns[2], p.PickConn())
	assert.Equal(t, []*fakeConn{conns[0].Conn, conns[1].Conn, conns[2].Conn}, asked,
		"the two that do not confirm are asked about in order of load, and nothing after the one taken")

	p.ConfirmReady = ask(func(*fakeConn) bool { return false })
	assert.Same(t, conns[0], p.PickConn(), "with none confirmed, the least loaded active conn is handed out")
	assert.Len(t, asked, 4, "each is asked about once")
}

func TestPool_CancelDrivesWatcherToCloseAndDropFromSlice(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()

	conns := p.LoadConns()
	toRemove := conns[0]
	toRemove.Cancel()
	<-toRemove.StoppedC

	assert.True(t, toRemove.Conn.closed.Load())
	assert.Len(t, p.LoadConns(), 1)
	assert.False(t, slices.Contains(p.LoadConns(), toRemove))
	assert.EqualValues(t, 1, p.connCount.Load())

	// Removing twice (once via the watcher above, once directly) is a safe
	// no-op.
	p.Remove(toRemove)
	assert.Len(t, p.LoadConns(), 1)
}

func TestPool_RemoveIsPureCASWithNoSideEffects(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	p.OnConnAdded = nil // no watcher: verify Remove itself has no side effects
	require.NoError(t, p.Start(2, false))
	// AddConn's connWg.Add(1) for each connection is normally balanced by a
	// watcher spawned from OnConnAdded calling ConnDone; simulate that here
	// since this test intentionally has no watcher, so Stop/Wait below can
	// still terminate cleanly.
	defer func() {
		p.ConnDone()
		p.ConnDone()
		p.Stop()
		p.Wait()
	}()

	conns := p.LoadConns()
	toRemove := conns[0]
	p.Remove(toRemove)

	assert.Len(t, p.LoadConns(), 1)
	assert.False(t, slices.Contains(p.LoadConns(), toRemove))
	assert.False(t, toRemove.Conn.closed.Load(), "Remove must not close the connection")
	select {
	case <-toRemove.StoppedC:
		t.Fatal("Remove must not close StoppedC")
	default:
	}

	// Removing a connection not present in the pool is a safe no-op.
	p.Remove(toRemove)
	assert.Len(t, p.LoadConns(), 1)
}

func TestPool_StopClosesAllConnsAndUnblocksWait(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(3, false))

	conns := p.LoadConns()
	p.Stop()
	p.Wait()

	for _, c := range conns {
		assert.True(t, c.Conn.closed.Load())
	}
	assert.Empty(t, p.LoadConns())
}

func TestPool_AddConnAfterStopFails(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(1, false))
	p.Stop()
	p.Wait()

	_, err := p.AddConn()
	assert.ErrorIs(t, err, context.Canceled)
}

func TestPool_ZeroValueLoadConnsAndRemoveAreNilSafe(t *testing.T) {
	var p Pool[*fakeConn]
	assert.Nil(t, p.LoadConns())
	// Must not panic even though connsPtr was never initialized via NewPool.
	p.Remove(&Wrapper[*fakeConn]{})
}

func TestPool_StartTeardownZeroesRealMetricsReporter(t *testing.T) {
	root := metrics.New()
	shared := NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2"})
	reporter := NewReporter(shared)

	var nextID atomic.Int32
	dial := func(_ context.Context) (*fakeConn, error) {
		return &fakeConn{id: int(nextID.Add(1))}, nil
	}
	p := NewPool(context.Background(), fixedConfig(baseConfig()), dial, zap.NewNop(), "test-pool", reporter)
	attachFakeWatcher(p)

	require.NoError(t, p.Start(2, false))
	p.Stop()
	p.Wait()

	snap := root.Snapshot()
	for _, g := range snap.Gauges {
		if g.Name == "conn_pool_active_connections" {
			assert.EqualValues(t, 0, g.Value)
		}
	}
}

func TestPool_ConcurrentPickAndStreamCounting(t *testing.T) {
	p, _ := newTestPool(t, baseConfig())
	require.NoError(t, p.Start(4, false))
	defer func() { p.Stop(); p.Wait() }()

	done := make(chan struct{})
	for range 20 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 50 {
				c := p.PickConn()
				if c == nil {
					continue
				}
				c.IncStreamCount()
				c.DecStreamCount()
			}
		}()
	}
	for range 20 {
		<-done
	}
}

// TestPool_AddConnRecordsDialOutcome pins that AddConn reports exactly one
// dial metric per attempt: a success counts as a dial, a failure as a dial
// failure, never both.
func TestPool_AddConnRecordsDialOutcome(t *testing.T) {
	root := metrics.New()
	reporter := NewReporter(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2"}))

	var fail atomic.Bool
	dial := func(_ context.Context) (*fakeConn, error) {
		if fail.Load() {
			return nil, errors.New("dial failed")
		}
		return &fakeConn{}, nil
	}
	p := NewPool(context.Background(), fixedConfig(baseConfig()), dial, zap.NewNop(), "test-pool", reporter)
	attachFakeWatcher(p)
	require.NoError(t, p.Start(0, false))
	defer func() { p.Stop(); p.Wait() }()

	counts := func() (dials, failures int64) {
		for _, c := range root.Snapshot().Counters {
			switch c.Name {
			case "conn_pool_dials_total":
				dials = c.Value
			case "conn_pool_dial_failures_total":
				failures = c.Value
			}
		}
		return dials, failures
	}

	_, err := p.AddConn()
	require.NoError(t, err)
	d, f := counts()
	assert.EqualValues(t, 1, d)
	assert.Zero(t, f)

	fail.Store(true)
	_, err = p.AddConn()
	require.Error(t, err)
	d, f = counts()
	assert.EqualValues(t, 1, d, "a failed dial must not count as a success")
	assert.EqualValues(t, 1, f)
}

// --- ported from the former transport/grpc metrics tests ---

func TestPool_TeardownZeroesAllSharedGaugesAndKeepsTags(t *testing.T) {
	root := metrics.New()
	shared := NewMetrics(MetricsParams{Meter: root.Scope(), ServiceName: "test-svc", Transport: "grpc"})
	p := NewPool(context.Background(), fixedConfig(baseConfig()),
		func(context.Context) (*fakeConn, error) { return &fakeConn{}, nil },
		zap.NewNop(), "test-pool", NewReporter(shared))
	attachFakeWatcher(p)
	require.NoError(t, p.Start(3, false))

	// Spread connections across all three gauges before stopping.
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	require.True(t, conns[2].TransitionState(StateActive, StateDraining))
	require.True(t, conns[2].TransitionState(StateDraining, StateIdle))
	p.RefreshMetrics()
	active, draining, idle := shared.connectionCount.Load(), shared.drainingConnectionCount.Load(), shared.idleConnectionCount.Load()
	require.EqualValues(t, 1, active)
	require.EqualValues(t, 1, draining)
	require.EqualValues(t, 1, idle)

	p.Stop()
	p.Wait()

	assert.EqualValues(t, 0, shared.connectionCount.Load())
	assert.EqualValues(t, 0, shared.drainingConnectionCount.Load())
	assert.EqualValues(t, 0, shared.idleConnectionCount.Load())
	snap := root.Snapshot()
	require.NotEmpty(t, snap.Gauges)
	for _, g := range snap.Gauges {
		assert.Equal(t, "yarpc", g.Tags["component"], "gauge %s", g.Name)
		assert.Equal(t, "test-svc", g.Tags["service"], "gauge %s", g.Name)
		assert.Equal(t, "grpc", g.Tags["transport"], "gauge %s", g.Name)
	}
}

// TestPool_DynamicScalingTeardownRace hammers the scale-up and scale-down
// paths while stopping a dynamically scaled pool and checks the shared gauges
// return to zero. Run with -race and a high -count to stress the teardown race.
func TestPool_DynamicScalingTeardownRace(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping teardown race stress test in short mode")
	}

	cfg := baseConfig()
	cfg.MinConnections = 2
	cfg.MaxConnections = 4
	cfg.MaxConcurrentStreams = 100

	const iterations = 50
	for range iterations {
		shared := NewMetrics(MetricsParams{Meter: metrics.New().Scope(), Transport: "grpc"})
		var nextID atomic.Int32
		p := NewPool(context.Background(), fixedConfig(cfg),
			func(context.Context) (*fakeConn, error) { return &fakeConn{id: int(nextID.Add(1))}, nil },
			zap.NewNop(), "test-pool", NewReporter(shared))
		attachFakeWatcher(p)
		require.NoError(t, p.Start(2, true))

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					conn := p.PickConn()
					if conn == nil {
						continue
					}
					p.TryScaleUp(conn)
					p.EvaluateScaling()
					atomic.StoreInt32(&conn.streamCount, 85)
				}
			}()
		}

		time.Sleep(5 * time.Millisecond)
		p.Stop()
		wg.Wait()
		p.Wait()

		assert.EqualValues(t, 0, shared.connectionCount.Load())
		assert.EqualValues(t, 0, shared.drainingConnectionCount.Load())
		assert.EqualValues(t, 0, shared.idleConnectionCount.Load())
	}
}
