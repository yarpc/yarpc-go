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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withDialBackoff sets the backoff schedule for the length of a test, so that
// tests of a pool that backs off do not wait for the real one.
func withDialBackoff(t *testing.T, base, max time.Duration) {
	t.Helper()
	oldBase, oldMax := dialBackoffBase, dialBackoffMax
	dialBackoffBase, dialBackoffMax = base, max
	t.Cleanup(func() { dialBackoffBase, dialBackoffMax = oldBase, oldMax })
}

// withMinStableConnAge sets how long after it was dialed a connection that was
// ready must be retired, if it has carried no call, for its retirement not to
// count as a young death, for the length of a test. Zero makes every
// retirement count as a stable one: a test that retires connections as fast as
// it can, to race something else against them, is not about a peer that drops
// connections.
func withMinStableConnAge(t *testing.T, d time.Duration) {
	t.Helper()
	old := minStableConnAge
	minStableConnAge = d
	t.Cleanup(func() { minStableConnAge = old })
}

func TestBackoffDelay(t *testing.T) {
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{failures: 1, want: 200 * time.Millisecond},
		{failures: 2, want: 400 * time.Millisecond},
		{failures: 3, want: 800 * time.Millisecond},
		{failures: 4, want: 1600 * time.Millisecond},
		{failures: 8, want: 25600 * time.Millisecond},
		{failures: 9, want: 30 * time.Second},
		{failures: 20, want: 30 * time.Second},
		{failures: 31, want: 30 * time.Second},
		{failures: 32, want: 30 * time.Second},
		{failures: 1 << 20, want: 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("failures=%d", tt.failures), func(t *testing.T) {
			// Every delay is the schedule's value spread by up to 20% either way.
			for range 50 {
				got := backoffDelay(tt.failures)
				assert.GreaterOrEqual(t, got, time.Duration(float64(tt.want)*0.8))
				assert.LessOrEqual(t, got, time.Duration(float64(tt.want)*1.2))
			}
		})
	}
}

func TestBackoffDelaySpreadsRetries(t *testing.T) {
	seen := make(map[time.Duration]struct{})
	for range 100 {
		seen[backoffDelay(3)] = struct{}{}
	}
	assert.Greater(t, len(seen), 10, "clients of a destination that comes back must not all return at once")
}

func TestBackoffDelayFollowsTheConfiguredSchedule(t *testing.T) {
	withDialBackoff(t, 10*time.Millisecond, 50*time.Millisecond)

	assert.LessOrEqual(t, backoffDelay(1), 12*time.Millisecond)
	assert.LessOrEqual(t, backoffDelay(2), 24*time.Millisecond)
	assert.LessOrEqual(t, backoffDelay(10), 60*time.Millisecond)
	assert.GreaterOrEqual(t, backoffDelay(10), 40*time.Millisecond)
}

func TestDialBackoff(t *testing.T) {
	t.Run("a new backoff allows dialing", func(t *testing.T) {
		var b dialBackoff
		d, err := b.remaining(time.Now())
		assert.Zero(t, d)
		assert.NoError(t, err)
	})

	t.Run("a failure suspends dialing, with the error that did it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		boom := errors.New("boom")

		b.fail(now, boom)

		d, err := b.remaining(now)
		assert.Greater(t, d, time.Duration(0))
		assert.Equal(t, boom, err)
	})

	t.Run("dialing is allowed again once the delay has passed", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("boom"))

		d, err := b.remaining(now.Add(time.Minute))

		assert.Zero(t, d)
		assert.NoError(t, err)
	})

	t.Run("failures that arrive together do not lengthen it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("first"))
		first, _ := b.remaining(now)

		for range 10 {
			b.fail(now, errors.New("same batch"))
		}

		after, err := b.remaining(now)
		assert.Equal(t, first, after, "the dials of one batch fail together, and are one failure")
		assert.EqualError(t, err, "same batch", "the latest error is the one reported")
		assert.Equal(t, 1, b.failures)
	})

	t.Run("a failure after the delay has passed doubles the next", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("one"))
		later := now.Add(time.Minute)

		b.fail(later, errors.New("two"))

		assert.Equal(t, 2, b.failures)
		d, _ := b.remaining(later)
		assert.GreaterOrEqual(t, d, time.Duration(float64(400*time.Millisecond)*0.8))
		assert.LessOrEqual(t, d, time.Duration(float64(400*time.Millisecond)*1.2))
	})

	t.Run("a success ends it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("one"))
		b.fail(now.Add(time.Minute), errors.New("two"))

		b.succeed()

		d, err := b.remaining(now)
		assert.Zero(t, d)
		assert.NoError(t, err)
		b.fail(now, errors.New("again"))
		assert.Equal(t, 1, b.failures, "the schedule starts over")
	})
}

