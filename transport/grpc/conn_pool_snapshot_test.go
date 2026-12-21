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

package grpc

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/peer"
	"go.uber.org/yarpc/peer/abstractpeer"
	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/yarpc/yarpcconfig"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const rejectedMetric = "conn_pool_live_config_issues_total"

var (
	// min 6 is legal on its own and invalid once merged with a max of 5.
	snapshotBad      = ClientConnectionPoolConfig{MinConnections: 6}
	snapshotOtherBad = ClientConnectionPoolConfig{MinConnections: 7}
	snapshotGood     = ClientConnectionPoolConfig{MaxConnections: 9}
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

// snapshotTransport is a transport whose pools start from at most 5
// connections, like baseTestPoolConfig, so that snapshotBad is invalid for the
// peers it builds.
func snapshotTransport(root *metrics.Root, opts ...TransportOption) *Transport {
	return NewTransport(append([]TransportOption{
		Meter(root.Scope()),
		ServiceName(testConnPoolServiceName),
		MaxConnections(5),
	}, opts...)...)
}

// snapshotTestPeer is liveTestPeer for a snapshot provider on the peer's own
// dialer, wired the way newPeer wires it.
func snapshotTestPeer(tr *Transport, base connpool.Config, provider LiveConnectionPoolSnapshotProvider) *grpcPeer {
	p := &grpcPeer{
		Peer:                 abstractpeer.NewPeer(abstractpeer.PeerIdentifier("10.0.0.1:9000"), tr),
		t:                    tr,
		startupPool:          base,
		outboundLiveSnapshot: provider,
		liveRejections:       connpool.NewRejectionObserver(tr.metrics),
	}
	p.lastValidLivePool.Store(base)
	return p
}

func rejectedCount(t *testing.T, root *metrics.Root) int64 {
	t.Helper()
	_, counters := poolMetricValues(t, root)
	return counters[rejectedMetric]
}

func TestLivePoolCfg_Snapshot(t *testing.T) {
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
	base := baseTestPoolConfig()

	tests := []struct {
		name  string
		steps []step
	}{
		{"a good config applies and nothing is counted", []step{
			{"good", snapshotGood, oc, 1, 9, 1, 0},
			{"read again", snapshotGood, oc, 1, 9, 1, 0},
		}},
		{"a bad config keeps the previous one and counts once however often it is read", []step{
			{"good", snapshotGood, oc, 1, 9, 1, 0},
			{"bad", snapshotBad, oc, 2, 9, 1, 1},
			{"bad again", snapshotBad, oc, 2, 9, 1, 1},
			{"bad again", snapshotBad, oc, 2, 9, 1, 1},
		}},
		{"a bad config before any good one falls back to startup", []step{
			{"bad", snapshotBad, oc, 1, base.MaxConnections, base.MinConnections, 1},
			{"bad again", snapshotBad, oc, 1, base.MaxConnections, base.MinConnections, 1},
		}},
		{"a different bad config counts again without any recovery between", []step{
			{"good", snapshotGood, oc, 1, 9, 1, 0},
			{"bad A", snapshotBad, oc, 2, 9, 1, 1},
			{"bad B", snapshotOtherBad, oc, 3, 9, 1, 2},
			{"bad B again", snapshotOtherBad, oc, 3, 9, 1, 2},
		}},
		{"a rollback restores the config and is not a rejection", []step{
			{"good", snapshotGood, oc, 1, 9, 1, 0},
			{"bad", snapshotBad, oc, 2, 9, 1, 1},
			{"rolled back", snapshotGood, oc, 3, 9, 1, 1},
			{"bad published again", snapshotBad, oc, 4, 9, 1, 2},
		}},
		{"an older publication answered after a newer one is ignored", []step{
			{"newer good", snapshotGood, oc, 4, 9, 1, 0},
			{"older bad", snapshotBad, oc, 2, 9, 1, 0},
		}},
		{"a bad config with no source, another source or no generation is ignored but not counted", []step{
			{"good", snapshotGood, oc, 1, 9, 1, 0},
			{"no source", snapshotBad, "", 2, 9, 1, 0},
			{"other source", snapshotOtherBad, "flipr", 3, 9, 1, 0},
			{"no generation", snapshotBad, oc, 0, 9, 1, 0},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := metrics.New()
			var pub snapshotPublisher
			p := snapshotTestPeer(snapshotTransport(root), base, pub.provider())

			for _, s := range tt.steps {
				pub.publish(LivePoolSnapshot{Config: s.cfg, Source: s.source, Generation: s.generation})
				got := p.livePoolCfg()
				assert.Equal(t, s.wantMax, got.MaxConnections, "%s: max connections", s.name)
				assert.Equal(t, s.wantMin, got.MinConnections, "%s: min connections", s.name)
				assert.Equal(t, s.wantCount, rejectedCount(t, root), "%s: rejection counter", s.name)
			}
		})
	}
}

func TestLivePoolCfg_SnapshotCountsOncePerPool(t *testing.T) {
	root := metrics.New()
	tr := snapshotTransport(root)
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 1})
	a := snapshotTestPeer(tr, baseTestPoolConfig(), pub.provider())
	b := snapshotTestPeer(tr, baseTestPoolConfig(), pub.provider())

	for range 3 {
		a.livePoolCfg()
		b.livePoolCfg()
	}

	assert.EqualValues(t, 2, rejectedCount(t, root), "two pools see the bad config once each, into one series")
	for _, s := range scrapePoolMetrics(t, root) {
		if s.name == rejectedMetric {
			assert.Equal(t, map[string]string{
				"component": "yarpc",
				"service":   testConnPoolServiceName,
				"transport": "grpc",
				"source":    "objectconfig",
				"outcome":   "rejected",
			}, s.labels)
		}
	}
}

