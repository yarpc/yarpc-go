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

package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const rejectedMetric = "conn_pool_live_config_issues_total"

var (
	// min 6 is legal on its own and invalid once merged with the max of 5 that
	// snapshotTransport pins.
	snapshotBad      = ClientConnectionPoolConfig{MinConnections: 6}
	snapshotOtherBad = ClientConnectionPoolConfig{MinConnections: 7}
	snapshotGood     = ClientConnectionPoolConfig{MaxConnections: 4}
)

// snapshotPublisher is what an external config source looks like to a pool: it
// publishes an immutable snapshot that the provider hands out.
type snapshotPublisher struct {
	current atomic.Pointer[LivePoolSnapshot]
}

func (s *snapshotPublisher) publish(snap LivePoolSnapshot) { s.current.Store(&snap) }

func (s *snapshotPublisher) provider() LiveConnectionPoolSnapshotProvider {
	return func() LivePoolSnapshot {
		if snap := s.current.Load(); snap != nil {
			return *snap
		}
		return LivePoolSnapshot{}
	}
}

// snapshotTransport is a transport that reports to root and starts every pool
// from at most 5 connections.
func snapshotTransport(root *metrics.Root, opts ...TransportOption) *Transport {
	return NewTransport(append([]TransportOption{
		Meter(root.Scope()),
		ServiceName("test-svc"),
		MaxConnections(5),
	}, opts...)...)
}

var promRejectedLine = regexp.MustCompile(`^` + rejectedMetric + `\{([^}]*)\} (\S+)$`)

// rejectedSample is one series of the rejection counter as a scrape shows it.
type rejectedSample struct {
	labels map[string]string
	value  int64
}

// scrapeRejected reads the rejection counter through root's Prometheus
// handler. Unlike Root.Snapshot, which copies metric values non-atomically and
// so races with pool goroutines that are still updating gauges, the handler
// reads each value atomically, so it is safe to call while a pool is live.
func scrapeRejected(t *testing.T, root *metrics.Root) []rejectedSample {
	t.Helper()
	rec := httptest.NewRecorder()
	root.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var out []rejectedSample
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		m := promRejectedLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		f, err := strconv.ParseFloat(m[2], 64)
		require.NoError(t, err, "parsing %q", line)
		labels := map[string]string{}
		for _, kv := range regexp.MustCompile(`(\w+)="([^"]*)"`).FindAllStringSubmatch(m[1], -1) {
			labels[kv[1]] = kv[2]
		}
		out = append(out, rejectedSample{labels: labels, value: int64(f)})
	}
	return out
}

// rejectedSeries returns the value of the rejection counter, summed by its
// transport tag.
func rejectedSeries(t *testing.T, root *metrics.Root) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, s := range scrapeRejected(t, root) {
		out[s.labels["transport"]] += s.value
	}
	return out
}

func rejected(t *testing.T, root *metrics.Root) int64 {
	t.Helper()
	return rejectedSeries(t, root)["http2"]
}

