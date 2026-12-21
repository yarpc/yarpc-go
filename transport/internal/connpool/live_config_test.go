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
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const rejectedCounter = "conn_pool_live_config_issues_total"

// rejectedCount returns the value of the rejection counter in root, and
// whether the counter is registered at all.
func rejectedCount(root *metrics.Root) (int64, bool) {
	for _, c := range root.Snapshot().Counters {
		if c.Name == rejectedCounter {
			return c.Value, true
		}
	}
	return 0, false
}

func TestRejectionObserver(t *testing.T) {
	type obs struct {
		source     string
		generation uint64
		rejected   bool
	}
	oc := func(generation uint64, rejected bool) obs { return obs{SourceObjectConfig, generation, rejected} }

	tests := []struct {
		name string
		obs  []obs
		want int64
	}{
		{"a first rejection counts", []obs{oc(1, true)}, 1},
		{"an accepted publication does not count", []obs{oc(1, false)}, 0},
		{"every read of one rejected publication counts once", []obs{oc(1, true), oc(1, true), oc(1, true)}, 1},
		{"a second bad publication counts without any recovery between", []obs{oc(1, true), oc(2, true)}, 2},
		{"a rollback does not count, and the bad config published again does", []obs{oc(1, true), oc(2, false), oc(3, true)}, 2},
		{"a rollback is not a reset of what was counted", []obs{oc(1, true), oc(2, false), oc(2, false)}, 1},
		{"an older publication answered late is ignored", []obs{oc(2, false), oc(1, true)}, 0},
		{"a rejection of the publication already accepted is ignored", []obs{oc(1, false), oc(1, true)}, 0},
		{"a gap in generations is fine", []obs{oc(1, false), oc(40, true)}, 1},
		{"an unattributed publication is never counted", []obs{{"", 1, true}, {"", 2, true}}, 0},
		{"another source is never counted", []obs{{"flipr", 1, true}}, 0},
		{"an unknown generation is never counted", []obs{oc(0, true), oc(0, true)}, 0},
		{"an unattributed publication does not hide a later one", []obs{{"", 5, true}, oc(1, true)}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := metrics.New()
			o := NewRejectionObserver(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2"}))
			for _, x := range tt.obs {
				o.Observe(x.source, x.generation, x.rejected)
			}
			got, registered := rejectedCount(root)
			require.True(t, registered, "the counter exists before anything is rejected")
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRejectionObserverIsPerPool(t *testing.T) {
	root := metrics.New()
	shared := NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2"})
	a, b := NewRejectionObserver(shared), NewRejectionObserver(shared)

	a.Observe(SourceObjectConfig, 1, true)
	b.Observe(SourceObjectConfig, 1, true)
	a.Observe(SourceObjectConfig, 1, true)

	got, _ := rejectedCount(root)
	assert.EqualValues(t, 2, got, "each pool counts a publication once, into the one shared series")
}

func TestRejectionObserverNilSafe(t *testing.T) {
	var nilObserver *RejectionObserver
	assert.NotPanics(t, func() { nilObserver.Observe(SourceObjectConfig, 1, true) })
	assert.NotPanics(t, func() { NewRejectionObserver(nil).Observe(SourceObjectConfig, 1, true) })
	assert.NotPanics(t, func() { NewRejectionObserver(NewMetrics(MetricsParams{})).Observe(SourceObjectConfig, 1, true) })
}

func TestRejectionObserverConcurrent(t *testing.T) {
	t.Run("one publication read by many goroutines counts once", func(t *testing.T) {
		root := metrics.New()
		o := NewRejectionObserver(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "grpc"}))

		var wg sync.WaitGroup
		for range 64 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					o.Observe(SourceObjectConfig, 7, true)
				}
			}()
		}
		wg.Wait()

		got, _ := rejectedCount(root)
		assert.EqualValues(t, 1, got)
	})

	t.Run("publications racing each other count at most once each", func(t *testing.T) {
		root := metrics.New()
		o := NewRejectionObserver(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "grpc"}))

		const publications = 200
		var wg sync.WaitGroup
		for g := uint64(1); g <= publications; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				o.Observe(SourceObjectConfig, g, true)
				o.Observe(SourceObjectConfig, g, true)
			}()
		}
		wg.Wait()

		got, _ := rejectedCount(root)
		assert.GreaterOrEqual(t, got, int64(1))
		assert.LessOrEqual(t, got, int64(publications), "a publication is never counted twice")
		assert.EqualValues(t, publications, o.seen.Load(), "the newest generation is what the pool has seen")
	})
}