func TestLivePoolCfg_SnapshotConcurrentReaders(t *testing.T) {
	root := metrics.New()
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 3})
	p := snapshotTestPeer(snapshotTransport(root), baseTestPoolConfig(), pub.provider())

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				assert.Equal(t, baseTestPoolConfig(), p.livePoolCfg())
			}
		}()
	}
	wg.Wait()

	assert.EqualValues(t, 1, rejectedCount(t, root))
}

// TestLivePoolCfg_SnapshotMatchesPlainProvider pins that observing changes
// nothing a pool can see: the same overlays give the same config at every step
// and the same warnings through a plain provider and through a snapshot
// provider, whatever its source.
func TestLivePoolCfg_SnapshotMatchesPlainProvider(t *testing.T) {
	sequence := []ClientConnectionPoolConfig{
		{},
		snapshotGood,
		snapshotBad,
		snapshotBad,
		snapshotOtherBad,
		{MaxConnections: 7, DynamicScalingEnabled: boolPtr(false)},
		snapshotBad,
		snapshotGood,
		{},
		{ScaleUpThreshold: 0.8, ScaleDownGap: 0.85},
	}
	type result struct {
		configs  []connpool.Config
		warnings []string
	}
	play := func(install func(p *grpcPeer, next func() ClientConnectionPoolConfig)) result {
		core, logs := observer.New(zap.WarnLevel)
		tr := NewTransport(Logger(zap.New(core)), Meter(metrics.New().Scope()))
		p := &grpcPeer{
			Peer:        abstractpeer.NewPeer(abstractpeer.PeerIdentifier("10.0.0.1:9000"), tr),
			t:           tr,
			startupPool: baseTestPoolConfig(),
		}
		p.lastValidLivePool.Store(p.startupPool)
		var i int
		install(p, func() ClientConnectionPoolConfig { return sequence[i] })

		var out result
		for i = range sequence {
			out.configs = append(out.configs, p.livePoolCfg())
		}
		for _, e := range logs.All() {
			ctx := e.ContextMap()
			out.warnings = append(out.warnings, fmt.Sprintf("%s peer=%v error=%v", e.Message, ctx["peer"], ctx["error"]))
		}
		return out
	}

	plain := play(func(p *grpcPeer, next func() ClientConnectionPoolConfig) { p.outboundLiveProvider = next })
	require.NotEmpty(t, plain.warnings, "the sequence must exercise the warning")

	for _, source := range []string{LivePoolSourceObjectConfig, "", "flipr"} {
		t.Run("source "+source, func(t *testing.T) {
			var generation uint64
			got := play(func(p *grpcPeer, next func() ClientConnectionPoolConfig) {
				p.outboundLiveSnapshot = func() LivePoolSnapshot {
					generation++
					return LivePoolSnapshot{Config: next(), Source: source, Generation: generation}
				}
				p.liveRejections = connpool.NewRejectionObserver(p.t.metrics)
			})
			assert.Equal(t, plain.configs, got.configs, "the config in use at every step")
			assert.Equal(t, plain.warnings, got.warnings, "the warnings, once per invalid streak")
		})
	}
}

