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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// dialRecorder is a Pool dial function that remembers the connections it
// hands out and how many dials are in progress at once.
type dialRecorder struct {
	mu    sync.Mutex
	conns []*fakeConn

	calls       atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32

	// gate, if set, is waited on (or the dial's context) before each dial
	// returns.
	gate chan struct{}
	// fail, if set, decides whether the n-th dial (counting from 1) fails.
	fail func(n int32) bool
}

func (r *dialRecorder) dial(ctx context.Context) (*fakeConn, error) {
	n := r.calls.Add(1)
	cur := r.inFlight.Add(1)
	defer r.inFlight.Add(-1)
	for {
		old := r.maxInFlight.Load()
		if cur <= old || r.maxInFlight.CompareAndSwap(old, cur) {
			break
		}
	}
	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.fail != nil && r.fail(n) {
		return nil, errors.New("dial failed")
	}
	c := &fakeConn{id: int(n)}
	r.mu.Lock()
	r.conns = append(r.conns, c)
	r.mu.Unlock()
	return c, nil
}

func (r *dialRecorder) dialed() []*fakeConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*fakeConn(nil), r.conns...)
}

// newRecordedPool builds a started pool with a fake watcher whose dials go
// through r, wired to a metrics reporter.
func newRecordedPool(t *testing.T, cfg Config, r *dialRecorder, initial int) (*Pool[*fakeConn], *Metrics) {
	t.Helper()
	shared, reporter := newTestReporter()
	p := NewPool(context.Background(), fixedConfig(cfg), r.dial, zap.NewNop(), "test-pool", reporter)
	attachFakeWatcher(p)
	require.NoError(t, p.Start(initial, false))
	t.Cleanup(func() { p.Stop(); p.Wait() })
	return p, shared
}

// engineConfig is the default HTTP/2 and gRPC pool config: a connection is
// added at 70 of 100 streams, and a scale-up is sized for 69 a connection.
func engineConfig() Config {
	return Config{
		DynamicScalingEnabled:  true,
		MaxConcurrentStreams:   100,
		ScaleUpThreshold:       0.7,
		ScaleDownGap:           0.1,
		MinConnections:         1,
		MaxConnections:         50,
		IdleTimeout:            5 * time.Minute,
		ScalingMonitorInterval: 30 * time.Second,
	}
}

func setLoad(w *Wrapper[*fakeConn], streams int32) { atomic.StoreInt32(&w.streamCount, streams) }

func waitScalingDone(t *testing.T, p *Pool[*fakeConn]) {
	t.Helper()
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&p.isScaling) == 0
	}, 5*time.Second, time.Millisecond)
}

func TestAddReadyConn_PublishesOnlyOnceReady(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, baseConfig(), r, 0)

	inReady := make(chan struct{})
	release := make(chan struct{})
	p.Ready = func(ctx context.Context, _ *fakeConn) error {
		close(inReady)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	type result struct {
		w   *Wrapper[*fakeConn]
		err error
	}
	done := make(chan result, 1)
	go func() {
		w, err := p.AddReadyConn()
		done <- result{w, err}
	}()

	<-inReady
	assert.Empty(t, p.LoadConns(), "a connection is not published before it is ready")
	assert.Nil(t, p.PickConn(), "and cannot be picked")
	assert.EqualValues(t, 0, shared.dialsTotal.Load(), "a dial counts once the connection is ready")
	assert.EqualValues(t, 1, r.calls.Load())

	close(release)
	res := <-done
	require.NoError(t, res.err)
	require.NotNil(t, res.w)
	require.Len(t, p.LoadConns(), 1)
	assert.Same(t, res.w, p.LoadConns()[0])
	assert.Same(t, res.w, p.PickConn())
	assert.EqualValues(t, 1, shared.dialsTotal.Load())
	assert.EqualValues(t, 0, shared.dialFailuresTotal.Load())
}

