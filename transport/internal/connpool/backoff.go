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
	"math/rand/v2"
	"sync"
	"time"
)

// The pool backs off from dialing after a failed dial or a MarkFailed
// connection, so an unreachable destination is not redialed by every call. It
// does the same for a run of connections that are ready and are retired soon
// after, without having carried a call (see dialBackoff.youngDeath).
// Variables so tests can shorten them.
var (
	dialBackoffBase = 200 * time.Millisecond
	dialBackoffMax  = 30 * time.Second

	// minStableConnAge is how long after it was dialed a connection that was
	// ready must be retired, if it has carried no call, for its retirement not
	// to be a young death.
	minStableConnAge = 5 * time.Second
)

// dialBackoff tracks consecutive connect failures, and runs of young deaths.
// It is off the request hot path, so a mutex is enough.
type dialBackoff struct {
	mu       sync.Mutex
	failures int
	next     time.Time
	lastErr  error

	// A run of young deaths paces its replacements by itself, apart from the
	// failures above: each connection of the run becomes ready, which ends a
	// failure backoff.
	youngDeaths int
	lastYoung   time.Time
	youngNext   time.Time
	youngErr    error
}

// fail records a failure at now. Failures during a running backoff (e.g. the
// rest of a parallel dial batch) do not lengthen it.
func (b *dialBackoff) fail(now time.Time, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastErr = err
	if now.Before(b.next) {
		return
	}
	b.failures++
	b.next = now.Add(backoffDelay(b.failures))
}

// succeed ends the backoff: a connection became usable.
func (b *dialBackoff) succeed() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.next = time.Time{}
	b.lastErr = nil
}

// youngDeath records that a connection was ready and was retired within
// minStableConnAge of being dialed, without having carried a call, as happens
// when a peer accepts connections and drops them again. The first death of a run is
// replaced at once, as after a peer restarts. Each later one starts or
// lengthens a backoff on the schedule of failed dials, so that such a peer is
// redialed at a falling rate instead of as fast as it drops connections. err
// says why the connection was retired.
//
// The run ends when a connection that was ready carries a call or is retired
// minStableConnAge after it was dialed (see settled), or when no young death
// follows within youngRunWindow.
func (b *dialBackoff) youngDeath(now time.Time, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Sub(b.lastYoung) > youngRunWindow() {
		b.youngDeaths = 0
	}
	b.youngDeaths++
	b.lastYoung = now
	if b.youngDeaths < 2 {
		return
	}
	b.youngNext = now.Add(backoffDelay(b.youngDeaths - 1))
	b.youngErr = err
}

// settled ends a run of young deaths, and the backoff that it started: a
// connection that was ready carried a call, or was retired minStableConnAge or
// more after it was dialed.
func (b *dialBackoff) settled() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.youngDeaths = 0
	b.youngNext = time.Time{}
	b.youngErr = nil
}

// youngRunWindow is how long after a young death the next one still belongs to
// the same run: longer than the longest backoff and than the time a connection
// may live and still die young.
func youngRunWindow() time.Duration {
	return 2*dialBackoffMax + minStableConnAge
}

// remaining returns how long dialing is suspended at now, and the error that
// suspended it. Both are zero when dialing is allowed.
func (b *dialBackoff) remaining(now time.Time) (time.Duration, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	next, err := b.next, b.lastErr
	if b.youngNext.After(next) {
		next, err = b.youngNext, b.youngErr
	}
	if !now.Before(next) {
		return 0, nil
	}
	return next.Sub(now), err
}

// backoffDelay is dialBackoffBase doubled per consecutive failure, capped at
// dialBackoffMax, with ±20% jitter so clients do not reconnect in lockstep.
func backoffDelay(failures int) time.Duration {
	d := dialBackoffMax
	if failures >= 1 && failures < 32 {
		if x := dialBackoffBase << (failures - 1); x > 0 && x < d {
			d = x
		}
	}
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}
