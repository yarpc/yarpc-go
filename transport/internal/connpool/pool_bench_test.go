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
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

// The benchmarks in this file use only the pool's long-standing API (NewPool,
// Start, PickConn, TryScaleUp, the stream counters and LoadConns), so the same
// file can be run against any revision of the pool to compare them.
//
//   - BenchmarkPickConn, BenchmarkTryScaleUpIdle and
//     BenchmarkTryScaleUpSaturated are the per-request cost: what every
//     request pays to pick a connection and ask whether the pool must grow.
//   - BenchmarkScaleUpRamp and BenchmarkScaleUpFailingDials are scenarios:
//     how fast the pool answers a load spike when connecting takes time, and
//     how often it dials while every dial fails. They take wall-clock time
//     per iteration, so they only run when POOL_SCENARIOS is set, to keep the
//     default benchmark run (which CI repeats for every changed package) short.
//
// Run with, for example:
//
//	POOL_SCENARIOS=1 go test ./transport/internal/connpool -run '^$' -bench . -benchmem -count 6

// requireScenarios skips b unless the slow scenario benchmarks were asked for.
func requireScenarios(b *testing.B) {
	b.Helper()
	if os.Getenv("POOL_SCENARIOS") == "" {
		b.Skip("set POOL_SCENARIOS=1 to run the pool scenario benchmarks")
	}
}

// benchConnCounts are the pool sizes the per-request benchmarks cover: a single
// connection, a few, and the default MaxConnections.
var benchConnCounts = []int{1, 4, 16, 50}

// benchIdleConnCounts is benchConnCounts without the single connection. With
// every goroutine working on that one connection's counter, BenchmarkTryScaleUpIdle
// takes about 30 ns an operation in some runs of a test binary and about 45 ns in
// others, with no change to the code, which a comparison of two binaries would
// read as a regression.
var benchIdleConnCounts = []int{4, 16, 50}

// benchPool builds a pool holding conns fake connections and returns it with
// the function that tears it down. dial may be nil, in which case every dial
// hands out a fresh fake connection.
func benchPool(tb testing.TB, cfg Config, conns int, dial func(context.Context) (*fakeConn, error)) (*Pool[*fakeConn], func()) {
	tb.Helper()
	if dial == nil {
		dial = func(context.Context) (*fakeConn, error) { return &fakeConn{}, nil }
	}
	p := NewPool(context.Background(), fixedConfig(cfg), dial, zap.NewNop(), "bench", nil)
	attachFakeWatcher(p)
	if err := p.Start(conns, false); err != nil {
		tb.Fatalf("start pool: %v", err)
	}
	return p, func() { p.Stop(); p.Wait() }
}

// benchRequestConfig is baseConfig with room for conns connections.
func benchRequestConfig(conns int) Config {
	cfg := baseConfig()
	cfg.MaxConnections = max(conns, cfg.MaxConnections)
	return cfg
}

// BenchmarkPickConn is the cost of choosing a connection and counting a
// request on it, with every connection healthy.
func BenchmarkPickConn(b *testing.B) {
	for _, n := range benchConnCounts {
		b.Run(fmt.Sprintf("conns=%d", n), func(b *testing.B) {
			p, stop := benchPool(b, benchRequestConfig(n), n, nil)
			b.Cleanup(stop)

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					w := p.PickConn()
					w.IncStreamCount()
					w.DecStreamCount()
				}
			})
		})
	}
}

// BenchmarkTryScaleUpIdle is the full per-request pool cost in steady state:
// pick, count, ask the scaler whether to grow (it does not), uncount.
func BenchmarkTryScaleUpIdle(b *testing.B) {
	for _, n := range benchIdleConnCounts {
		b.Run(fmt.Sprintf("conns=%d", n), func(b *testing.B) {
			p, stop := benchPool(b, benchRequestConfig(n), n, nil)
			b.Cleanup(stop)

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					w := p.PickConn()
					w.IncStreamCount()
					p.TryScaleUp(w)
					w.DecStreamCount()
				}
			})
		})
	}
}