func TestAddReadyConn_ReadyFailureClosesAndDoesNotPublish(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, baseConfig(), r, 0)
	var watched atomic.Int32
	watch := p.OnConnAdded
	p.OnConnAdded = func(w *Wrapper[*fakeConn]) {
		watched.Add(1)
		watch(w)
	}
	notReady := errors.New("never became ready")
	p.Ready = func(context.Context, *fakeConn) error { return notReady }

	w, err := p.AddReadyConn()

	assert.ErrorIs(t, err, notReady)
	assert.Nil(t, w)
	conns := r.dialed()
	require.Len(t, conns, 1)
	assert.True(t, conns[0].closed.Load(), "a connection that never became ready is closed")
	assert.Empty(t, p.LoadConns())
	assert.Zero(t, watched.Load(), "no watcher is started for a connection that was not published")
	assert.EqualValues(t, 0, shared.dialsTotal.Load(), "it did not count as a dial that worked")
	assert.EqualValues(t, 1, shared.dialFailuresTotal.Load(), "it counts as a failed dial")
}

func TestAddReadyConn_DialFailureSkipsReady(t *testing.T) {
	r := &dialRecorder{fail: func(int32) bool { return true }}
	p, shared := newRecordedPool(t, baseConfig(), r, 0)
	var readyCalls atomic.Int32
	p.Ready = func(context.Context, *fakeConn) error {
		readyCalls.Add(1)
		return nil
	}

	w, err := p.AddReadyConn()

	assert.EqualError(t, err, "dial failed")
	assert.Nil(t, w)
	assert.Zero(t, readyCalls.Load(), "there is no connection to wait for")
	assert.EqualValues(t, 1, shared.dialFailuresTotal.Load())
	assert.EqualValues(t, 0, shared.dialsTotal.Load())
}

func TestAddReadyConn_WithoutReadyHookIsAddConn(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, baseConfig(), r, 0)
	require.Nil(t, p.Ready)

	w, err := p.AddReadyConn()

	require.NoError(t, err)
	assert.Same(t, w, p.PickConn())
	assert.EqualValues(t, 1, shared.dialsTotal.Load())
}

func TestAddConnAndStartDoNotCallReady(t *testing.T) {
	r := &dialRecorder{}
	shared, reporter := newTestReporter()
	p := NewPool(context.Background(), fixedConfig(baseConfig()), r.dial, zap.NewNop(), "test-pool", reporter)
	attachFakeWatcher(p)
	var readyCalls atomic.Int32
	p.Ready = func(context.Context, *fakeConn) error {
		readyCalls.Add(1)
		return errors.New("must not be consulted")
	}

	require.NoError(t, p.Start(2, false))
	defer func() { p.Stop(); p.Wait() }()
	_, err := p.AddConn()
	require.NoError(t, err)

	assert.Zero(t, readyCalls.Load(), "AddConn publishes at once, as it always has")
	assert.Len(t, p.LoadConns(), 3)
	assert.EqualValues(t, 3, shared.dialsTotal.Load())
}

func TestAddReadyConn_ReadyContext(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, baseConfig(), r, 0)
	var readyCtx context.Context
	var deadline time.Time
	p.Ready = func(ctx context.Context, _ *fakeConn) error {
		readyCtx = ctx
		deadline, _ = ctx.Deadline()
		return nil
	}

	before := time.Now()
	_, err := p.AddReadyConn()

	require.NoError(t, err)
	assert.WithinDuration(t, before.Add(defaultReadyTimeout), deadline, time.Second, "waiting is bounded by the ready timeout")
	assert.ErrorIs(t, readyCtx.Err(), context.Canceled, "the context is released once Ready has returned")
}

func TestAddReadyConn_GivesUpWhenReadyTakesTooLong(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, baseConfig(), r, 0)
	p.readyTimeout = 20 * time.Millisecond
	p.Ready = func(ctx context.Context, _ *fakeConn) error {
		<-ctx.Done() // a connection that never becomes ready
		return ctx.Err()
	}

	start := time.Now()
	w, err := p.AddReadyConn()

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, w)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Empty(t, p.LoadConns())
	require.Len(t, r.dialed(), 1)
	assert.True(t, r.dialed()[0].closed.Load())
	assert.EqualValues(t, 1, shared.dialFailuresTotal.Load())
}

