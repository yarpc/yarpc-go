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
	"math/rand"
	"time"
)

const (
	// minScaleUpBackoff is how long TryScaleUp stays away from dialing after
	// the first failed round of dials. Each further failed round doubles it,
	// up to maxScaleUpBackoff.
	minScaleUpBackoff = time.Second
	maxScaleUpBackoff = 30 * time.Second
	// scaleUpBackoffJitter is the fraction a backoff is randomly shortened or
	// lengthened by, so pools that failed together do not retry together.
	scaleUpBackoffJitter = 0.25
)

// scaleUpBackoff returns how long to wait before the next scale-up dial after
// failures failed rounds in a row (1 for the first): one second, doubling each
// time up to thirty, spread by scaleUpBackoffJitter. unit is a random number
// in [0, 1).
func scaleUpBackoff(failures int, unit float64) time.Duration {
	d := minScaleUpBackoff
	for i := 1; i < failures && d < maxScaleUpBackoff; i++ {
		d *= 2
	}
	d = min(d, maxScaleUpBackoff)
	return time.Duration(float64(d) * (1 + scaleUpBackoffJitter*(2*unit-1)))
}

// backoffNow is the time a backoff is measured in: nanoseconds since the pool
// was created, read from the monotonic clock, so that a change to the wall
// clock can neither extend a backoff nor cut one short.
func (p *Pool[T]) backoffNow() int64 { return int64(time.Since(p.createdAt)) }

// inScaleUpBackoff reports whether TryScaleUp is holding off dialing because
// of recent failed dials. It costs one atomic load when no dial has failed.
func (p *Pool[T]) inScaleUpBackoff() bool {
	retryAfter := p.retryAfterNano.Load()
	return retryAfter != 0 && p.backoffNow() < retryAfter
}

// noteDialFailure records that a scale-up dial failed, and starts or lengthens
// the backoff, so that a destination that refuses connections is not dialed on
// every request. It returns the backoff now in force.
//
// A failure while a backoff is already running does not lengthen it again. It
// is one the backoff did not hold back: the monitor's min-fill, which runs on
// its own schedule (see EvaluateScaling). A round of TryScaleUp that has failed
// does not dial again, so it never fails twice. Callers hold isScaling, which
// is what makes the read-modify-write safe.
func (p *Pool[T]) noteDialFailure() time.Duration {
	now := p.backoffNow()
	if retryAfter := p.retryAfterNano.Load(); retryAfter > now {
		return time.Duration(retryAfter - now)
	}
	failures := p.scaleUpFailures.Add(1)
	backoff := scaleUpBackoff(int(failures), rand.Float64())
	p.retryAfterNano.Store(now + int64(backoff))
	p.metrics.IncScaleUpBackoff()
	return backoff
}

// noteDialSuccess records that a scale-up dial succeeded, which ends any
// backoff: the destination accepts connections again.
func (p *Pool[T]) noteDialSuccess() {
	if p.retryAfterNano.Load() == 0 {
		return
	}
	p.scaleUpFailures.Store(0)
	p.retryAfterNano.Store(0)
}
