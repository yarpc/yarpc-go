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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A connection that is not ready is never brought back: it could not carry the
// requests that bringing it back is for, and a transport that marks a
// connection it is retiring as not ready relies on it staying out.
func TestScaler_ReactivateIdleConnSkipsConnectionsThatAreNotReady(t *testing.T) {
	tests := []struct {
		name  string
		conns []*Wrapper[*fakeConn]
		want  int // index of the connection that comes back, or -1 if none does
	}{
		{"an idle connection that is not ready", []*Wrapper[*fakeConn]{makeNotReady(StateIdle, 0)}, -1},
		{"a draining connection that is not ready", []*Wrapper[*fakeConn]{makeNotReady(StateDraining, 3)}, -1},
		{"every idle and draining connection is not ready", []*Wrapper[*fakeConn]{makeNotReady(StateIdle, 0), makeNotReady(StateDraining, 2), makeWrapper(StateActive, 1)}, -1},
		{"a ready idle connection after one that is not", []*Wrapper[*fakeConn]{makeNotReady(StateIdle, 0), makeWrapper(StateIdle, 0)}, 1},
		{"a ready draining connection after an idle one that is not ready", []*Wrapper[*fakeConn]{makeNotReady(StateIdle, 0), makeWrapper(StateDraining, 2)}, 1},
		{"a ready draining connection after a draining one that is not", []*Wrapper[*fakeConn]{makeNotReady(StateDraining, 2), makeWrapper(StateDraining, 2)}, 1},
		{"a ready idle connection is still preferred to a ready draining one", []*Wrapper[*fakeConn]{makeWrapper(StateDraining, 2), makeWrapper(StateIdle, 0)}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := make([]State, len(tt.conns))
			for i, c := range tt.conns {
				before[i] = c.GetState()
			}
			p := newBarePool(t, baseConfig(), nil, tt.conns...)

			assert.Equal(t, tt.want >= 0, p.ReactivateIdleConn())

			for i, c := range tt.conns {
				if i == tt.want {
					assert.Equal(t, StateActive, c.GetState(), "connection %d should come back", i)
					continue
				}
				assert.Equal(t, before[i], c.GetState(), "connection %d should be left as it was", i)
			}
		})
	}
}

// A connection comes back once it is ready again.
func TestScaler_ReactivateIdleConnTakesBackAConnectionThatIsReadyAgain(t *testing.T) {
	w := makeNotReady(StateIdle, 0)
	p := newBarePool(t, baseConfig(), nil, w)
	require.False(t, p.ReactivateIdleConn())

	w.SetReady(true)

	assert.True(t, p.ReactivateIdleConn())
	assert.Equal(t, StateActive, w.GetState())
}

// With only a connection that is not ready to bring back, a scale-up dials what
// the load calls for instead.
func TestScaler_TryScaleUpDialsInsteadOfReactivatingAConnectionThatIsNotReady(t *testing.T) {
	r := &dialRecorder{}
	p, shared := newRecordedPool(t, engineConfig(), r, 2)
	conns := p.LoadConns()
	require.True(t, conns[1].TransitionState(StateActive, StateDraining))
	conns[1].SetReady(false)
	setLoad(conns[0], 70) // one more connection is worth it
	dialsBefore := r.calls.Load()

	p.TryScaleUp(conns[0])
	waitScalingDone(t, p)

	assert.Equal(t, StateDraining, conns[1].GetState(), "the connection that is not ready stays out of service")
	assert.EqualValues(t, 1, r.calls.Load()-dialsBefore, "the connection the load calls for is dialed")
	assert.Len(t, p.LoadConns(), 3)
	assert.Zero(t, shared.idleReactivationTotal.Load())
	assert.EqualValues(t, 1, shared.scaleUpTotal.Load())
}

// While the pool is backing off from dialing, a scale-up round only starts to
// bring a connection back. A connection that is not ready is not one, so no
// round starts.
func TestScaler_BackoffDoesNotReactivateAConnectionThatIsNotReady(t *testing.T) {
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
	conns[1].SetReady(false)
	dialsBefore := dials.Load()
	p.noteDialFailure()

	for range 100 {
		p.TryScaleUp(conns[0])
	}
	time.Sleep(20 * time.Millisecond)

	assert.Equal(t, dialsBefore, dials.Load(), "a round during a backoff never dials")
	assert.Equal(t, StateDraining, conns[1].GetState(), "the connection that is not ready is not brought back")
	assert.Zero(t, atomic.LoadInt32(&p.isScaling), "no round starts for a connection that cannot be reused")
}