func TestDialBackoffYoungDeaths(t *testing.T) {
	within := func(t *testing.T, got, schedule time.Duration) {
		t.Helper()
		assert.GreaterOrEqual(t, got, time.Duration(float64(schedule)*0.8))
		assert.LessOrEqual(t, got, time.Duration(float64(schedule)*1.2))
	}

	t.Run("the first death of a run is replaced at once", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()

		b.youngDeath(now, errors.New("gone"))

		d, err := b.remaining(now)
		assert.Zero(t, d)
		assert.NoError(t, err)
	})

	t.Run("the second starts a backoff, with the reason it was retired", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.youngDeath(now, errors.New("first"))

		b.youngDeath(now.Add(time.Second), errors.New("second"))

		d, err := b.remaining(now.Add(time.Second))
		within(t, d, 200*time.Millisecond)
		assert.EqualError(t, err, "second")
		d, _ = b.remaining(now.Add(2 * time.Second))
		assert.Zero(t, d, "and dialing is allowed again when it ends")
	})

	t.Run("each later death lengthens it, as failed dials do, up to the longest", func(t *testing.T) {
		var b dialBackoff
		at := time.Now()
		for _, schedule := range []time.Duration{0, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond} {
			b.youngDeath(at, errors.New("gone"))
			d, _ := b.remaining(at)
			if schedule == 0 {
				assert.Zero(t, d)
			} else {
				within(t, d, schedule)
			}
			at = at.Add(10 * time.Second)
		}
		for range 20 {
			b.youngDeath(at, errors.New("gone"))
			at = at.Add(10 * time.Second)
		}
		d, _ := b.remaining(at.Add(-10 * time.Second))
		within(t, d, dialBackoffMax)
	})

	t.Run("a connection that settled ends the run and its backoff", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.youngDeath(now, errors.New("one"))
		b.youngDeath(now.Add(time.Second), errors.New("two"))

		b.settled()

		d, err := b.remaining(now.Add(time.Second))
		assert.Zero(t, d)
		assert.NoError(t, err)
		b.youngDeath(now.Add(2*time.Second), errors.New("again"))
		d, _ = b.remaining(now.Add(2 * time.Second))
		assert.Zero(t, d, "the next death is the first of a new run")
	})

	t.Run("a death long after the last starts a new run", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.youngDeath(now, errors.New("one"))
		b.youngDeath(now.Add(time.Second), errors.New("two"))
		later := now.Add(time.Second + youngRunWindow() + time.Millisecond)

		b.youngDeath(later, errors.New("three"))

		d, _ := b.remaining(later)
		assert.Zero(t, d, "the earlier run is over")
	})

	t.Run("a death soon after the last stays in the run", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.youngDeath(now, errors.New("one"))
		b.youngDeath(now.Add(time.Second), errors.New("two"))
		later := now.Add(time.Second + youngRunWindow() - time.Millisecond)

		b.youngDeath(later, errors.New("three"))

		d, _ := b.remaining(later)
		within(t, d, 400*time.Millisecond)
	})

	t.Run("a connection that became ready does not end it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.youngDeath(now, errors.New("one"))
		b.youngDeath(now, errors.New("two"))

		b.succeed()

		d, _ := b.remaining(now)
		assert.Greater(t, d, time.Duration(0), "each connection of the run is ready for a moment")
	})

	t.Run("failed dials are kept apart from it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.youngDeath(now, errors.New("one"))
		b.youngDeath(now, errors.New("two"))
		b.fail(now, errors.New("refused"))
		b.succeed() // the dial that follows connects

		assert.Zero(t, b.failures)
		assert.Equal(t, 2, b.youngDeaths)
		d, err := b.remaining(now)
		within(t, d, 200*time.Millisecond)
		assert.EqualError(t, err, "two")
	})

	t.Run("dialing is suspended until the later of the two backoffs ends, with that one's error", func(t *testing.T) {
		now := time.Now()

		var young dialBackoff
		young.youngDeath(now, errors.New("young one"))
		young.youngDeath(now, errors.New("young two"))
		young.youngDeath(now, errors.New("young three")) // 400 ms
		young.fail(now, errors.New("refused"))           // 200 ms
		d, err := young.remaining(now)
		within(t, d, 400*time.Millisecond)
		assert.EqualError(t, err, "young three")

		var failed dialBackoff
		failed.youngDeath(now, errors.New("young one"))
		failed.youngDeath(now, errors.New("young two")) // 200 ms
		failed.fail(now, errors.New("refused one"))
		failed.fail(now.Add(time.Second), errors.New("refused two"))
		failed.fail(now.Add(2*time.Second), errors.New("refused three")) // 800 ms, from 2 s on
		d, err = failed.remaining(now.Add(2 * time.Second))
		within(t, d, 800*time.Millisecond)
		assert.EqualError(t, err, "refused three")
	})
}

func TestDialBackoffIsSafeForConcurrentUse(t *testing.T) {
	var b dialBackoff
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 200 {
				now := time.Now()
				b.fail(now, errors.New("boom"))
				b.youngDeath(now, errors.New("gone"))
				_, _ = b.remaining(now)
				b.succeed()
				b.settled()
			}
		}()
	}
	for range 8 {
		require.Eventually(t, func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}, 5*time.Second, time.Millisecond)
	}
}
