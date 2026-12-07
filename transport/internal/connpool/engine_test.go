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
		{"two connections already carry a total of 130", engineConfig(), active(65, 65), 0},
		{"a load that fits in fewer connections needs none, and by how many fewer", engineConfig(), active(90, 90, 0, 0, 0), -2},
		{"exactly one connection's worth", engineConfig(), active(69), 0},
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
		{"no connections and no load", engineConfig(), nil, 0},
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

	// During the backoff nothing is dialed, however much load there is. A round
	// started by mistake holds the scale-up slot until it has dialed.
	for range 100 {
		p.TryScaleUp(conn)
	}
	waitScalingDone(t, p)
	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load())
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

// Stopping the pool cuts the dials of a round short. The destination did not
// refuse them, so the round is not a failed one: it starts no backoff, bumps no
// counter and logs no warning.
func TestScaler_StopDuringARoundIsNotAFailedRound(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 1)
	p.Logger = zap.New(core)
	p.LogPrefix = "grpc"
	conn := p.LoadConns()[0]
	r.gate = make(chan struct{}) // the dials after the first block until the pool stops
	setLoad(conn, 600)

	p.TryScaleUp(conn)
	require.Eventually(t, func() bool { return r.inFlight.Load() == maxParallelDials }, 5*time.Second, time.Millisecond)

	p.Stop()

	waitStopped(t, p)
	assert.False(t, p.inScaleUpBackoff())
	assert.EqualValues(t, 0, p.scaleUpFailures.Load())
	assert.EqualValues(t, 0, shared.scaleUpBackoffsTotal.Load(), "a shutdown is not a failed round of dials")
	assert.Empty(t, logs.FilterMessage("grpc: failed to scale up connection pool").All())
}

// The same holds for the dial that fills the pool up to MinConnections.
func TestScaler_StopDuringMinFillIsNotAFailedDial(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	r := &dialRecorder{gate: make(chan struct{})} // every dial blocks until the pool stops
	p, shared := newRecordedPool(t, engineConfig(), r, 0)
	p.Logger = zap.New(core)
	p.LogPrefix = "grpc"

	p.TryScaleUp(nil) // below MinConnections, so a round dials to fill the pool
	require.Eventually(t, func() bool { return r.inFlight.Load() == 1 }, 5*time.Second, time.Millisecond)

	p.Stop()

	waitStopped(t, p)
	assert.False(t, p.inScaleUpBackoff())
	assert.EqualValues(t, 0, p.scaleUpFailures.Load())
	assert.EqualValues(t, 0, shared.scaleUpBackoffsTotal.Load(), "a shutdown is not a failed dial")
	assert.Empty(t, logs.FilterMessage("grpc: failed to fill connection pool to minConnections").All())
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
