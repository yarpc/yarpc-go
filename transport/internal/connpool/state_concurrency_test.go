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
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A scale-down and a watcher's retirement that each need the other connection
// to stay must not both go ahead, or the pool is left with nothing to serve.
func TestPool_ConcurrentDrainAndRetireDoNotBothTakeTheLastReadyConnections(t *testing.T) {
	for round := 0; round < 3000; round++ {
		p, _ := newTestPool(t, baseConfig())
		require.NoError(t, p.Start(2, false))
		conns := p.LoadConns()
		a, b := conns[0], conns[1]

		var drained, retired bool
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			drained = p.tryDrain(a, 1)
		}()
		go func() {
			defer wg.Done()
			<-start
			retired = p.RetireIf(b, errors.New("left Ready"), func() bool {
				ok := b.IsActive() && p.activeConnCount() > 1 && a.IsActive() && a.IsReady()
				runtime.Gosched() // let the other decision run between this check and the transition
				return ok
			})
		}()
		close(start)
		wg.Wait()
		p.Stop()
		p.Wait()

		require.Falsef(t, drained && retired, "round %d: both took a connection out of service, leaving none ready", round)
	}
}

// A retiring connection must not be cancelled under a stream that was claimed
// after the one that finished. DecStreamCount lowers the count to zero and only
// then reads the state, and between the two a new request can claim the
// connection and a watcher retire it: the zero it saw is stale, and cancelling
// would close the connection under the new request. This takes the steps one
// at a time, so it holds on any number of CPUs; the test below lets them race.
func TestWrapper_CancelIfRetiringAndDrainedLeavesAClaimedStreamAlone(t *testing.T) {
	w := newWrapper(context.Background(), &fakeConn{})
	require.True(t, w.TryIncStreamCount(), "the stream that finishes")
	require.EqualValues(t, 0, atomic.AddInt32(&w.streamCount, -1), "its DecStreamCount lowers the count to zero")
	require.True(t, w.TryIncStreamCount(), "a new request claims the connection")
	require.True(t, w.Retire(), "the watcher retires it")
	require.NoError(t, w.Context().Err(), "a claimed stream is on it, so it is not cancelled")

	w.cancelIfRetiringAndDrained() // what the first DecStreamCount does next, having seen zero

	require.NoError(t, w.Context().Err(), "cancelled under a claimed stream")
	w.DecStreamCount() // the claimed stream is the last, and ends it
	require.Error(t, w.Context().Err())
}

// The same race, run for real. Three goroutines, one for each step, are
// released together for every round.
//
// The steps meet only when they run at once, which takes three CPUs; with
// fewer the test has nothing to catch, so it is bounded in time, and in rounds,
// not to wait on them for long.
func TestWrapper_DecStreamCountDoesNotCancelARetiringConnectionUnderAClaimedStream(t *testing.T) {
	const (
		rounds = 20000
		budget = 3 * time.Second
	)
	_, reporter := newTestReporter()

	// The in-flight gauge is shared by all the connections of a transport, so
	// on a busy one DecStreamCount waits on it between lowering the count and
	// reading the state.
	stopLoad := make(chan struct{})
	var load sync.WaitGroup
	load.Add(1)
	go func() {
		defer load.Done()
		for i := 0; ; i++ {
			select {
			case <-stopLoad:
				return
			default:
				reporter.streamStarted()
				reporter.streamFinished()
				if i%256 == 255 {
					runtime.Gosched()
				}
			}
		}
	}()
	defer func() { close(stopLoad); load.Wait() }()

	type round struct {
		w       *Wrapper[*fakeConn]
		claimed atomic.Bool
	}
	var current atomic.Pointer[round]
	var released, finished atomic.Int64
	var quit atomic.Bool
	waitForRound := func(last int64) bool {
		for spins := 0; released.Load() == last; spins++ {
			if quit.Load() {
				return false
			}
			if spins%64 == 63 {
				runtime.Gosched()
			}
		}
		return true
	}
	// spinUntil gives the other goroutines of a round a chance to get to the
	// point the step depends on.
	spinUntil := func(cond func() bool) {
		for i := 0; i < 20000 && !cond(); i++ {
		}
	}
	var steps sync.WaitGroup
	step := func(do func(r *round)) {
		defer steps.Done()
		for last := int64(0); waitForRound(last); {
			last = released.Load()
			do(current.Load())
			finished.Add(1)
		}
	}
	steps.Add(3)
	go step(func(r *round) { r.w.DecStreamCount() }) // the stream that finishes
	go step(func(r *round) {                         // a new request
		spinUntil(func() bool { return r.w.StreamCount() == 0 })
		r.claimed.Store(r.w.TryIncStreamCount())
	})
	go step(func(r *round) { // the watcher retiring the connection
		spinUntil(func() bool { return r.w.StreamCount() == 0 })
		spinUntil(func() bool { return r.w.StreamCount() >= 1 })
		r.w.Retire()
	})
	defer func() { quit.Store(true); steps.Wait() }()

	deadline := time.Now().Add(budget)
	for i := 0; i < rounds && time.Now().Before(deadline); i++ {
		r := &round{w: newWrapper(context.Background(), &fakeConn{})}
		r.w.metrics = reporter
		require.True(t, r.w.TryIncStreamCount(), "the stream that finishes is claimed on an active connection")
		finished.Store(0)
		current.Store(r)
		released.Add(1)
		for finished.Load() != 3 {
			runtime.Gosched()
		}
		if r.claimed.Load() {
			require.NoErrorf(t, r.w.Context().Err(),
				"round %d: the connection was cancelled while a claimed stream was on it (state %d, %d streams)",
				i, r.w.GetState(), r.w.StreamCount())
		}
	}
}