func TestGlobalSnapshotProvider(t *testing.T) {
	type step struct {
		name       string
		cfg        ClientConnectionPoolConfig
		source     string
		generation uint64
		wantMax    int
		wantMin    int
		wantCount  int64
	}
	oc := LivePoolSourceObjectConfig

	tests := []struct {
		name  string
		steps []step
	}{
		{"a good config applies and nothing is counted", []step{
			{"good", snapshotGood, oc, 1, 4, 1, 0},
			{"read again", snapshotGood, oc, 1, 4, 1, 0},
		}},
		{"a bad config keeps the previous one and counts once however often it is read", []step{
			{"good", snapshotGood, oc, 1, 4, 1, 0},
			{"bad", snapshotBad, oc, 2, 4, 1, 1},
			{"bad again", snapshotBad, oc, 2, 4, 1, 1},
			{"bad again", snapshotBad, oc, 2, 4, 1, 1},
		}},
		{"a bad config before any good one falls back to startup", []step{
			{"bad", snapshotBad, oc, 1, 5, 1, 1},
			{"bad again", snapshotBad, oc, 1, 5, 1, 1},
		}},
		{"a different bad config counts again without any recovery between", []step{
			{"good", snapshotGood, oc, 1, 4, 1, 0},
			{"bad A", snapshotBad, oc, 2, 4, 1, 1},
			{"bad B", snapshotOtherBad, oc, 3, 4, 1, 2},
			{"bad B again", snapshotOtherBad, oc, 3, 4, 1, 2},
		}},
		{"a rollback restores the config and is not a rejection", []step{
			{"good", snapshotGood, oc, 1, 4, 1, 0},
			{"bad", snapshotBad, oc, 2, 4, 1, 1},
			{"rolled back", snapshotGood, oc, 3, 4, 1, 1},
			{"bad published again", snapshotBad, oc, 4, 4, 1, 2},
		}},
		{"a new publication of the values in force is not validated again", []step{
			{"good", snapshotGood, oc, 1, 4, 1, 0},
			{"same values, new publication", snapshotGood, oc, 5, 4, 1, 0},
			{"a late answer for an older bad one", snapshotBad, oc, 3, 4, 1, 0},
			{"a newer bad one", snapshotBad, oc, 6, 4, 1, 1},
		}},
		{"a bad config with no source, another source or no generation is ignored but not counted", []step{
			{"good", snapshotGood, oc, 1, 4, 1, 0},
			{"no source", snapshotBad, "", 2, 4, 1, 0},
			{"other source", snapshotOtherBad, "flipr", 3, 4, 1, 0},
			{"no generation", snapshotBad, oc, 0, 4, 1, 0},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := metrics.New()
			var pub snapshotPublisher
			p := newPeer("127.0.0.1:1", snapshotTransport(root, WithGlobalLiveConnectionPoolSnapshotProvider(pub.provider())))
			require.True(t, p.poolConfig.HasProvider())

			for _, s := range tt.steps {
				pub.publish(LivePoolSnapshot{Config: s.cfg, Source: s.source, Generation: s.generation})
				got := p.poolConfig.Get()
				assert.Equal(t, s.wantMax, got.MaxConnections, "%s: max connections", s.name)
				assert.Equal(t, s.wantMin, got.MinConnections, "%s: min connections", s.name)
				assert.Equal(t, s.wantCount, rejected(t, root), "%s: rejection counter", s.name)
			}
		})
	}
}

func TestGlobalSnapshotProviderCountsOncePerPool(t *testing.T) {
	root := metrics.New()
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 1})
	tr := snapshotTransport(root, WithGlobalLiveConnectionPoolSnapshotProvider(pub.provider()))
	a, b := newPeer("127.0.0.1:1", tr), newPeer("127.0.0.2:1", tr)

	for range 3 {
		a.poolConfig.Get()
		b.poolConfig.Get()
	}

	assert.Equal(t, map[string]int64{"http2": 2}, rejectedSeries(t, root), "two pools see the bad config once each, into one series")
	samples := scrapeRejected(t, root)
	require.Len(t, samples, 1)
	assert.Equal(t, map[string]string{
		"component": "yarpc",
		"service":   "test-svc",
		"transport": "http2",
		"source":    "objectconfig",
		"outcome":   "rejected",
	}, samples[0].labels)
}

func TestGlobalSnapshotProviderConcurrentReaders(t *testing.T) {
	root := metrics.New()
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 3})
	tr := snapshotTransport(root, WithGlobalLiveConnectionPoolSnapshotProvider(pub.provider()))
	p := newPeer("127.0.0.1:1", tr)

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				assert.Equal(t, tr.h2PoolConfig, p.poolConfig.Get())
			}
		}()
	}
	wg.Wait()

	assert.EqualValues(t, 1, rejected(t, root))
}