func TestAddReadyConn_PoolStopCancelsTheWait(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, baseConfig(), r, 0)
	inReady := make(chan struct{})
	p.Ready = func(ctx context.Context, _ *fakeConn) error {
		close(inReady)
		<-ctx.Done()
		return ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		_, err := p.AddReadyConn()
		done <- err
	}()
	<-inReady
	p.Stop()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not end the wait for the connection to become ready")
	}
	require.Len(t, r.dialed(), 1)
	assert.True(t, r.dialed()[0].closed.Load())
	assert.Empty(t, p.LoadConns())
	waitStopped(t, p)
}

func TestAddReadyConn_PoolStoppedWhileReadyReturnsSuccessfully(t *testing.T) {
	// The connection became ready just as the pool stopped: it must be closed
	// rather than published into a pool that is going away.
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, baseConfig(), r, 0)
	p.Ready = func(context.Context, *fakeConn) error {
		p.Stop()
		return nil
	}

	w, err := p.AddReadyConn()

	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, w)
	require.Len(t, r.dialed(), 1)
	assert.True(t, r.dialed()[0].closed.Load())
	assert.Empty(t, p.LoadConns())
	waitStopped(t, p)
}

func waitStopped(t *testing.T, p *Pool[*fakeConn]) {
	t.Helper()
	select {
	case <-p.stoppedC:
	case <-time.After(5 * time.Second):
		t.Fatal("the pool did not finish stopping")
	}
}

func TestConnsNeeded(t *testing.T) {
	active := func(streams ...int32) []*Wrapper[*fakeConn] {
		var ws []*Wrapper[*fakeConn]
		for _, s := range streams {
			ws = append(ws, makeWrapper(StateActive, s))
		}
		return ws
	}
	withCfg := func(mutate func(*Config)) Config {
		cfg := engineConfig()
		mutate(&cfg)
		return cfg
	}

	tests := []struct {
		name  string
		cfg   Config
		conns []*Wrapper[*fakeConn]
		want  int
	}{
		{"one connection just over the threshold", engineConfig(), active(70), 1},
		{"one connection far over", engineConfig(), active(600), 8}, // 69 streams a connection: nine, one of them present
		{"several connections, all over", engineConfig(), active(100, 100, 100), 2},
		{"two connections and a total of 130", engineConfig(), active(65, 65), 1},
		{"a load that already fits asks for one", engineConfig(), active(90, 90, 0, 0, 0), 1},
		{"exactly one connection's worth", engineConfig(), active(69), 1},
		// The size is the load over 69, rounded up.
		{"exactly two connections' worth", engineConfig(), active(138), 1},
		{"one stream short of two connections' worth", engineConfig(), active(137), 1},
		{"one stream over two connections' worth", engineConfig(), active(139), 2},
		{"exactly three connections' worth", engineConfig(), active(207), 2},
		{"a little over two connections' worth", engineConfig(), active(70, 69), 1},
		// A connection at 70 asks for another, so three connections at 70 are
		// one connection short of settling.
		{"three connections' worth at the threshold", engineConfig(), active(210), 3},
		{"the same load on two connections", engineConfig(), active(140, 70), 2},
		{"no connections", engineConfig(), nil, 1},
		{
			"draining and idle connections neither carry nor count",
			engineConfig(),
			append(active(100, 100, 100), makeWrapper(StateDraining, 500), makeWrapper(StateIdle, 0)),
			2,
		},
		{
			"fewer than two streams per connection cannot be sized against",
			withCfg(func(c *Config) { c.MaxConcurrentStreams = 1 }),
			active(1000),
			1,
		},
		{
			"a threshold of one stream cannot be sized against either",
			withCfg(func(c *Config) { c.MaxConcurrentStreams = 10; c.ScaleUpThreshold = 0.1 }),
			active(1000),
			1,
		},
		{
			"the scale-down gap does not change the size",
			withCfg(func(c *Config) { c.ScaleDownGap = 0.3 }),
			active(600),
			8,
		},
		{
			"larger streams budget",
			withCfg(func(c *Config) { c.MaxConcurrentStreams = 250; c.ScaleUpThreshold = 0.8 }),
			active(700), // 199 streams per connection: four connections, one of them present
			3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newBarePool(t, tt.cfg, nil, tt.conns...)
			assert.Equal(t, tt.want, p.connsNeeded(tt.cfg))
		})
	}
}