func TestMetrics_LiveConfigRejectedCounter(t *testing.T) {
	t.Run("name, help and exact tags", func(t *testing.T) {
		root := metrics.New()
		m := NewMetrics(MetricsParams{Meter: root.Scope(), ServiceName: "caller", Transport: "grpc"})
		NewRejectionObserver(m).Observe(SourceObjectConfig, 1, true)

		var found bool
		for _, c := range root.Snapshot().Counters {
			if c.Name != rejectedCounter {
				continue
			}
			found = true
			assert.EqualValues(t, 1, c.Value)
			assert.Equal(t, metrics.Tags{
				"component": "yarpc",
				"service":   "caller",
				"transport": "grpc",
				"source":    "objectconfig",
				"outcome":   "rejected",
			}, c.Tags, "no peer, outbound, revision or error tag")
		}
		assert.True(t, found)
	})

	t.Run("each transport has its own series of the one metric", func(t *testing.T) {
		root := metrics.New()
		grpc := NewMetrics(MetricsParams{Meter: root.Scope(), ServiceName: "caller", Transport: "grpc"})
		http2 := NewMetrics(MetricsParams{Meter: root.Scope(), ServiceName: "caller", Transport: "http2"})

		NewRejectionObserver(grpc).Observe(SourceObjectConfig, 1, true)
		NewRejectionObserver(grpc).Observe(SourceObjectConfig, 1, true)
		NewRejectionObserver(http2).Observe(SourceObjectConfig, 1, true)

		byTransport := map[string]int64{}
		for _, c := range root.Snapshot().Counters {
			if c.Name == rejectedCounter {
				byTransport[c.Tags["transport"]] += c.Value
			}
		}
		assert.Equal(t, map[string]int64{"grpc": 2, "http2": 1}, byTransport)
	})

	t.Run("the metric prefix applies like it does to every other pool metric", func(t *testing.T) {
		root := metrics.New()
		m := NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2", MetricPrefix: "http2_conn_pool"})
		NewRejectionObserver(m).Observe(SourceObjectConfig, 1, true)

		var names []string
		for _, c := range root.Snapshot().Counters {
			names = append(names, c.Name)
		}
		assert.Contains(t, names, "http2_conn_pool_live_config_issues_total")
		assert.NotContains(t, names, rejectedCounter)
	})

	t.Run("a registration failure leaves a handle that is safe to use", func(t *testing.T) {
		root := metrics.New()
		params := MetricsParams{Meter: root.Scope(), Transport: "grpc", MetricPrefix: "dup"}
		_ = newMetrics(params)
		second := newMetrics(params)
		require.Nil(t, second.liveConfigRejectedTotal)
		assert.NotPanics(t, func() { NewRejectionObserver(second).Observe(SourceObjectConfig, 1, true) })
	})
}

// resolverStep is one call of Get in the tables below: what the provider
// publishes, and what the pool is expected to use and count afterwards.
type resolverStep struct {
	name       string
	source     string
	generation uint64
	overlay    Override
	wantMax    int   // MaxConnections of the Config Get returns
	wantCount  int64 // rejection counter after the step
}

var (
	goodOverlay = Override{MaxConnections: 9}
	// min above max once applied to baseConfig: rejected.
	badOverlay = Override{MinConnections: 99}
	// another bad config, so that two bad publications can follow each other.
	otherBadOverlay = Override{MinConnections: 98}
)