// TestGlobalSnapshotProviderMatchesPlainProvider pins that observing changes
// nothing a pool can see: the same overlays give the same config at every step
// and the same warnings through a plain provider and through a snapshot
// provider, whatever its source.
func TestGlobalSnapshotProviderMatchesPlainProvider(t *testing.T) {
	sequence := []ClientConnectionPoolConfig{
		{},
		snapshotGood,
		snapshotBad,
		snapshotBad,
		snapshotOtherBad,
		{MaxConnections: 3, DynamicScalingEnabled: ptr(false)},
		snapshotBad,
		snapshotGood,
		{},
		{ScaleUpThreshold: 0.8, ScaleDownGap: 0.85},
	}
	type result struct {
		configs  []connpool.Config
		warnings []string
	}
	play := func(option func(next func() ClientConnectionPoolConfig) TransportOption) result {
		core, logs := observer.New(zap.WarnLevel)
		var i int
		tr := snapshotTransport(metrics.New(), Logger(zap.New(core)), option(func() ClientConnectionPoolConfig { return sequence[i] }))
		p := newPeer("10.0.0.1:80", tr)

		var out result
		for i = range sequence {
			out.configs = append(out.configs, p.poolConfig.Get())
		}
		for _, e := range logs.All() {
			ctx := e.ContextMap()
			out.warnings = append(out.warnings, fmt.Sprintf("%s peer=%v error=%v", e.Message, ctx["peer"], ctx["error"]))
		}
		return out
	}

	plain := play(func(next func() ClientConnectionPoolConfig) TransportOption {
		return WithGlobalLiveConnectionPoolProvider(next)
	})
	require.NotEmpty(t, plain.warnings, "the sequence must exercise the warning")

	for _, source := range []string{LivePoolSourceObjectConfig, "", "flipr"} {
		t.Run("source "+source, func(t *testing.T) {
			var generation uint64
			got := play(func(next func() ClientConnectionPoolConfig) TransportOption {
				return WithGlobalLiveConnectionPoolSnapshotProvider(func() LivePoolSnapshot {
					generation++
					return LivePoolSnapshot{Config: next(), Source: source, Generation: generation}
				})
			})
			assert.Equal(t, plain.configs, got.configs, "the config in use at every step")
			assert.Equal(t, plain.warnings, got.warnings, "the warnings, once per invalid streak")
		})
	}
}

func TestGlobalSnapshotProviderWarningNamesTheRevision(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 1, FileRevision: "v42"})
	p := newPeer("10.0.0.1:80", snapshotTransport(metrics.New(), Logger(zap.New(core)),
		WithGlobalLiveConnectionPoolSnapshotProvider(pub.provider())))

	for range 3 {
		p.poolConfig.Get()
	}

	require.Equal(t, 1, logs.Len(), "still once per invalid streak")
	ctx := logs.All()[0].ContextMap()
	assert.Equal(t, "v42", ctx["revision"])
	assert.Equal(t, "10.0.0.1:80", ctx["peer"])
}

func TestGlobalSnapshotProviderPrecedence(t *testing.T) {
	plain := func() ClientConnectionPoolConfig { return ClientConnectionPoolConfig{MaxConnections: 3} }
	outbound := func() ClientConnectionPoolConfig { return snapshotBad }
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: ClientConnectionPoolConfig{MaxConnections: 2}, Source: LivePoolSourceObjectConfig, Generation: 1})
	snapshot := pub.provider()

	retain := func(t *testing.T, tr *Transport, opts ...DialOption) *httpPeer {
		t.Helper()
		require.NoError(t, tr.Start())
		t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
		pi, err := tr.NewDialer(opts...).WithConnectionIsolation().RetainPeer(testIdentifier{"127.0.0.1:1"}, idSubscriber{1})
		require.NoError(t, err)
		return pi.(*httpPeer)
	}

	t.Run("the snapshot provider applies to every peer", func(t *testing.T) {
		p := retain(t, NewTransport(WithGlobalLiveConnectionPoolSnapshotProvider(snapshot)))
		assert.True(t, p.poolConfig.HasProvider())
		assert.Equal(t, 2, p.poolConfig.Get().MaxConnections)
	})

	t.Run("an option given later replaces an earlier one of the other kind", func(t *testing.T) {
		snapshotLast := retain(t, NewTransport(
			WithGlobalLiveConnectionPoolProvider(plain),
			WithGlobalLiveConnectionPoolSnapshotProvider(snapshot),
		))
		assert.Equal(t, 2, snapshotLast.poolConfig.Get().MaxConnections)

		plainLast := retain(t, NewTransport(
			WithGlobalLiveConnectionPoolSnapshotProvider(snapshot),
			WithGlobalLiveConnectionPoolProvider(plain),
		))
		assert.Equal(t, 3, plainLast.poolConfig.Get().MaxConnections)
	})

	t.Run("a nil option clears the other kind", func(t *testing.T) {
		clearedSnapshot := retain(t, NewTransport(
			WithGlobalLiveConnectionPoolSnapshotProvider(snapshot),
			WithGlobalLiveConnectionPoolProvider(nil),
		))
		assert.False(t, clearedSnapshot.poolConfig.HasProvider())

		clearedPlain := retain(t, NewTransport(
			WithGlobalLiveConnectionPoolProvider(plain),
			WithGlobalLiveConnectionPoolSnapshotProvider(nil),
		))
		assert.False(t, clearedPlain.poolConfig.HasProvider())
	})

	t.Run("an outbound's own provider replaces the global snapshot one and is never attributed", func(t *testing.T) {
		root := metrics.New()
		p := retain(t, snapshotTransport(root, WithGlobalLiveConnectionPoolSnapshotProvider(snapshot)), outboundLiveProvider(outbound))

		// The outbound's overlay is invalid, so it is ignored: whatever the
		// global snapshot says does not come into it, and nothing is counted.
		assert.Equal(t, 5, p.poolConfig.Get().MaxConnections)
		assert.Zero(t, rejected(t, root))
	})

	t.Run("a transport with only a plain provider never counts", func(t *testing.T) {
		root := metrics.New()
		p := retain(t, snapshotTransport(root, WithGlobalLiveConnectionPoolProvider(outbound)))
		assert.Equal(t, 5, p.poolConfig.Get().MaxConnections)
		assert.Zero(t, rejected(t, root))
	})
}