func TestLivePoolCfg_SnapshotWarningNamesTheRevision(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	tr := NewTransport(Logger(zap.New(core)), Meter(metrics.New().Scope()))
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 1, FileRevision: "v42"})
	p := snapshotTestPeer(tr, baseTestPoolConfig(), pub.provider())

	for range 3 {
		p.livePoolCfg()
	}

	require.Equal(t, 1, logs.Len(), "still once per invalid streak")
	ctx := logs.All()[0].ContextMap()
	assert.Equal(t, "v42", ctx["revision"])
	assert.Equal(t, "10.0.0.1:9000", ctx["peer"])
}

func TestSnapshotProviderOptionsShareOneHook(t *testing.T) {
	legacy := func(string, *ClientConnectionPoolConfig) LiveConnectionPoolProvider { return nil }
	snapshot := func(string, *ClientConnectionPoolConfig) LiveConnectionPoolSnapshotProvider { return nil }

	tests := []struct {
		name         string
		options      []TransportOption
		wantLegacy   bool
		wantSnapshot bool
	}{
		{"neither", nil, false, false},
		{"legacy only", []TransportOption{WithOutboundLiveConnectionPoolProvider(legacy)}, true, false},
		{"snapshot only", []TransportOption{WithOutboundLiveConnectionPoolSnapshotProvider(snapshot)}, false, true},
		{"snapshot after legacy replaces it", []TransportOption{
			WithOutboundLiveConnectionPoolProvider(legacy),
			WithOutboundLiveConnectionPoolSnapshotProvider(snapshot),
		}, false, true},
		{"legacy after snapshot replaces it", []TransportOption{
			WithOutboundLiveConnectionPoolSnapshotProvider(snapshot),
			WithOutboundLiveConnectionPoolProvider(legacy),
		}, true, false},
		{"a nil legacy option clears a snapshot hook", []TransportOption{
			WithOutboundLiveConnectionPoolSnapshotProvider(snapshot),
			WithOutboundLiveConnectionPoolProvider(nil),
		}, false, false},
		{"a nil snapshot option clears a legacy hook", []TransportOption{
			WithOutboundLiveConnectionPoolProvider(legacy),
			WithOutboundLiveConnectionPoolSnapshotProvider(nil),
		}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := newTransportOptions(tt.options)
			assert.Equal(t, tt.wantLegacy, opts.outboundPoolFactory != nil, "legacy factory")
			assert.Equal(t, tt.wantSnapshot, opts.outboundPoolSnapshotFactory != nil, "snapshot factory")
		})
	}

	t.Run("a dialer has one live provider", func(t *testing.T) {
		plain := staticPoolProvider(ClientConnectionPoolConfig{MaxConnections: 3})
		snap := LiveConnectionPoolSnapshotProvider(func() LivePoolSnapshot { return LivePoolSnapshot{} })

		var d dialOptions
		outboundLiveProvider(plain)(&d)
		outboundLiveSnapshotProvider(snap)(&d)
		assert.Nil(t, d.poolConfigProvider)
		assert.NotNil(t, d.poolSnapshotProvider)

		outboundLiveProvider(plain)(&d)
		assert.NotNil(t, d.poolConfigProvider)
		assert.Nil(t, d.poolSnapshotProvider)
	})
}

