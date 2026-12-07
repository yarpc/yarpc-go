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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// makeNotReady is makeWrapper for a connection whose transport has reported it
// cannot carry requests.
func makeNotReady(state State, streams int32) *Wrapper[*fakeConn] {
	w := makeWrapper(state, streams)
	w.SetReady(false)
	return w
}

func TestWrapper_Ready(t *testing.T) {
	w := makeWrapper(StateActive, 0)
	assert.True(t, w.IsReady(), "a connection is ready until its transport says otherwise")

	w.SetReady(false)
	assert.False(t, w.IsReady())
	w.SetReady(false)
	assert.False(t, w.IsReady(), "setting the same value again changes nothing")

	w.SetReady(true)
	assert.True(t, w.IsReady())
}

func TestWrapper_ReadyIsIndependentOfLifecycleState(t *testing.T) {
	w := makeWrapper(StateActive, 3)
	w.SetReady(false)

	require.True(t, w.TransitionState(StateActive, StateDraining))
	assert.False(t, w.IsReady(), "draining does not make a connection ready")
	require.True(t, w.TransitionState(StateDraining, StateActive))
	assert.False(t, w.IsReady(), "nor does becoming active again")
	assert.EqualValues(t, 3, w.StreamCount())

	w.SetReady(true)
	require.True(t, w.TransitionState(StateActive, StateDraining))
	assert.True(t, w.IsReady(), "and draining does not make a ready one not ready")
}

func TestWrapper_ReadyConcurrentUse(t *testing.T) {
	w := makeWrapper(StateActive, 0)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 1000 {
				w.SetReady((i+j)%2 == 0)
				_ = w.IsReady()
			}
		}()
	}
	wg.Wait()
	w.SetReady(true)
	assert.True(t, w.IsReady())
}

func TestPool_PickConnPrefersReadyConnections(t *testing.T) {
	type conn struct {
		state   State
		streams int32
		ready   bool
	}
	tests := []struct {
		name  string
		conns []conn
		want  int // index into conns, or -1 for nil
	}{
		{
			name:  "a ready connection is picked over a less loaded one that is not ready",
			conns: []conn{{StateActive, 0, false}, {StateActive, 5, true}},
			want:  1,
		},
		{
			name:  "the least loaded of the ready connections",
			conns: []conn{{StateActive, 7, true}, {StateActive, 0, false}, {StateActive, 3, true}, {StateActive, 9, true}},
			want:  2,
		},
		{
			name:  "a ready connection with the same load wins over one that is not ready",
			conns: []conn{{StateActive, 2, false}, {StateActive, 2, true}},
			want:  1,
		},
		{
			name:  "the first of equally loaded ready connections",
			conns: []conn{{StateActive, 2, true}, {StateActive, 2, true}},
			want:  0,
		},
		{
			name:  "with none ready, the least loaded",
			conns: []conn{{StateActive, 4, false}, {StateActive, 1, false}, {StateActive, 9, false}},
			want:  1,
		},
		{
			name:  "with none ready, the first of equally loaded",
			conns: []conn{{StateActive, 3, false}, {StateActive, 3, false}},
			want:  0,
		},
		{
			name:  "a connection that is not active is never picked, ready or not",
			conns: []conn{{StateDraining, 0, true}, {StateIdle, 0, true}, {StateActive, 6, false}},
			want:  2,
		},
		{
			name:  "a ready connection that is not active does not count as ready",
			conns: []conn{{StateDraining, 0, true}, {StateActive, 9, false}, {StateActive, 4, false}},
			want:  2,
		},
		{
			name:  "nothing active",
			conns: []conn{{StateDraining, 0, true}, {StateIdle, 0, false}},
			want:  -1,
		},
		{
			name:  "an empty pool",
			conns: nil,
			want:  -1,
		},
		{
			name:  "one connection that is not ready is still picked",
			conns: []conn{{StateActive, 12, false}},
			want:  0,
		},
		{
			name:  "ready connections that are busier than the others are still preferred",
			conns: []conn{{StateActive, 0, false}, {StateActive, 0, false}, {StateActive, 99, true}},
			want:  2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ws []*Wrapper[*fakeConn]
			for _, c := range tt.conns {
				w := makeWrapper(c.state, c.streams)
				w.SetReady(c.ready)
				ws = append(ws, w)
			}
			p := newBarePool(t, baseConfig(), nil, ws...)

			got := p.PickConn()

			if tt.want < 0 {
				assert.Nil(t, got)
				return
			}
			assert.Same(t, ws[tt.want], got)
		})
	}
}

