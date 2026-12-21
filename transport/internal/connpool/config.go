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
	"fmt"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Override is a partial Config: fields left at their zero value mean "no
// opinion" and keep whatever Config the override is applied to. It is the
// transport-agnostic shape of a YAML clientConnectionPool block or of a live
// provider's return value; transports convert their public config types
// into it.
type Override struct {
	// DynamicScalingEnabled replaces Config.DynamicScalingEnabled when
	// non-nil. A pointer is needed because a plain bool left out of YAML
	// decodes as false and would turn scaling off for everyone that omits
	// the field.
	DynamicScalingEnabled  *bool
	MaxConcurrentStreams   int32
	ScaleUpThreshold       float64
	ScaleDownGap           float64
	MinConnections         int
	MaxConnections         int
	IdleTimeout            time.Duration
	ScalingMonitorInterval time.Duration
}

// Apply overlays the set fields of override onto c and returns the result.
// A nil override returns c unchanged. The result is not validated; see
// Validate.
func (c Config) Apply(override *Override) Config {
	if override == nil {
		return c
	}
	cfg := c
	if override.DynamicScalingEnabled != nil {
		cfg.DynamicScalingEnabled = *override.DynamicScalingEnabled
	}
	if override.MaxConcurrentStreams > 0 {
		cfg.MaxConcurrentStreams = override.MaxConcurrentStreams
	}
	if override.ScaleUpThreshold > 0 {
		cfg.ScaleUpThreshold = override.ScaleUpThreshold
	}
	if override.ScaleDownGap > 0 {
		cfg.ScaleDownGap = override.ScaleDownGap
	}
	if override.MinConnections > 0 {
		cfg.MinConnections = override.MinConnections
	}
	if override.MaxConnections > 0 {
		cfg.MaxConnections = override.MaxConnections
	}
	if override.IdleTimeout > 0 {
		cfg.IdleTimeout = override.IdleTimeout
	}
	if override.ScalingMonitorInterval > 0 {
		cfg.ScalingMonitorInterval = override.ScalingMonitorInterval
	}
	return cfg
}

// Validate checks a fully resolved Config: every field the scaler divides
// by or compares against must be usable. Error messages use the
// clientConnectionPool.* names that the YAML configuration exposes.
func (c Config) Validate() error {
	if c.MinConnections < 0 {
		return fmt.Errorf("clientConnectionPool.minConnections must be non-negative, got %d", c.MinConnections)
	}
	if c.MaxConnections < c.MinConnections {
		return fmt.Errorf("clientConnectionPool.maxConnections (%d) must be >= minConnections (%d)", c.MaxConnections, c.MinConnections)
	}
	if c.MaxConcurrentStreams < 1 {
		return fmt.Errorf("clientConnectionPool.maxConcurrentStreams must be at least 1, got %d", c.MaxConcurrentStreams)
	}
	if c.ScaleUpThreshold <= 0 || c.ScaleUpThreshold > 1 {
		return fmt.Errorf("clientConnectionPool.scaleUpThreshold must be in (0, 1], got %v", c.ScaleUpThreshold)
	}
	if c.ScaleUpThreshold-c.ScaleDownGap <= 0 {
		return fmt.Errorf("clientConnectionPool.scaleUpThreshold (%.2f) minus scaleDownGap (%.2f) must be > 0",
			c.ScaleUpThreshold, c.ScaleDownGap)
	}
	if c.IdleTimeout < 0 {
		return fmt.Errorf("clientConnectionPool.idleTimeout must be non-negative, got %v", c.IdleTimeout)
	}
	return nil
}