func TestScaler_TryScaleUpDialsInParallelSizedByLoad(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 1)
	conn := p.LoadConns()[0]
	r.gate = make(chan struct{})
	setLoad(conn, 1000) // fifteen connections' worth, more than the parallel cap allows at once

	p.TryScaleUp(conn)

	require.Eventually(t, func() bool { return r.inFlight.Load() == maxParallelDials }, 5*time.Second, time.Millisecond,
		"the dials must run at once, up to the parallel cap")
	assert.EqualValues(t, 1, atomic.LoadInt32(&p.isScaling), "the scale-up slot is held until every dial has finished")
	assert.Len(t, p.LoadConns(), 1, "nothing is published before its dial finishes")
	p.TryScaleUp(conn)
	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load(), "a second trigger during the round starts nothing")

	close(r.gate)
	waitScalingDone(t, p)

	assert.Len(t, p.LoadConns(), 1+maxParallelDials)
	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load())
	assert.EqualValues(t, maxParallelDials, r.maxInFlight.Load())
	assert.EqualValues(t, maxParallelDials, shared.scaleUpTotal.Load(), "each connection opened counts as a scale-up")
	assert.False(t, p.inScaleUpBackoff())
}

func TestScaler_TryScaleUpDialCount(t *testing.T) {
	tests := []struct {
		name     string
		inFlight int32
		maxConns int
		want     int32
	}{
		{"just over the threshold dials one", 70, 50, 1},
		{"a load worth two more connections dials two", 200, 50, 2},
		{"three connections at the threshold are not enough: dials three", 210, 50, 3},
		{"a load worth eight more dials eight", 600, 50, 8},
		{"a load worth many more dials the cap, not all of them", 1000, 50, maxParallelDials},
		{"room under MaxConnections limits it", 600, 4, 3},
		{"one slot of room", 600, 2, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := engineConfig()
			cfg.MaxConnections = tt.maxConns
			r := &dialRecorder{}
			p, _ := newRecordedPool(t, cfg, r, 1)
			conn := p.LoadConns()[0]
			setLoad(conn, tt.inFlight)

			p.TryScaleUp(conn)
			waitScalingDone(t, p)

			assert.Equal(t, tt.want, r.calls.Load()-1)
			assert.LessOrEqual(t, len(p.LoadConns()), tt.maxConns)
		})
	}
}

func TestScaler_TryScaleUpReactivatesBeforeDialing(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 3)
	conns := p.LoadConns()
	for _, c := range conns[1:] {
		require.True(t, c.TransitionState(StateActive, StateDraining))
		require.True(t, c.TransitionState(StateDraining, StateIdle))
		c.setIdleNow()
	}
	setLoad(conns[0], 270) // 270/69: four connections, one of them active
	dialsBefore := r.calls.Load()

	p.TryScaleUp(conns[0])
	waitScalingDone(t, p)

	assert.Equal(t, StateActive, conns[1].GetState())
	assert.Equal(t, StateActive, conns[2].GetState())
	assert.EqualValues(t, 1, r.calls.Load()-dialsBefore, "three more are wanted: two come back, one is dialed")
	assert.Len(t, p.LoadConns(), 4)
	assert.EqualValues(t, 2, shared.idleReactivationTotal.Load())
	assert.EqualValues(t, 1, shared.scaleUpTotal.Load())
}