func TestConfigResolverSnapshot(t *testing.T) {
	startup := baseConfig()
	oc := SourceObjectConfig

	tests := []struct {
		name  string
		steps []resolverStep
	}{
		{
			name: "a good config applies and nothing is counted",
			steps: []resolverStep{
				{"good", oc, 1, goodOverlay, 9, 0},
				{"same publication again", oc, 1, goodOverlay, 9, 0},
			},
		},
		{
			name: "a bad config keeps the last good one and counts once however often it is read",
			steps: []resolverStep{
				{"good", oc, 1, goodOverlay, 9, 0},
				{"bad", oc, 2, badOverlay, 9, 1},
				{"bad again", oc, 2, badOverlay, 9, 1},
				{"bad again", oc, 2, badOverlay, 9, 1},
			},
		},
		{
			name: "a bad config before any good one falls back to startup",
			steps: []resolverStep{
				{"bad", oc, 1, badOverlay, startup.MaxConnections, 1},
				{"bad again", oc, 1, badOverlay, startup.MaxConnections, 1},
			},
		},
		{
			name: "bad A then bad B without a good config in between counts both",
			steps: []resolverStep{
				{"good", oc, 1, goodOverlay, 9, 0},
				{"bad A", oc, 2, badOverlay, 9, 1},
				{"bad B", oc, 3, otherBadOverlay, 9, 2},
				{"bad B again", oc, 3, otherBadOverlay, 9, 2},
			},
		},
		{
			name: "a rollback restores the config and neither counts nor resets the counter",
			steps: []resolverStep{
				{"good", oc, 1, goodOverlay, 9, 0},
				{"bad", oc, 2, badOverlay, 9, 1},
				{"rolled back", oc, 3, goodOverlay, 9, 1},
				{"rolled back, read again", oc, 3, goodOverlay, 9, 1},
				{"bad published again", oc, 4, badOverlay, 9, 2},
			},
		},
		{
			name: "a new publication of the values in force advances the pool without validating",
			steps: []resolverStep{
				{"good", oc, 1, goodOverlay, 9, 0},
				{"same values, new publication", oc, 5, goodOverlay, 9, 0},
				{"a late answer for an older bad one", oc, 3, badOverlay, 9, 0},
				{"a newer bad one", oc, 6, badOverlay, 9, 1},
			},
		},
		{
			name: "an older publication answered after a newer one is ignored",
			steps: []resolverStep{
				{"newer good", oc, 4, goodOverlay, 9, 0},
				{"older bad", oc, 2, badOverlay, 9, 0},
			},
		},
		{
			name: "an unattributed bad config is ignored as always but never counted",
			steps: []resolverStep{
				{"good", oc, 1, goodOverlay, 9, 0},
				{"bad, no source", "", 2, badOverlay, 9, 0},
				{"bad, other source", "flipr", 3, otherBadOverlay, 9, 0},
				{"bad, no generation", oc, 0, badOverlay, 9, 0},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := metrics.New()
			obs := NewRejectionObserver(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2"}))
			var current atomic.Pointer[Snapshot]
			current.Store(&Snapshot{})
			r := NewSnapshotConfigResolver(startup, func() Snapshot { return *current.Load() }, obs, nil, "http2", "10.0.0.1:80")
			require.True(t, r.HasProvider())

			for _, s := range tt.steps {
				current.Store(&Snapshot{Override: s.overlay, Source: s.source, Generation: s.generation})
				got := r.Get()
				assert.Equal(t, s.wantMax, got.MaxConnections, s.name)
				count, _ := rejectedCount(root)
				assert.Equal(t, s.wantCount, count, "%s: rejection counter", s.name)
			}
		})
	}
}

func TestConfigResolverSnapshotWithoutProvider(t *testing.T) {
	startup := baseConfig()
	r := NewSnapshotConfigResolver(startup, nil, NewRejectionObserver(nil), nil, "t", "peer")
	assert.False(t, r.HasProvider())
	assert.Equal(t, startup, r.Get())
}

func TestConfigResolverSnapshotWithoutObserver(t *testing.T) {
	startup := baseConfig()
	r := NewSnapshotConfigResolver(startup, func() Snapshot {
		return Snapshot{Override: badOverlay, Source: SourceObjectConfig, Generation: 1}
	}, nil, nil, "t", "peer")
	assert.True(t, r.HasProvider())
	assert.Equal(t, startup, r.Get(), "a nil observer must not panic and must not change the result")
}

// TestConfigResolverSnapshotMatchesPlainProvider pins that observing changes
// nothing a pool can see: the same sequence of overlays yields the same Config
// at every step, and the same warnings, whether the overlay comes from a plain
// provider or from a snapshot provider, with its source known, unknown or not
// counted at all.
func TestConfigResolverSnapshotMatchesPlainProvider(t *testing.T) {
	startup := baseConfig()
	enabledOff := boolPtr(false)
	sequence := []Override{
		{},
		goodOverlay,
		goodOverlay,
		badOverlay,
		badOverlay,
		otherBadOverlay,
		{MaxConnections: 7, DynamicScalingEnabled: enabledOff},
		{MaxConnections: 7, DynamicScalingEnabled: enabledOff},
		badOverlay,
		goodOverlay,
		{},
		{MinConnections: 3, MaxConnections: 4, ScaleUpThreshold: 0.5},
	}

	type warning struct {
		message string
		peer    string
		err     any
	}
	type run struct {
		configs  []Config
		warnings []warning
	}
	play := func(newResolver func(provider func(i int) Override, i *int, logger *zap.Logger) *ConfigResolver) run {
		core, logs := observer.New(zap.WarnLevel)
		var i int
		r := newResolver(func(i int) Override { return sequence[i] }, &i, zap.New(core))
		var out run
		for i = range sequence {
			out.configs = append(out.configs, r.Get())
		}
		for _, e := range logs.All() {
			out.warnings = append(out.warnings, warning{e.Message, e.ContextMap()["peer"].(string), e.ContextMap()["error"]})
		}
		return out
	}

	plain := play(func(provider func(int) Override, i *int, logger *zap.Logger) *ConfigResolver {
		return NewConfigResolver(startup, func() Override { return provider(*i) }, logger, "http2", "10.0.0.1:80")
	})
	require.NotEmpty(t, plain.warnings, "the sequence must exercise the warning")

	for _, tt := range []struct {
		name     string
		source   string
		observer func() *RejectionObserver
	}{
		{"object config, metrics on", SourceObjectConfig, func() *RejectionObserver {
			return NewRejectionObserver(NewMetrics(MetricsParams{Meter: metrics.New().Scope(), Transport: "http2"}))
		}},
		{"object config, metrics off", SourceObjectConfig, func() *RejectionObserver { return NewRejectionObserver(NewMetrics(MetricsParams{})) }},
		{"object config, no observer", SourceObjectConfig, func() *RejectionObserver { return nil }},
		{"unattributed", "", func() *RejectionObserver {
			return NewRejectionObserver(NewMetrics(MetricsParams{Meter: metrics.New().Scope(), Transport: "http2"}))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := play(func(provider func(int) Override, i *int, logger *zap.Logger) *ConfigResolver {
				var generation uint64
				return NewSnapshotConfigResolver(startup, func() Snapshot {
					generation++
					return Snapshot{Override: provider(*i), Source: tt.source, Generation: generation}
				}, tt.observer(), logger, "http2", "10.0.0.1:80")
			})
			assert.Equal(t, plain.configs, got.configs, "the Config in use at every step")
			assert.Equal(t, plain.warnings, got.warnings, "the warnings, once per invalid streak")
		})
	}
}

func TestConfigResolverSnapshotWarningNamesTheRevision(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	var current atomic.Pointer[Snapshot]
	current.Store(&Snapshot{Override: badOverlay, Source: SourceObjectConfig, Generation: 1, Revision: "v42"})
	r := NewSnapshotConfigResolver(baseConfig(), func() Snapshot { return *current.Load() }, nil, zap.New(core), "http2", "10.0.0.1:80")

	for range 3 {
		r.Get()
	}
	require.Equal(t, 1, logs.Len(), "still once per invalid streak")
	ctx := logs.All()[0].ContextMap()
	assert.Equal(t, "v42", ctx["revision"])
	assert.Equal(t, "10.0.0.1:80", ctx["peer"])

	// Without a revision the warning has no such field, as for a plain provider.
	current.Store(&Snapshot{Override: goodOverlay})
	r.Get()
	current.Store(&Snapshot{Override: badOverlay})
	r.Get()
	require.Equal(t, 2, logs.Len())
	assert.NotContains(t, logs.All()[1].ContextMap(), "revision")
}

func TestConfigResolverSnapshotConcurrentReaders(t *testing.T) {
	root := metrics.New()
	obs := NewRejectionObserver(NewMetrics(MetricsParams{Meter: root.Scope(), Transport: "http2"}))
	r := NewSnapshotConfigResolver(baseConfig(), func() Snapshot {
		return Snapshot{Override: badOverlay, Source: SourceObjectConfig, Generation: 3}
	}, obs, nil, "http2", "10.0.0.1:80")

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				assert.Equal(t, baseConfig(), r.Get())
			}
		}()
	}
	wg.Wait()

	got, _ := rejectedCount(root)
	assert.EqualValues(t, 1, got, "concurrent RPCs reading one rejected publication count it once")
}