func TestPool_PickConnWithOneConnection(t *testing.T) {
	tests := []struct {
		name string
		conn *Wrapper[*fakeConn]
		want bool // whether the connection is picked
	}{
		{"an active connection", makeWrapper(StateActive, 5), true},
		{"an active connection that is not ready, there being no other", makeNotReady(StateActive, 0), true},
		{"a draining connection", makeWrapper(StateDraining, 0), false},
		{"an idle connection", makeWrapper(StateIdle, 0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newBarePool(t, engineConfig(), nil, tt.conn)
			if tt.want {
				assert.Same(t, tt.conn, p.PickConn())
			} else {
				assert.Nil(t, p.PickConn())
			}
		})
	}
}

func TestPool_PickConnFollowsReadiness(t *testing.T) {
	a, b, c := makeWrapper(StateActive, 1), makeWrapper(StateActive, 5), makeWrapper(StateActive, 9)
	p := newBarePool(t, baseConfig(), nil, a, b, c)
	assert.Same(t, a, p.PickConn())

	a.SetReady(false)
	assert.Same(t, b, p.PickConn(), "the connection that stopped being ready is passed over")

	b.SetReady(false)
	assert.Same(t, c, p.PickConn())

	c.SetReady(false)
	assert.Same(t, a, p.PickConn(), "with none ready, the least loaded of all")

	b.SetReady(true)
	assert.Same(t, b, p.PickConn(), "a connection that is ready again is picked again")
}

// Picking while connections come and go and change readiness must always find
// a connection, ready or not, so long as one is active. Run with -race.
func TestPool_PickConnConcurrentWithReadinessChanges(t *testing.T) {
	ws := []*Wrapper[*fakeConn]{
		makeWrapper(StateActive, 0), makeWrapper(StateActive, 0), makeWrapper(StateActive, 0),
	}
	p := newBarePool(t, baseConfig(), nil, ws...)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i, w := range ws {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				w.SetReady((i+j)%3 == 0)
				w.IncStreamCount()
				w.DecStreamCount()
			}
		}()
	}
	for range 20000 {
		assert.NotNil(t, p.PickConn())
	}
	close(stop)
	wg.Wait()
}

func TestConnsNeeded_CountsConnectionsThatAreNotReadyAsCapacity(t *testing.T) {
	// perConn is 69 for the default engine config.
	tests := []struct {
		name  string
		conns []*Wrapper[*fakeConn]
		want  int
	}{
		{
			name:  "connections that are not ready are capacity on their way",
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 200), makeNotReady(StateActive, 0), makeNotReady(StateActive, 0)},
			want:  0, // 200 streams need 3 connections, and the pool has 3
		},
		{
			name:  "the same load with all three ready needs none either",
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 200), makeWrapper(StateActive, 0), makeWrapper(StateActive, 0)},
			want:  0,
		},
		{
			name:  "one connection short of what the load calls for",
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 200), makeNotReady(StateActive, 0)},
			want:  1,
		},
		{
			name:  "requests waiting on a connection that is not ready are load",
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 30), makeNotReady(StateActive, 200)},
			want:  2, // 230 streams need 4 connections, and the pool has 2
		},
		{
			name:  "a lone connection that is not ready, with requests waiting",
			conns: []*Wrapper[*fakeConn]{makeNotReady(StateActive, 130)},
			want:  1,
		},
		{
			name:  "nothing in flight needs nothing, however many connections are not ready",
			conns: []*Wrapper[*fakeConn]{makeNotReady(StateActive, 0)},
			want:  -1,
		},
		{
			name:  "draining connections are neither load nor capacity, ready or not",
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 100), makeWrapper(StateDraining, 500), makeNotReady(StateDraining, 500)},
			want:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := engineConfig()
			p := newBarePool(t, cfg, nil, tt.conns...)
			assert.Equal(t, tt.want, p.connsNeeded(cfg))
		})
	}
}