func TestScaler_TryScaleUpStopsAtReactivationWhenItIsEnough(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 2)
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
	conns[1].setIdleNow()
	setLoad(conns[0], 70)
	dialsBefore := r.calls.Load()

	p.TryScaleUp(conns[0])
	waitScalingDone(t, p)

	assert.Equal(t, StateActive, conns[1].GetState())
	assert.Equal(t, dialsBefore, r.calls.Load(), "the connection that came back is all the load called for")
	assert.EqualValues(t, 1, shared.idleReactivationTotal.Load())
	assert.EqualValues(t, 0, shared.scaleUpTotal.Load())
}

// What the round reports is what it did: a round that only dials says nothing
// of reactivating, and one in which every dial worked logs no failure.
func TestScaler_TryScaleUpLogsOnlyWhatHappened(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 1)
	p.Logger = zap.New(core)
	p.LogPrefix = "grpc"
	conn := p.LoadConns()[0]
	setLoad(conn, 600)

	p.TryScaleUp(conn)
	waitScalingDone(t, p)

	opened := logs.FilterMessage("grpc: scaling up connection pool; opened new connections").All()
	require.Len(t, opened, 1)
	assert.EqualValues(t, maxParallelDials, opened[0].ContextMap()["opened"])
	assert.Zero(t, logs.FilterMessage("grpc: scaling up connection pool; reactivated idle connections").Len(), "nothing was reactivated")
	assert.Zero(t, logs.FilterMessage("grpc: failed to scale up connection pool").Len(), "every dial worked")
	assert.Zero(t, shared.idleReactivationTotal.Load())
}

// A pool at MaxConnections that gets the capacity it needs by bringing a
// connection back has not been held back by the cap: it is not counted or
// logged as blocked.
func TestScaler_TryScaleUpReactivationAtMaxConnectionsIsNotBlocked(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	cfg := engineConfig()
	cfg.MaxConnections = 2
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, cfg, r, 2)
	p.Logger = zap.New(core)
	p.LogPrefix = "grpc"
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
	conns[1].setIdleNow()
	setLoad(conns[0], 70)
	dialsBefore := r.calls.Load()

	p.TryScaleUp(conns[0])
	waitScalingDone(t, p)

	assert.Equal(t, StateActive, conns[1].GetState())
	assert.Equal(t, dialsBefore, r.calls.Load())
	assert.EqualValues(t, 1, shared.idleReactivationTotal.Load())
	assert.Zero(t, shared.scaleUpBlockedTotal.Load(), "the load was carried, so the cap did not hold anything back")
	assert.Zero(t, logs.FilterMessage("grpc: cannot scale up connection pool; at max connections").Len())
	assert.Equal(t, 1, logs.FilterMessage("grpc: scaling up connection pool; reactivated idle connections").Len())
}

func TestScaler_TryScaleUpReactivationNeverExceedsWhatIsNeeded(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 4)
	conns := p.LoadConns()
	for _, c := range conns[1:] {
		require.True(t, c.TransitionState(StateActive, StateDraining))
		require.True(t, c.TransitionState(StateDraining, StateIdle))
		c.setIdleNow()
	}
	setLoad(conns[0], 70) // one more connection is enough

	p.TryScaleUp(conns[0])
	waitScalingDone(t, p)

	assert.Equal(t, 2, stateCount(p.LoadConns(), StateActive), "only one of the three idle connections comes back")
	assert.Equal(t, 2, stateCount(p.LoadConns(), StateIdle))
	assert.EqualValues(t, 1, shared.idleReactivationTotal.Load())
}