// BenchmarkSnapshotResolverGet is BenchmarkConfigResolverGet for a snapshot
// provider with a rejection observer, the pair a service wired to Object Config
// installs. The steady state is what every RPC pays between publications.
func BenchmarkSnapshotResolverGet(b *testing.B) {
	startup := baseConfig()
	snapshot := func(o Override) func() Snapshot {
		return func() Snapshot {
			return Snapshot{Override: o, Source: SourceObjectConfig, Generation: 1, Revision: "r1"}
		}
	}
	good := Override{MaxConnections: 9, DynamicScalingEnabled: boolPtr(true)}

	b.Run("SnapshotUnchanged", func(b *testing.B) {
		r := NewSnapshotConfigResolver(startup, snapshot(good), NewRejectionObserver(nil), nil, "bench", "peer")
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			sinkResolved = r.Get()
		}
	})
	b.Run("SnapshotUnchangedParallel", func(b *testing.B) {
		r := NewSnapshotConfigResolver(startup, snapshot(good), NewRejectionObserver(nil), nil, "bench", "peer")
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			var local Config
			for pb.Next() {
				local = r.Get()
			}
			_ = local
		})
	})
	b.Run("SnapshotRejectedUnchanged", func(b *testing.B) {
		r := NewSnapshotConfigResolver(startup, snapshot(badOverlay), NewRejectionObserver(nil), nil, "bench", "peer")
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			sinkResolved = r.Get()
		}
	})
}
