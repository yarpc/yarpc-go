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

	"github.com/stretchr/testify/assert"
)

func TestWrapper_TryStartProbe(t *testing.T) {
	w := makeWrapper(StateActive, 0)

	assert.True(t, w.TryStartProbe(), "the first probe may start")
	assert.False(t, w.TryStartProbe(), "and nobody else may until it ends")
	assert.False(t, w.TryStartProbe())

	w.EndProbe()

	assert.True(t, w.TryStartProbe(), "once it has ended, the next one may")
}

func TestWrapper_EndProbeWithoutOneInProgress(t *testing.T) {
	w := makeWrapper(StateActive, 0)

	w.EndProbe()

	assert.True(t, w.TryStartProbe())
	assert.False(t, w.TryStartProbe())
}

func TestWrapper_ProbeIsIndependentOfStateAndReadiness(t *testing.T) {
	for _, w := range []*Wrapper[*fakeConn]{
		makeWrapper(StateDraining, 3),
		makeWrapper(StateIdle, 0),
		makeNotReady(StateActive, 0),
	} {
		assert.True(t, w.TryStartProbe())
		w.EndProbe()
	}
}

// Of any number of callers at once, exactly one may probe.
func TestWrapper_TryStartProbeAdmitsOneConcurrentCaller(t *testing.T) {
	w := makeWrapper(StateActive, 0)
	var admitted atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if w.TryStartProbe() {
				admitted.Add(1)
			}
		}()
	}

	close(start)
	wg.Wait()

	assert.EqualValues(t, 1, admitted.Load())
}

func TestPool_IncProbeClosedCountsTheConnection(t *testing.T) {
	shared, reporter := newTestReporter()
	p := newBarePool(t, baseConfig(), reporter)

	p.IncProbeClosed()
	p.IncProbeClosed()

	assert.EqualValues(t, 2, shared.probeClosedConnectionsTotal.Load())
}

// A pool without metrics tolerates the report.
func TestPool_IncProbeClosedWithoutMetrics(t *testing.T) {
	p := newBarePool(t, baseConfig(), nil)

	assert.NotPanics(t, p.IncProbeClosed)
}