func TestScaler_MaybeScaleDownGivesUpConnectionsThatAreNotReadyFirst(t *testing.T) {
	// The scale-down threshold is 100 x (0.7 - 0.1) = 60 streams a connection,
	// and a connection that has just been asked for another carries up to 69.
	scaleDownCfg := func(mutate func(*Config)) Config {
		cfg := engineConfig()
		cfg.MaxConcurrentStreams = 100
		cfg.MaxConnections = 10
		if mutate != nil {
			mutate(&cfg)
		}
		return cfg
	}
	tests := []struct {
		name  string
		cfg   Config
		conns []*Wrapper[*fakeConn]
		// want is the state each connection ends in.
		want []State
	}{
		{
			name:  "a connection that is not ready goes while the ready one can carry the load",
			cfg:   scaleDownCfg(nil),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 10), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateDraining},
		},
		{
			name:  "it goes before a ready one, however loaded",
			cfg:   scaleDownCfg(nil),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 10), makeWrapper(StateActive, 20), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateActive, StateDraining},
		},
		{
			name:  "one at a time, the first of those that are not ready",
			cfg:   scaleDownCfg(nil),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 10), makeNotReady(StateActive, 0), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateDraining, StateActive},
		},
		{
			name: "not while the ready ones could not carry the load without it",
			cfg:  scaleDownCfg(nil),
			// 100 streams need two connections, and one is ready.
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 100), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateActive},
		},
		{
			name: "and a ready connection is not given up in its place",
			cfg:  scaleDownCfg(nil),
			// 140 streams need three connections, and two are ready.
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 70), makeWrapper(StateActive, 70), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateActive, StateActive},
		},
		{
			name:  "all ready: the most loaded is drained, as ever",
			cfg:   scaleDownCfg(nil),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 10), makeWrapper(StateActive, 20)},
			want:  []State{StateActive, StateDraining},
		},
		{
			name:  "all ready and busy: nothing is drained",
			cfg:   scaleDownCfg(nil),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 50), makeWrapper(StateActive, 50)},
			want:  []State{StateActive, StateActive},
		},
		{
			name:  "with none ready the connections are treated as they always were",
			cfg:   scaleDownCfg(nil),
			conns: []*Wrapper[*fakeConn]{makeNotReady(StateActive, 10), makeNotReady(StateActive, 20)},
			want:  []State{StateActive, StateDraining},
		},
		{
			name:  "with scaling off it goes before the extras that are ready",
			cfg:   scaleDownCfg(func(c *Config) { c.DynamicScalingEnabled = false }),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 5), makeWrapper(StateActive, 1), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateActive, StateDraining},
		},
		{
			name:  "the floor is respected: no connection goes at the floor",
			cfg:   scaleDownCfg(func(c *Config) { c.MinConnections = 3 }),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 0), makeWrapper(StateActive, 0), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateActive, StateActive},
		},
		{
			name:  "and one above the floor goes",
			cfg:   scaleDownCfg(func(c *Config) { c.MinConnections = 2 }),
			conns: []*Wrapper[*fakeConn]{makeWrapper(StateActive, 0), makeWrapper(StateActive, 0), makeNotReady(StateActive, 0)},
			want:  []State{StateActive, StateActive, StateDraining},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newBarePool(t, tt.cfg, nil, tt.conns...)

			p.MaybeScaleDown()

			var got []State
			for _, c := range tt.conns {
				got = append(got, c.GetState())
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// A connection that is not ready and has no request waiting on it is closed
// and leaves the pool at once. It would never be reactivated, so waiting for
// the idle timeout would only hold one of the MaxConnections slots.
func TestScaler_MaybeScaleDownClosesAnUnusedConnectionThatIsNotReadyAtOnce(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 2)
	conns := p.LoadConns()
	conns[1].SetReady(false)
	setLoad(conns[0], 10)

	p.MaybeScaleDown()

	require.Eventually(t, func() bool { return len(p.LoadConns()) == 1 }, 5*time.Second, time.Millisecond)
	assert.Same(t, conns[0], p.LoadConns()[0])
	assert.Equal(t, StateActive, conns[0].GetState())
	assert.True(t, r.dialed()[1].closed.Load(), "the connection that is not ready is closed")
	assert.EqualValues(t, 1, shared.scaleDownTotal.Load())
}

// A request that is still waiting on the connection is not cut off. The
// connection is only taken out of rotation, and is left to finish.
func TestScaler_MaybeScaleDownLeavesRequestsOnAConnectionThatIsNotReady(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 2)
	conns := p.LoadConns()
	conns[1].SetReady(false)
	setLoad(conns[0], 10)
	setLoad(conns[1], 5)

	p.MaybeScaleDown()

	assert.Equal(t, StateDraining, conns[1].GetState())
	assert.NoError(t, conns[1].Context().Err(), "it is not cancelled while a request is waiting on it")
	assert.Len(t, p.LoadConns(), 2)
	assert.Same(t, conns[0], p.PickConn(), "but nothing new is sent to it")
	assert.EqualValues(t, 1, shared.scaleDownTotal.Load())
}

