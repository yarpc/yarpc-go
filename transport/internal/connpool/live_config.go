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

import "sync/atomic"

// SourceObjectConfig is the only Snapshot source whose rejected configs are
// counted. It is also the value of the source tag on the counter they feed.
const SourceObjectConfig = "objectconfig"

// Snapshot is a live Override together with the publication it came from. A
// plain provider cannot say where its Override came from, so it is adapted
// with Source and Generation left at zero; its invalid overlays are ignored
// and logged as always, but never counted.
type Snapshot struct {
	Override Override
	// Source names the config source that published Override.
	Source string
	// Generation identifies the publication. A source increases it each time
	// it publishes a different config, and a pool compares it only with the
	// generations it has seen itself. Zero means unknown.
	Generation uint64
	// Revision is free-form text that identifies the publication in logs, such
	// as a file version. It is never used as a metric tag.
	Revision string
}

// RejectionObserver counts the live configs one pool refuses to apply. It
// exists so that a counter can answer "did any pool reject the config that was
// just published" without growing with traffic: a rejected config is
// re-evaluated on every RPC and monitor tick, so counting evaluations would
// say nothing about how many configs were bad.
//
// Instead each pool keeps the highest Generation it has observed, and a
// publication is counted at most once, the first time the pool observes it
// rejected. Generations that are not newer than that one are ignored, so a late
// answer for an old publication cannot count after the pool has moved on. A
// config that is rolled back and published again carries a new Generation and
// counts again if it is still bad.
//
// Observing never changes what the pool applies.
type RejectionObserver struct {
	metrics *Metrics
	seen    atomic.Uint64
}

// NewRejectionObserver returns an observer that reports to m, which may be nil.
func NewRejectionObserver(m *Metrics) *RejectionObserver {
	return &RejectionObserver{metrics: m}
}

// Observe records that the pool resolved the publication identified by source
// and generation, and whether it rejected it. A nil observer, an unattributed
// publication (any source but SourceObjectConfig) and a zero generation are
// ignored. Safe for concurrent use; the common case is one atomic load.
func (o *RejectionObserver) Observe(source string, generation uint64, rejected bool) {
	if o == nil || generation == 0 || source != SourceObjectConfig {
		return
	}
	o.advance(generation, rejected)
}

func (o *RejectionObserver) advance(generation uint64, rejected bool) {
	for {
		seen := o.seen.Load()
		if generation <= seen {
			return
		}
		if o.seen.CompareAndSwap(seen, generation) {
			if rejected {
				o.metrics.incLiveConfigRejected()
			}
			return
		}
	}
}