func TestSnapshotProviderAdapter(t *testing.T) {
	got := LiveConnectionPoolSnapshotProvider(func() LivePoolSnapshot {
		return LivePoolSnapshot{
			Config:       ClientConnectionPoolConfig{MinConnections: 2, MaxConnections: 8, DynamicScalingEnabled: ptr(false)},
			Source:       LivePoolSourceObjectConfig,
			Generation:   17,
			FileRevision: "v9",
		}
	}).toSnapshotFunc()()

	assert.Equal(t, connpool.Snapshot{
		Override:   connpool.Override{MinConnections: 2, MaxConnections: 8, DynamicScalingEnabled: ptr(false)},
		Source:     connpool.SourceObjectConfig,
		Generation: 17,
		Revision:   "v9",
	}, got)
	assert.Equal(t, connpool.SourceObjectConfig, LivePoolSourceObjectConfig)
}

// TestGlobalSnapshotProviderEndToEnd runs real HTTP/2 traffic through the pool
// while a published config goes from good to bad and back: the pool uses the
// good one, keeps it when the bad one arrives, and the bad one is counted once
// however many requests read it.
func TestGlobalSnapshotProviderEndToEnd(t *testing.T) {
	hs := newHoldServer(t)
	root := metrics.New()
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{
		Config: ClientConnectionPoolConfig{MinConnections: 2}, Source: LivePoolSourceObjectConfig, Generation: 1,
	})
	tr := newScalingTransport(t,
		Meter(root.Scope()),
		ServiceName("test-svc"),
		MaxConnections(4),
		WithGlobalLiveConnectionPoolSnapshotProvider(pub.provider()),
	)
	p := newScalingPeer(t, tr, hs)

	finish(t, doReq(t, p, hs, "/"))
	require.Eventually(t, func() bool { return activeConns(p) == 2 },
		eventuallyWait, eventuallyTick, "the good config is used: the pool fills up to its minConnections")
	assert.Zero(t, rejected(t, root))

	// min 6 is legal on its own and invalid under the transport's max of 4.
	pub.publish(LivePoolSnapshot{
		Config: ClientConnectionPoolConfig{MinConnections: 6}, Source: LivePoolSourceObjectConfig, Generation: 2,
	})
	for range 25 {
		finish(t, doReq(t, p, hs, "/"))
	}
	assert.Equal(t, 2, activeConns(p), "the pool keeps the config that was good")
	assert.Equal(t, 2, p.poolConfig.Get().MinConnections)
	assert.EqualValues(t, 1, rejected(t, root), "one rejection for the one bad config, not one per request")

	pub.publish(LivePoolSnapshot{
		Config: ClientConnectionPoolConfig{MinConnections: 2}, Source: LivePoolSourceObjectConfig, Generation: 3,
	})
	for range 5 {
		finish(t, doReq(t, p, hs, "/"))
	}
	assert.Equal(t, 2, activeConns(p))
	assert.EqualValues(t, 1, rejected(t, root), "the rollback is not a rejection and does not reset the counter")
	assert.Equal(t, map[string]int64{"http2": 1}, rejectedSeries(t, root))
}