// BenchmarkTryScaleUpSaturated is the same request path when every connection
// is over the scale-up threshold and the pool is already at MaxConnections, so
// every request asks the scaler to grow and the scaler cannot.
func BenchmarkTryScaleUpSaturated(b *testing.B) {
	for _, n := range benchConnCounts {
		b.Run(fmt.Sprintf("conns=%d", n), func(b *testing.B) {
			cfg := baseConfig()
			cfg.MaxConnections = n
			p, stop := benchPool(b, cfg, n, nil)
			b.Cleanup(stop)
			over := int32(float64(cfg.MaxConcurrentStreams)*cfg.ScaleUpThreshold) + 10
			for _, c := range p.LoadConns() {
				atomic.StoreInt32(&c.streamCount, over)
			}

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					w := p.PickConn()
					w.IncStreamCount()
					p.TryScaleUp(w)
					w.DecStreamCount()
				}
			})
		})
	}
}

// rampConfig is the production default pool config: a connection is added when
// the least loaded one holds 70 of its 100 streams.
func rampConfig() Config {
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

// BenchmarkScaleUpRamp starts from one connection and applies a load of
// rampCallers concurrent requests, each holding its stream for rampHold. It
// reports how long the pool takes to reach rampWant connections, which is
// where that load no longer pushes the least-loaded connection over the
// threshold, for several connect times. The first connection is instant.
//
//   - ramp-ms: time from the start of the load until the pool has rampWant
//     connections (capped at rampCap, in which case the pool never got there).
//   - dials: how many connections were dialed in total, to tell a fast ramp
//     from one that dials far more than the load needs.
func BenchmarkScaleUpRamp(b *testing.B) {
	requireScenarios(b)
	for _, connect := range []time.Duration{0, 5 * time.Millisecond, 25 * time.Millisecond} {
		b.Run("connect="+connect.String(), func(b *testing.B) {
			var ramp time.Duration
			var dials int64
			for range b.N {
				r, d := rampOnce(b, connect)
				ramp += r
				dials += d
			}
			b.ReportMetric(float64(ramp.Microseconds())/1e3/float64(b.N), "ramp-ms")
			b.ReportMetric(float64(dials)/float64(b.N), "dials")
		})
	}
}

const (
	rampCallers = 600
	rampHold    = 5 * time.Millisecond
	// rampWant is the connection count at which rampCallers requests fit
	// under the scale-up threshold (600/9 < 70).
	rampWant = 9
	rampCap  = 5 * time.Second
)

// runCaller makes one request after another until ctx is done: it picks a
// connection, counts a request on it, lets the pool grow if it must, holds the
// request for rampHold and releases it.
func runCaller(ctx context.Context, p *Pool[*fakeConn]) {
	for ctx.Err() == nil {
		w := p.PickConn()
		if w == nil {
			time.Sleep(rampHold)
			continue
		}
		w.IncStreamCount()
		p.TryScaleUp(w)
		time.Sleep(rampHold)
		w.DecStreamCount()
	}
}

func rampOnce(b *testing.B, connect time.Duration) (ramp time.Duration, dials int64) {
	var dialCount atomic.Int64
	p, stop := benchPool(b, rampConfig(), 1, func(ctx context.Context) (*fakeConn, error) {
		if dialCount.Add(1) > 1 && connect > 0 {
			select {
			case <-time.After(connect):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &fakeConn{}, nil
	})
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	start := time.Now()
	for range rampCallers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runCaller(ctx, p)
		}()
	}

	for len(p.LoadConns()) < rampWant && time.Since(start) < rampCap {
		time.Sleep(100 * time.Microsecond)
	}
	ramp = time.Since(start)
	cancel()
	wg.Wait()
	return ramp, dialCount.Load()
}

// BenchmarkScaleUpFailingDials keeps a load above the scale-up threshold while
// every new dial fails after a millisecond, as when the destination refuses
// connections. It reports how many dials the pool attempted in that time. A
// pool that retries on every request dials as fast as dials fail.
func BenchmarkScaleUpFailingDials(b *testing.B) {
	requireScenarios(b)
	const (
		callers = 200
		window  = 400 * time.Millisecond
	)
	var attempts int64
	for range b.N {
		var dialCount atomic.Int64
		p, stop := benchPool(b, rampConfig(), 1, func(ctx context.Context) (*fakeConn, error) {
			if dialCount.Add(1) == 1 {
				return &fakeConn{}, nil
			}
			select {
			case <-time.After(time.Millisecond):
			case <-ctx.Done():
			}
			return nil, errors.New("connection refused")
		})

		ctx, cancel := context.WithTimeout(context.Background(), window)
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runCaller(ctx, p)
			}()
		}
		wg.Wait()
		cancel()
		attempts += dialCount.Load() - 1
		stop()
	}
	b.ReportMetric(float64(attempts)/float64(b.N), "dial-attempts")
}