// Validate checks an Override on its own, before it is applied to a base
// Config: zero values are allowed (they mean "inherit"), but set values must
// be in range. Cross-field constraints that depend on the base config are
// checked by Config.Validate on the resolved result.
func (o Override) Validate() error {
	if o.MinConnections < 0 {
		return fmt.Errorf("clientConnectionPool.minConnections must be non-negative, got %d", o.MinConnections)
	}
	if o.MaxConnections < 0 {
		return fmt.Errorf("clientConnectionPool.maxConnections must be non-negative, got %d", o.MaxConnections)
	}
	if o.MaxConnections > 0 && o.MinConnections > o.MaxConnections {
		return fmt.Errorf("clientConnectionPool.maxConnections (%d) must be >= minConnections (%d)", o.MaxConnections, o.MinConnections)
	}
	if o.MaxConcurrentStreams < 0 {
		return fmt.Errorf("clientConnectionPool.maxConcurrentStreams must be non-negative, got %d", o.MaxConcurrentStreams)
	}
	if o.ScaleUpThreshold < 0 || o.ScaleUpThreshold > 1 {
		return fmt.Errorf("clientConnectionPool.scaleUpThreshold must be in [0, 1], got %v", o.ScaleUpThreshold)
	}
	if o.ScaleDownGap < 0 || o.ScaleDownGap >= 1 {
		return fmt.Errorf("clientConnectionPool.scaleDownGap must be in [0, 1), got %v", o.ScaleDownGap)
	}
	if o.IdleTimeout < 0 {
		return fmt.Errorf("clientConnectionPool.idleTimeout must be non-negative, got %v", o.IdleTimeout)
	}
	if o.ScalingMonitorInterval < 0 {
		return fmt.Errorf("clientConnectionPool.scalingMonitorInterval must be non-negative, got %v", o.ScalingMonitorInterval)
	}
	return nil
}

// ConfigResolver resolves the Config a Pool should use at each scaling decision:
// a startup snapshot, overlaid by a live provider when one is set. Its Get
// method is meant to be passed as the Pool's Config function.
//
// A live overlay that resolves to an invalid Config is dropped and the last
// valid snapshot is used instead. The whole Config struct is swapped, so the
// scaler never sees a torn mix of old and new fields.
type ConfigResolver struct {
	startup  Config
	provider func() Override

	logger    *zap.Logger
	logPrefix string
	id        string

	// last is the most recent overlay that resolved to a valid Config, with
	// the Config it produced. It starts as the zero overlay and startup, and
	// is replaced only by a valid result. Get returns it directly while the
	// provider keeps returning the same overlay, so the per-RPC call does no
	// Apply, Validate or allocation, and falls back to it when an overlay is
	// invalid.
	last atomic.Pointer[resolvedConfig]
	// invalidWarned limits the invalid-overlay warning to once per invalid
	// streak: Get runs on every RPC scale-up check and monitor tick, so
	// logging each time would flood.
	invalidWarned atomic.Bool

	// snapshot, when set, is used instead of provider. It returns the same
	// kind of overlay together with the publication it came from, which
	// rejections counts. See NewSnapshotConfigResolver. They come after the
	// fields above so that adding them does not move what a plain provider
	// reads on every call.
	snapshot   func() Snapshot
	rejections *RejectionObserver
}

// NewConfigResolver creates a ConfigResolver. provider may be nil, in which case Get
// always returns startup. logger may be nil. logPrefix and id label the
// warning the same way Pool.LogPrefix and Pool.ID label the pool's own logs.
func NewConfigResolver(startup Config, provider func() Override, logger *zap.Logger, logPrefix, id string) *ConfigResolver {
	l := &ConfigResolver{
		startup:   startup,
		provider:  provider,
		logger:    logger,
		logPrefix: logPrefix,
		id:        id,
	}
	l.last.Store(&resolvedConfig{cfg: startup})
	return l
}

// NewSnapshotConfigResolver is NewConfigResolver for a provider that says which
// publication each overlay came from. The overlay is resolved exactly as a
// plain provider's is; additionally rejections is told, once per call, which
// publication was applied or refused. rejections may be nil, and provider may
// be nil, in which case Get always returns startup.
func NewSnapshotConfigResolver(startup Config, provider func() Snapshot, rejections *RejectionObserver, logger *zap.Logger, logPrefix, id string) *ConfigResolver {
	l := NewConfigResolver(startup, nil, logger, logPrefix, id)
	l.snapshot = provider
	l.rejections = rejections
	return l
}

// Startup returns the startup snapshot, before any live overlay.
func (l *ConfigResolver) Startup() Config { return l.startup }

// HasProvider reports whether a live provider is set. A pool with a provider
// needs its scaling monitor even when scaling is off at startup, because the
// provider may turn it on later (or turn it off, in which case the monitor
// winds extra connections down).
func (l *ConfigResolver) HasProvider() bool { return l.provider != nil || l.snapshot != nil }