// A connection that was given up while it was not ready must not be brought
// back by the next scale-up, which would send requests to it again.
func TestScaler_ReactivationSkipsConnectionsThatAreNotReady(t *testing.T) {
	for _, tt := range []struct {
		name  string
		state State
	}{{"idle", StateIdle}, {"draining", StateDraining}} {
		state := tt.state
		t.Run(tt.name, func(t *testing.T) {
			r := &dialRecorder{}
			p, _ := newRecordedPool(t, engineConfig(), r, 2)
			conns := p.LoadConns()
			require.True(t, conns[1].TransitionState(StateActive, StateDraining))
			if state == StateIdle {
				require.True(t, conns[1].TransitionState(StateDraining, StateIdle))
				conns[1].setIdleNow()
			}
			conns[1].SetReady(false)

			assert.False(t, p.hasReactivatableConn())
			assert.False(t, p.ReactivateIdleConn())
			assert.Equal(t, state, conns[1].GetState())

			conns[1].SetReady(true)
			assert.True(t, p.hasReactivatableConn(), "ready again, it can come back")
			assert.True(t, p.ReactivateIdleConn())
			assert.Equal(t, StateActive, conns[1].GetState())
		})
	}
}

// The overload of the connections that carry the requests calls for another
// connection, but not while the pool already has one on its way.
func TestScaler_TryScaleUpCountsAConnectionThatIsNotReadyAsCapacity(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, engineConfig(), r, 2)
	conns := p.LoadConns()
	conns[1].SetReady(false)
	setLoad(conns[0], 70) // two connections' worth, and the pool has two
	dialsBefore := r.calls.Load()

	picked := p.PickConn()
	require.Same(t, conns[0], picked, "the ready connection is the one requests go to")
	p.TryScaleUp(picked)
	waitScalingDone(t, p)

	assert.Equal(t, dialsBefore, r.calls.Load(), "the connection that is coming up is the capacity the load calls for")
	assert.Len(t, p.LoadConns(), 2)
}

func TestScaler_TryScaleUpDialsForWhatTheConnectionsOnTheirWayDoNotCover(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 3)
	conns := p.LoadConns()
	conns[1].SetReady(false)
	conns[2].SetReady(false)
	setLoad(conns[0], 270) // four connections' worth, and the pool has three
	dialsBefore := r.calls.Load()

	p.TryScaleUp(p.PickConn())
	waitScalingDone(t, p)

	assert.EqualValues(t, 1, r.calls.Load()-dialsBefore)
	assert.EqualValues(t, 1, shared.scaleUpTotal.Load())
	assert.Len(t, p.LoadConns(), 4)
}

// Connections dialed for a load are not ready for a while. Triggers that come
// while they connect must not dial the same connections again.
func TestScaler_TryScaleUpDoesNotDialAgainWhileTheConnectionsItDialedConnect(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, engineConfig(), r, 1)
	p.ReadyNow = func(*fakeConn) bool { return false }
	conn := p.LoadConns()[0]
	setLoad(conn, 600) // nine connections' worth

	p.TryScaleUp(conn)
	waitScalingDone(t, p)
	require.EqualValues(t, 1+maxParallelDials, r.calls.Load())
	require.Len(t, p.LoadConns(), 1+maxParallelDials)

	for range 50 {
		p.TryScaleUp(p.PickConn())
		waitScalingDone(t, p)
	}

	assert.EqualValues(t, 1+maxParallelDials, r.calls.Load(), "the pool has all the connections the load calls for")
	assert.Len(t, p.LoadConns(), 1+maxParallelDials)
}