func TestScaler_TryScaleUpPartialFailureCountsAsProgress(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	r := &dialRecorder{fail: func(n int32) bool { return n > 1 && n%3 == 0 }} // dials 3, 6 and 9 fail
	p, shared := newRecordedPool(t, engineConfig(), r, 1)
	p.Logger = zap.New(core)
	p.LogPrefix = "grpc"
	conn := p.LoadConns()[0]
	setLoad(conn, 600)

	p.TryScaleUp(conn)
	waitScalingDone(t, p)

	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load())
	assert.Len(t, p.LoadConns(), 1+maxParallelDials-3)
	assert.EqualValues(t, maxParallelDials-3, shared.scaleUpTotal.Load())
	assert.EqualValues(t, 3, shared.dialFailuresTotal.Load())
	assert.False(t, p.inScaleUpBackoff(), "a round in which dials worked does not back off")
	warns := logs.FilterMessage("grpc: failed to scale up connection pool").All()
	require.Len(t, warns, 1, "failures are logged once per round, not once per dial")
	assert.EqualValues(t, 3, warns[0].ContextMap()["failed"])
	assert.EqualValues(t, maxParallelDials, warns[0].ContextMap()["requested"])
}

func TestScaler_TryScaleUpTotalFailureBacksOffOnce(t *testing.T) {
	r := &dialRecorder{fail: func(n int32) bool { return n > 1 }}
	p, shared := newRecordedPool(t, engineConfig(), r, 1)
	conn := p.LoadConns()[0]
	setLoad(conn, 600)

	p.TryScaleUp(conn)
	waitScalingDone(t, p)

	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load())
	assert.Len(t, p.LoadConns(), 1)
	assert.EqualValues(t, maxParallelDials, shared.dialFailuresTotal.Load())
	assert.EqualValues(t, 0, shared.scaleUpTotal.Load())
	assert.EqualValues(t, 1, p.scaleUpFailures.Load(), "eight failed dials are one failed round")
	assert.True(t, p.inScaleUpBackoff())

	// During the backoff nothing is dialed, however much load there is.
	for range 100 {
		p.TryScaleUp(conn)
	}
	time.Sleep(20 * time.Millisecond)
	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load())
}

func TestScaler_TryScaleUpPublishesOnlyReadyConnections(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, engineConfig(), r, 1)
	conn := p.LoadConns()[0]
	setLoad(conn, 200) // two more
	release := make(chan struct{})
	var inReady atomic.Int32
	p.Ready = func(ctx context.Context, _ *fakeConn) error {
		inReady.Add(1)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	p.TryScaleUp(conn)

	require.Eventually(t, func() bool { return inReady.Load() == 2 }, 5*time.Second, time.Millisecond)
	assert.Len(t, p.LoadConns(), 1, "connections that are not ready are not in the pool")
	assert.Same(t, conn, p.PickConn(), "so requests keep going to the connection that is")
	assert.EqualValues(t, 1, atomic.LoadInt32(&p.isScaling))

	close(release)
	waitScalingDone(t, p)
	assert.Len(t, p.LoadConns(), 3)
}

func TestScaler_TryScaleUpReadyFailureIsAFailedDial(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 1)
	conn := p.LoadConns()[0]
	setLoad(conn, 70)
	p.Ready = func(context.Context, *fakeConn) error { return errors.New("handshake failed") }

	p.TryScaleUp(conn)
	waitScalingDone(t, p)

	assert.Len(t, p.LoadConns(), 1)
	dialed := r.dialed()
	require.Len(t, dialed, 2)
	assert.True(t, dialed[1].closed.Load(), "the connection that failed to become ready is closed")
	assert.EqualValues(t, 1, shared.dialFailuresTotal.Load())
	assert.True(t, p.inScaleUpBackoff())
}

func TestScaler_FillToMinConnectionsWaitsForReady(t *testing.T) {
	cfg := engineConfig()
	cfg.MinConnections = 3
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, cfg, r, 1)
	var ready atomic.Int32
	p.Ready = func(context.Context, *fakeConn) error {
		ready.Add(1)
		return nil
	}

	p.ensureMinConnections()

	assert.EqualValues(t, 2, ready.Load(), "each connection the fill dials is waited for")
	assert.Len(t, p.LoadConns(), 3)
	assert.EqualValues(t, 2, shared.scaleUpTotal.Load())
}