func TestNewPeer_SnapshotProvider(t *testing.T) {
	t.Run("a snapshot provider counts what the pool refuses", func(t *testing.T) {
		root := metrics.New()
		tr := snapshotTransport(root)
		var pub snapshotPublisher
		pub.publish(LivePoolSnapshot{Config: snapshotGood, Source: LivePoolSourceObjectConfig, Generation: 1})

		p, err := tr.newPeer("127.0.0.1:1", &dialOptions{poolSnapshotProvider: pub.provider()})
		require.NoError(t, err)
		t.Cleanup(func() { p.stop(); p.wait() })

		require.NotNil(t, p.liveRejections)
		assert.True(t, p.hasLiveProvider())
		assert.Equal(t, 9, p.livePoolCfg().MaxConnections)

		pub.publish(LivePoolSnapshot{Config: snapshotBad, Source: LivePoolSourceObjectConfig, Generation: 2})
		for range 5 {
			assert.Equal(t, 9, p.livePoolCfg().MaxConnections, "the pool keeps the previous config")
		}
		assert.EqualValues(t, 1, rejectedCount(t, root), "whatever the pool itself asked for in the meantime")

		pub.publish(LivePoolSnapshot{Config: snapshotGood, Source: LivePoolSourceObjectConfig, Generation: 3})
		assert.Equal(t, 9, p.livePoolCfg().MaxConnections)
		assert.EqualValues(t, 1, rejectedCount(t, root), "a rollback is not a rejection")
	})

	t.Run("a plain provider has nothing to count", func(t *testing.T) {
		root := metrics.New()
		tr := snapshotTransport(root)

		p, err := tr.newPeer("127.0.0.1:1", &dialOptions{poolConfigProvider: staticPoolProvider(snapshotBad)})
		require.NoError(t, err)
		t.Cleanup(func() { p.stop(); p.wait() })

		assert.Nil(t, p.liveRejections)
		assert.Equal(t, tr.baseConnPoolConfig(), p.livePoolCfg(), "an invalid plain overlay is ignored as before")
		assert.Zero(t, rejectedCount(t, root))
	})

	t.Run("a snapshot hook starts the scaling monitor like any live hook", func(t *testing.T) {
		root := metrics.New()
		tr := snapshotTransport(root, WithDynamicConnectionScaling(false))
		var pub snapshotPublisher

		p, err := tr.newPeer("127.0.0.1:1", &dialOptions{poolSnapshotProvider: pub.provider()})
		require.NoError(t, err)
		t.Cleanup(func() { p.stop(); p.wait() })

		assert.True(t, p.hasLiveProvider())
		assert.False(t, p.startupPool.DynamicScalingEnabled)
	})
}

func TestLiveProviderPrecedence_Snapshot(t *testing.T) {
	tr := NewTransport(WithGlobalLiveConnectionPoolProvider(staticPoolProvider(ClientConnectionPoolConfig{MaxConnections: 7})))
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: ClientConnectionPoolConfig{MaxConnections: 11}, Source: LivePoolSourceObjectConfig, Generation: 1})

	snapshotPeer, err := tr.newPeer("127.0.0.1:1", &dialOptions{poolSnapshotProvider: pub.provider()})
	require.NoError(t, err)
	t.Cleanup(func() { snapshotPeer.stop(); snapshotPeer.wait() })
	plainPeer, err := tr.newPeer("127.0.0.2:1", emptyDialOpts)
	require.NoError(t, err)
	t.Cleanup(func() { plainPeer.stop(); plainPeer.wait() })

	assert.Equal(t, 11, snapshotPeer.livePoolCfg().MaxConnections, "the outbound snapshot hook replaces the global hook")
	assert.Equal(t, 7, plainPeer.livePoolCfg().MaxConnections, "an outbound without a hook keeps the global one")
	assert.Nil(t, plainPeer.liveRejections, "and that one is never attributed to a source")
}