// A connection that is not ready is routed to only when no other can take the
// request, which is how a pool starts when its first connection is not up yet.
func TestPool_PickConnFallsBackToAConnectionThatIsNotReady(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, engineConfig(), r, 0)
	p.ReadyNow = func(*fakeConn) bool { return false }

	w, err := p.AddConn()
	require.NoError(t, err)
	require.False(t, w.IsReady())

	assert.Same(t, w, p.PickConn(), "a pool whose only connection is still connecting still takes requests")
}

// With every connection not ready, which is what the pool sees while its
// destination is unreachable, nothing about picking or scaling changes from
// before connections could be not ready.
func TestPool_NothingReadyBehavesAsBefore(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, engineConfig(), r, 3)
	conns := p.LoadConns()
	for _, c := range conns {
		c.SetReady(false)
	}
	setLoad(conns[0], 5)
	setLoad(conns[1], 2)
	setLoad(conns[2], 9)

	assert.Same(t, conns[1], p.PickConn(), "the least loaded, as ever")

	dialsBefore := r.calls.Load()
	p.TryScaleUp(p.PickConn())
	waitScalingDone(t, p)
	assert.Equal(t, dialsBefore, r.calls.Load(), "no load worth scaling for, so no dial")
}

func TestPool_ReadyNowSetsInitialReadiness(t *testing.T) {
	hooks := []struct {
		name string
		hook func(*fakeConn) bool
		want bool
	}{
		{"without a hook a connection is ready", nil, true},
		{"the hook says ready", func(*fakeConn) bool { return true }, true},
		{"the hook says not ready", func(*fakeConn) bool { return false }, false},
	}
	for _, h := range hooks {
		t.Run(h.name, func(t *testing.T) {
			p, _ := newRecordedPool(t, baseConfig(), &dialRecorder{}, 0)
			p.ReadyNow = h.hook

			w, err := p.AddConn()

			require.NoError(t, err)
			assert.Equal(t, h.want, w.IsReady())
			assert.Same(t, w, p.LoadConns()[0])
		})
	}
}

func TestPool_ReadyNowIsAskedAboutTheConnectionDialed(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, baseConfig(), r, 0)
	var asked []*fakeConn
	p.ReadyNow = func(c *fakeConn) bool {
		asked = append(asked, c)
		return true
	}

	for range 2 {
		_, err := p.AddConn()
		require.NoError(t, err)
	}

	require.Len(t, asked, 2)
	assert.Equal(t, r.dialed(), asked, "once for each connection, the one just dialed")
}

func TestPool_ReadyNowIsNotAskedAboutAConnectionThatDoesNotJoin(t *testing.T) {
	r := &dialRecorder{}
	p, _ := newRecordedPool(t, baseConfig(), r, 0)
	var asked atomic.Int32
	p.ReadyNow = func(*fakeConn) bool { asked.Add(1); return true }
	p.Stop()

	_, err := p.AddConn()

	require.Error(t, err)
	assert.Zero(t, asked.Load())
	require.Len(t, r.dialed(), 1)
	assert.True(t, r.dialed()[0].closed.Load())
}

// The readiness of a connection is recorded before the connection can be seen
// in the pool, so nothing can pick it in the moment between. Run with -race.
func TestPool_ReadinessIsRecordedBeforeAConnectionIsVisible(t *testing.T) {
	p, _ := newRecordedPool(t, baseConfig(), &dialRecorder{}, 0)
	p.ReadyNow = func(*fakeConn) bool { return false }

	stop := make(chan struct{})
	var sawReady atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, w := range p.LoadConns() {
				if w.IsReady() {
					sawReady.Add(1)
				}
			}
		}
	}()
	for range 300 {
		_, err := p.AddConn()
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()

	assert.Len(t, p.LoadConns(), 300)
	assert.Zero(t, sawReady.Load(), "a connection that is not ready was seen as ready")
}