// Get returns the current Config: the startup snapshot overlaid by the live
// provider, or the last valid snapshot if the overlay is invalid. Safe for
// concurrent use.
//
// The provider is read on every call, so a live change is seen on the next
// one. Only the Apply and Validate work is skipped when the provider returns
// the same overlay as the last valid call.
func (l *ConfigResolver) Get() Config {
	if l.provider == nil {
		if l.snapshot != nil {
			return l.getSnapshot()
		}
		return l.startup
	}
	overlay := l.provider()
	// Fast path, taken on every RPC: the provider's answer has not changed
	// since it last produced a valid Config, so that Config is still current.
	// A change is seen on the very next call.
	last := l.last.Load()
	if last.overlay.equal(overlay) {
		// An overlay that matches the last valid one ends any invalid streak,
		// so the next invalid overlay warns again.
		if l.invalidWarned.Load() {
			l.invalidWarned.Store(false)
		}
		return last.cfg
	}
	cfg, _ := l.resolve(overlay, last, "")
	return cfg
}

// getSnapshot is Get for a snapshot provider: the same resolution, plus a
// report of what became of the publication to the rejection observer. It is
// kept apart from Get so that a plain provider does none of this work.
func (l *ConfigResolver) getSnapshot() Config {
	snap := l.snapshot()
	last := l.last.Load()
	if last.overlay.equal(snap.Override) {
		// A new publication of values already in force is accepted as it
		// stands, without validating it again.
		l.rejections.Observe(snap.Source, snap.Generation, false)
		if l.invalidWarned.Load() {
			l.invalidWarned.Store(false)
		}
		return last.cfg
	}
	cfg, ok := l.resolve(snap.Override, last, snap.Revision)
	l.rejections.Observe(snap.Source, snap.Generation, !ok)
	return cfg
}

// resolve applies an overlay that differs from the last valid one. It returns
// the Config to use and whether the overlay was accepted: an invalid overlay
// is dropped and last's Config kept. revision says which publication the
// overlay came from, when the provider knows, and is only logged.
func (l *ConfigResolver) resolve(overlay Override, last *resolvedConfig, revision string) (Config, bool) {
	next := l.startup.Apply(&overlay)
	if err := next.Validate(); err != nil {
		if l.logger != nil && l.invalidWarned.CompareAndSwap(false, true) {
			l.warnInvalid(revision, err)
		}
		return last.cfg, false
	}
	l.invalidWarned.Store(false)
	// Keep a copy of the flag's value: a provider may hand out the same pointer
	// every call and change what it points at, which would otherwise make the
	// next comparison read the new value on both sides.
	cached := overlay
	if overlay.DynamicScalingEnabled != nil {
		v := *overlay.DynamicScalingEnabled
		cached.DynamicScalingEnabled = &v
	}
	l.last.Store(&resolvedConfig{overlay: cached, cfg: next})
	return next, true
}

// warnInvalid logs the invalid-overlay warning. revision, when there is one,
// says which publication was refused.
func (l *ConfigResolver) warnInvalid(revision string, err error) {
	fields := []zap.Field{zap.String("peer", l.id), zap.Error(err)}
	if revision != "" {
		fields = append(fields, zap.String("revision", revision))
	}
	l.logger.Warn(l.logPrefix+": ignoring invalid live connection pool config", fields...)
}

// resolvedConfig pairs a valid Config with the overlay it was resolved from.
type resolvedConfig struct {
	overlay Override
	cfg     Config
}

// equal reports whether two overlays set the same values. The enabled flag is
// compared by value, since a provider may return a fresh pointer on each call.
func (o Override) equal(other Override) bool {
	if (o.DynamicScalingEnabled == nil) != (other.DynamicScalingEnabled == nil) {
		return false
	}
	if o.DynamicScalingEnabled != nil && *o.DynamicScalingEnabled != *other.DynamicScalingEnabled {
		return false
	}
	return o.MaxConcurrentStreams == other.MaxConcurrentStreams &&
		o.ScaleUpThreshold == other.ScaleUpThreshold &&
		o.ScaleDownGap == other.ScaleDownGap &&
		o.MinConnections == other.MinConnections &&
		o.MaxConnections == other.MaxConnections &&
		o.IdleTimeout == other.IdleTimeout &&
		o.ScalingMonitorInterval == other.ScalingMonitorInterval
}