func TestScaler_FillGivesUpWhenAConnectionNeverBecomesReady(t *testing.T) {
	cfg := engineConfig()
	cfg.MinConnections = 3
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, cfg, r, 1)
	var ready atomic.Int32
	p.Ready = func(context.Context, *fakeConn) error {
		ready.Add(1)
		return errors.New("not ready")
	}

	p.ensureMinConnections()

	assert.EqualValues(t, 1, ready.Load(), "the fill stops at the first connection that fails, as it does for a failed dial")
	assert.Len(t, p.LoadConns(), 1)
	assert.True(t, p.inScaleUpBackoff())
}

func TestScaler_StopDuringAParallelRoundWaitsForEveryDial(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, engineConfig(), r, 1)
	conn := p.LoadConns()[0]
	r.gate = make(chan struct{}) // the dials after the first block
	setLoad(conn, 600)

	p.TryScaleUp(conn)
	require.Eventually(t, func() bool { return r.inFlight.Load() == maxParallelDials }, 5*time.Second, time.Millisecond)

	p.Stop()

	waitStopped(t, p)
	assert.EqualValues(t, 0, r.inFlight.Load(), "teardown returns only after the dials that were in flight have")
	assert.Empty(t, p.LoadConns())
	assert.EqualValues(t, 0, atomic.LoadInt32(&p.isScaling))
}

func TestScaler_ConnectionsDialedAfterStopAreClosed(t *testing.T) {
	// Dials that finish after the pool has stopped hand over connections the
	// pool cannot use; none may leak.
	gate := make(chan struct{})
	var conns []*fakeConn
	var mu sync.Mutex
	var calls atomic.Int32
	cfg := engineConfig()
	p := NewPool(context.Background(), fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		if calls.Add(1) > 1 {
			<-gate // ignores the context, as a dial that cannot be interrupted would
		}
		c := &fakeConn{}
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		return c, nil
	}, zap.NewNop(), "test-pool", nil)
	attachFakeWatcher(p)
	require.NoError(t, p.Start(1, false))
	conn := p.LoadConns()[0]
	setLoad(conn, 600)

	p.TryScaleUp(conn)
	require.Eventually(t, func() bool { return calls.Load() == 1+maxParallelDials }, 5*time.Second, time.Millisecond)
	p.Stop()
	close(gate)
	p.Wait()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, conns, 1+maxParallelDials)
	for i, c := range conns[1:] {
		assert.True(t, c.closed.Load(), "connection %d dialed after the pool stopped must be closed", i)
	}
	assert.Empty(t, p.LoadConns())
}

// TestScaler_ParallelScaleUpNeverExceedsMaxConnections hammers TryScaleUp from
// many goroutines while dials take time, with room for a few connections
// only. Run with -race.
func TestScaler_ParallelScaleUpNeverExceedsMaxConnections(t *testing.T) {
	cfg := engineConfig()
	cfg.MaxConnections = 6
	var calls atomic.Int32
	p := newPoolWithDial(fixedConfig(cfg), func(context.Context) (*fakeConn, error) {
		time.Sleep(time.Millisecond)
		return &fakeConn{id: int(calls.Add(1))}, nil
	})
	p.Ready = func(context.Context, *fakeConn) error {
		time.Sleep(time.Millisecond)
		return nil
	}
	require.NoError(t, p.Start(1, false))
	defer func() { p.Stop(); p.Wait() }()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				w := p.PickConn()
				if w == nil {
					continue
				}
				w.IncStreamCount()
				// Hold enough streams that the pool always wants more.
				setLoad(w, 600)
				p.TryScaleUp(w)
				w.DecStreamCount()
				assert.LessOrEqual(t, len(p.LoadConns()), cfg.MaxConnections)
			}
		}()
	}
	wg.Wait()
	waitScalingDone(t, p)

	assert.Len(t, p.LoadConns(), cfg.MaxConnections)
}