func TestBuildOutbound_SnapshotFactory(t *testing.T) {
	type attrs map[string]interface{}

	type factoryCall struct {
		outbound string
		yamlMax  int
		yamlNil  bool
	}
	var mu sync.Mutex
	var calls []factoryCall
	var pub snapshotPublisher
	pub.publish(LivePoolSnapshot{Config: ClientConnectionPoolConfig{MaxConnections: 11}, Source: LivePoolSourceObjectConfig, Generation: 1})
	factory := func(outbound string, yaml *ClientConnectionPoolConfig) LiveConnectionPoolSnapshotProvider {
		mu.Lock()
		defer mu.Unlock()
		c := factoryCall{outbound: outbound, yamlNil: yaml == nil}
		if yaml != nil {
			c.yamlMax = yaml.MaxConnections
		}
		calls = append(calls, c)
		if outbound == "tuned" {
			return pub.provider()
		}
		return nil
	}

	configurator := yarpcconfig.New()
	require.NoError(t, configurator.RegisterTransport(TransportSpec(
		WithOutboundLiveConnectionPoolSnapshotProvider(factory),
		WithGlobalLiveConnectionPoolProvider(staticPoolProvider(ClientConnectionPoolConfig{MaxConnections: 7})),
	)))
	cfg, err := configurator.LoadConfig("foo", attrs{
		"transports": attrs{TransportName: attrs{"clientConnectionPool": attrs{"maxConnections": "5"}}},
		"outbounds": attrs{
			"tuned": attrs{TransportName: attrs{
				"address":              "localhost:54600",
				"clientConnectionPool": attrs{"maxConnections": "9"},
			}},
			"shared": attrs{TransportName: attrs{"address": "localhost:54600"}},
		},
	})
	require.NoError(t, err)

	byName := map[string]factoryCall{}
	for _, c := range calls {
		byName[c.outbound] = c
	}
	require.Contains(t, byName, "tuned")
	require.Contains(t, byName, "shared")
	assert.False(t, byName["tuned"].yamlNil)
	assert.Equal(t, 9, byName["tuned"].yamlMax, "the factory is given the outbound's own YAML block")
	assert.True(t, byName["shared"].yamlNil)

	choose := func(name string) *grpcPeer {
		t.Helper()
		out, ok := cfg.Outbounds[name].Unary.(*Outbound)
		require.True(t, ok)
		single, ok := out.peerChooser.(*peer.Single)
		require.True(t, ok)
		require.NoError(t, single.Start())
		t.Cleanup(func() { assert.NoError(t, single.Stop()) })
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		chosen, _, err := single.Choose(ctx, &transport.Request{})
		require.NoError(t, err)
		gp, ok := chosen.(*grpcPeer)
		require.True(t, ok)
		return gp
	}
	tuned, shared := choose("tuned"), choose("shared")

	assert.Equal(t, 11, tuned.livePoolCfg().MaxConnections, "the snapshot provider replaces the global hook")
	assert.NotNil(t, tuned.liveRejections)
	assert.Equal(t, 7, shared.livePoolCfg().MaxConnections, "a nil return keeps the global hook")
	assert.Nil(t, shared.liveRejections)
}

func TestLivePoolSourceObjectConfigMatchesTheMetricTag(t *testing.T) {
	assert.Equal(t, connpool.SourceObjectConfig, LivePoolSourceObjectConfig)
}
