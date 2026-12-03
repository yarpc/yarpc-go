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
	"errors"
	"fmt"
	"time"

	"go.uber.org/yarpc/api/transport"
	yarpctls "go.uber.org/yarpc/api/transport/tls"
	"go.uber.org/yarpc/peer/hostport"
	"go.uber.org/yarpc/yarpcconfig"
)

// TransportSpec returns a TransportSpec for the HTTP transport.
//
// See TransportConfig, InboundConfig, and OutboundConfig for details on the
// different configuration parameters supported by this Transport.
//
// Any Transport, Inbound or Outbound option may be passed to this function.
// These options will be applied BEFORE configuration parameters are
// interpreted. This allows configuration parameters to override Option
// provided to TransportSpec.
func TransportSpec(opts ...Option) yarpcconfig.TransportSpec {
	var ts transportSpec
	for _, o := range opts {
		switch opt := o.(type) {
		case TransportOption:
			ts.TransportOptions = append(ts.TransportOptions, opt)
		case InboundOption:
			ts.InboundOptions = append(ts.InboundOptions, opt)
		case OutboundOption:
			ts.OutboundOptions = append(ts.OutboundOptions, opt)
		case DialOption:
			ts.DialOptions = append(ts.DialOptions, opt)
		default:
			panic(fmt.Sprintf("unknown option of type %T: %v", o, o))
		}
	}
	return ts.Spec()
}

// transportSpec holds the configurable parts of the HTTP TransportSpec.
//
// These are usually runtime dependencies that cannot be parsed from
// configuration.
type transportSpec struct {
	TransportOptions []TransportOption
	InboundOptions   []InboundOption
	OutboundOptions  []OutboundOption
	DialOptions      []DialOption
}

func (ts *transportSpec) Spec() yarpcconfig.TransportSpec {
	return yarpcconfig.TransportSpec{
		Name:                TransportName,
		BuildTransport:      ts.buildTransport,
		BuildInbound:        ts.buildInbound,
		BuildUnaryOutbound:  ts.buildUnaryOutbound,
		BuildOnewayOutbound: ts.buildOnewayOutbound,
	}
}

// TransportConfig configures the shared HTTP Transport. This is shared
// between all HTTP outbounds and inbounds of a Dispatcher.
//
//	transports:
//	  http:
//	    keepAlive: 30s
//	    maxIdleConns: 2
//	    maxIdleConnsPerHost: 2
//	    idleConnTimeout: 90s
//	    disableKeepAlives: false
//	    disableCompression: false
//	    responseHeaderTimeout: 0s
//	    connTimeout: 500ms
//	    http2ProbeTimeout: 3s
//	    connBackoff:
//	      exponential:
//	        first: 10ms
//	        max: 30s
//	    clientConnectionPool:
//	      dynamicScalingEnabled: true
//	      maxConcurrentStreams: 100
//	      scaleUpThreshold: 0.7
//	      scaleDownGap: 0.1
//	      minConnections: 1
//	      maxConnections: 50
//	      idleTimeout: 5m
//	      scalingMonitorInterval: 30s
//
// All parameters of TransportConfig are optional. This section may be omitted
// in the transports section.
type TransportConfig struct {
	// Specifies the keep-alive period for all HTTP clients. This field is
	// optional.
	KeepAlive             time.Duration       `config:"keepAlive"`
	MaxIdleConns          int                 `config:"maxIdleConns"`
	MaxIdleConnsPerHost   int                 `config:"maxIdleConnsPerHost"`
	IdleConnTimeout       time.Duration       `config:"idleConnTimeout"`
	DisableKeepAlives     bool                `config:"disableKeepAlives"`
	DisableCompression    bool                `config:"disableCompression"`
	ResponseHeaderTimeout time.Duration       `config:"responseHeaderTimeout"`
	ConnTimeout           time.Duration       `config:"connTimeout"`
	ConnBackoff           yarpcconfig.Backoff `config:"connBackoff"`
	// HTTP2ProbeTimeout is how long an HTTP/2 connection that a request has
	// timed out on may take to answer a PING before it is closed (see the
	// HTTP2ProbeTimeout option). Zero turns the probe off. This field is a
	// pointer because a duration left out of YAML decodes as zero, which would
	// turn the probe off for every service that omits the field. When omitted,
	// the programmatic option is kept, or the default (3s).
	HTTP2ProbeTimeout *time.Duration `config:"http2ProbeTimeout"`
	// ClientConnectionPool configures the per-peer HTTP/2 connection pool
	// of outbounds that use HTTP/2 (see UseHTTP2), which scales the number
	// of connections to a peer with load instead of multiplexing every
	// request onto a single connection.
	ClientConnectionPool ClientConnectionPoolConfig `config:"clientConnectionPool"`
}

func (ts *transportSpec) buildTransport(tc *TransportConfig, k *yarpcconfig.Kit) (transport.Transport, error) {
	options := newTransportOptions()

	for _, opt := range ts.TransportOptions {
		opt(&options)
	}

	if options.serviceName == "" {
		options.serviceName = k.ServiceName()
	}
	if tc.KeepAlive > 0 {
		options.keepAlive = tc.KeepAlive
	}
	if tc.MaxIdleConns > 0 {
		options.maxIdleConns = tc.MaxIdleConns
	}
	if tc.MaxIdleConnsPerHost > 0 {
		options.maxIdleConnsPerHost = tc.MaxIdleConnsPerHost
	}
	if tc.IdleConnTimeout > 0 {
		options.idleConnTimeout = tc.IdleConnTimeout
	}
	if tc.DisableKeepAlives {
		options.disableKeepAlives = true
	}
	if tc.DisableCompression {
		options.disableCompression = true
	}
	if tc.ResponseHeaderTimeout > 0 {
		options.responseHeaderTimeout = tc.ResponseHeaderTimeout
	}
	if tc.ConnTimeout > 0 {
		options.connTimeout = tc.ConnTimeout
	}
	if tc.HTTP2ProbeTimeout != nil {
		options.h2ProbeTimeout = *tc.HTTP2ProbeTimeout
	}

	// Connection pool options: only set values are applied, so that
	// programmatic TransportOption defaults set by the caller are not
	// silently overridden by the zero value of an omitted YAML field.
	cp := tc.ClientConnectionPool
	if err := validateClientConnectionPoolConfig(cp); err != nil {
		return nil, err
	}
	// A set DynamicScalingEnabled overrides WithDynamicConnectionScaling. An
	// omitted field leaves that option, or the default (enabled), in place.
	override := cp.override()
	options.connPool = options.connPool.Apply(&override)
	if err := options.connPool.Validate(); err != nil {
		return nil, err
	}

	strategy, err := tc.ConnBackoff.Strategy()
	if err != nil {
		return nil, err
	}
	options.connBackoffStrategy = strategy

	return options.newTransport(), nil
}

// InboundConfig configures an HTTP inbound.
//
//	inbounds:
//	  http:
//	    address: ":80"
//	    grabHeaders:
//	      - x-foo
//	      - x-bar
//	    canonicalizeHeaderKeys: true
//	    headerCaseMapping:
//	      x-foo:
//	        - X-Foo
//	      x-bar:
//	        - X-Bar
//	        - X-BAR
//	    headerPreallocation: scan
//	    shutdownTimeout: 5s
//	    readHeaderTimeout: 5s
//	    readTimeout: 10s
//	    writeTimeout: 10s
//	    idleTimeout: 60s
type InboundConfig struct {
	// Address to listen on. This field is required.
	Address string `config:"address,interpolate"`
	// The additional headers, starting with x, that should be
	// propagated to handlers. This field is optional.
	GrabHeaders []string `config:"grabHeaders"`
	// ReadHeaderTimeout value set on the http.Server
	ReadHeaderTimeout *time.Duration `config:"readHeaderTimeout"`
	// ReadTimeout value set on the http.Server
	ReadTimeout *time.Duration `config:"readTimeout"`
	// WriteTimeout value set on the http.Server
	WriteTimeout *time.Duration `config:"writeTimeout"`
	// IdleTimeout value set on the http.Server
	IdleTimeout *time.Duration `config:"idleTimeout"`
	// The maximum amount of time to wait for the inbound to shutdown.
	ShutdownTimeout *time.Duration `config:"shutdownTimeout"`
	// TLS configuration of the inbound.
	TLSConfig TLSConfig `config:"tls"`
	// DisableHTTP2 configure to reject http2 requests.
	DisableHTTP2 bool `config:"disableHTTP2"`
	// CanonicalizeHeaderKeys enables overriding original header items with
	// canonicalized (lowercase) keys. When set, this takes precedence over
	// HeaderCaseMapping and the mapping will not take effect.
	CanonicalizeHeaderKeys bool `config:"canonicalizeHeaderKeys"`
	// HeaderCaseMapping specifies a mapping from canonicalized (lowercase)
	// header keys to one or more original casings. This restores key casings
	// that may be lost due to differences in (e.g., TChannel to HTTP/2).
	// Keys must be lowercase. Values are the desired original casings.
	// Ignored if CanonicalizeHeaderKeys is true.
	HeaderCaseMapping map[string][]string `config:"headerCaseMapping"`
	// HeaderPreallocation controls how inbound transport header maps are
	// preallocated. Supported values are "unfiltered" (default), "scan", and
	// "disabled".
	HeaderPreallocation *HeaderPreallocationStrategy `config:"headerPreallocation"`
}

// TLSConfig specifies the TLS configuration of the HTTP inbound.
type TLSConfig struct {
	// Mode when set to Permissive or Enforced enables TLS inbound and
	// TLS configuration must be passed as an inbound option.
	Mode yarpctls.Mode `config:"mode,interpolate"`
}

func (ts *transportSpec) buildInbound(ic *InboundConfig, t transport.Transport, k *yarpcconfig.Kit) (transport.Inbound, error) {
	if ic.Address == "" {
		return nil, fmt.Errorf("inbound address is required")
	}

	// TLS mode provided in the inbound options takes higher precedence than
	// the TLS mode passed in YAML config.
	inboundOptions := append([]InboundOption{InboundTLSMode(ic.TLSConfig.Mode)}, ts.InboundOptions...)
	if len(ic.GrabHeaders) > 0 {
		inboundOptions = append(inboundOptions, GrabHeaders(ic.GrabHeaders...))
	}

	if ic.ShutdownTimeout != nil {
		if *ic.ShutdownTimeout < 0 {
			return nil, fmt.Errorf("shutdownTimeout must not be negative, got: %q", ic.ShutdownTimeout)
		}
		inboundOptions = append(inboundOptions, ShutdownTimeout(*ic.ShutdownTimeout))
	}

	if ic.ReadHeaderTimeout != nil {
		if *ic.ReadHeaderTimeout < 0 {
			return nil, fmt.Errorf("readHeaderTimeout must not be negative, got: %q", ic.ReadHeaderTimeout)
		}
		inboundOptions = append(inboundOptions, ReadHeaderTimeout(*ic.ReadHeaderTimeout))
	}

	if ic.ReadTimeout != nil {
		if *ic.ReadTimeout < 0 {
			return nil, fmt.Errorf("readTimeout must not be negative, got: %q", ic.ReadTimeout)
		}
		inboundOptions = append(inboundOptions, ReadTimeout(*ic.ReadTimeout))
	}

	if ic.WriteTimeout != nil {
		if *ic.WriteTimeout < 0 {
			return nil, fmt.Errorf("writeTimeout must not be negative, got: %q", ic.WriteTimeout)
		}
		inboundOptions = append(inboundOptions, WriteTimeout(*ic.WriteTimeout))
	}

	if ic.IdleTimeout != nil {
		if *ic.IdleTimeout < 0 {
			return nil, fmt.Errorf("idleTimeout must not be negative, got: %q", ic.IdleTimeout)
		}
		inboundOptions = append(inboundOptions, IdleTimeout(*ic.IdleTimeout))
	}

	logger := t.(*Transport).logger
	if ic.CanonicalizeHeaderKeys {
		inboundOptions = append(inboundOptions, EnableOverrideOriginalItemWithCanonicalizedKey())
		if len(ic.HeaderCaseMapping) > 0 {
			logger.Warn("both canonicalizeHeaderKeys and headerCaseMapping are set; canonicalizeHeaderKeys takes precedence, headerCaseMapping will not take effect")
		}
	} else if ic.HeaderCaseMapping != nil {
		if len(ic.HeaderCaseMapping) == 0 {
			logger.Warn("headerCaseMapping is set but empty, mapping will only inject lowercase versions of header keys")
		} else {
			inboundOptions = append(inboundOptions, HeaderCaseMapping(ic.HeaderCaseMapping))
		}
	}

	if ic.HeaderPreallocation != nil {
		if !ic.HeaderPreallocation.valid() {
			return nil, fmt.Errorf(
				"headerPreallocation must be one of unfiltered, scan, or disabled, got %q",
				*ic.HeaderPreallocation,
			)
		}
		inboundOptions = append(
			inboundOptions,
			InboundHeaderPreallocation(*ic.HeaderPreallocation),
		)
	}

	inboundOptions = append(inboundOptions, DisableHTTP2(ic.DisableHTTP2))

	return t.(*Transport).NewInbound(ic.Address, inboundOptions...), nil
}

// OutboundConfig configures an HTTP outbound.
//
//	outbounds:
//	  keyvalueservice:
//	    http:
//	      url: "http://127.0.0.1:80/"
//
// The HTTP outbound supports both, Unary and Oneway transport types. To use
// it for only one of these, nest the section inside a "unary" or "onewy"
// section.
//
//	outbounds:
//	  keyvalueservice:
//	    unary:
//	      http:
//	        url: "http://127.0.0.1:80/"
//
// An HTTP outbound can also configure a peer list.
// In this case, there can still be a "url" and it serves as a template for the
// HTTP client, expressing whether to use "http:" or "https:" and what path to
// use. The address gets replaced with peers from the peer list.
//
//	outbounds:
//	  keyvalueservice:
//	    unary:
//	      http:
//	        url: "https://address/rpc"
//	        round-robin:
//	          peers:
//	            - 127.0.0.1:8080
//	            - 127.0.0.1:8081
type OutboundConfig struct {
	yarpcconfig.PeerChooser

	// URL to which requests will be sent for this outbound. This field is
	// required.
	URL string `config:"url,interpolate"`
	// HTTP headers that will be added to all requests made through this
	// outbound.
	//
	//  http:
	//    url: "http://localhost:8080/yarpc"
	//    addHeaders:
	//      X-Caller: myserice
	//      X-Token: foo
	AddHeaders map[string]string `config:"addHeaders"`
	// TLS config enables TLS outbound.
	//
	//  http:
	//    url: "http://localhost:8080/yarpc"
	//    tls:
	//      mode: enforced
	//      spiffe-ids:
	//        - destination-id
	TLS OutboundTLSConfig `config:"tls"`
	// ClientConnectionPool optionally overrides the transport-wide
	// clientConnectionPool for this outbound. Zero-value fields inherit the
	// transport config. An outbound with this override gets its own
	// isolated peer, so the override applies even when another outbound dials
	// the same address. It only affects outbounds that use HTTP/2 (see UseHTTP2).
	//
	//  http:
	//    url: "http://localhost:8080/yarpc"
	//    clientConnectionPool:
	//      minConnections: 20
	ClientConnectionPool *ClientConnectionPoolConfig `config:"clientConnectionPool"`
}

// OutboundTLSConfig configures TLS for the HTTP outbound.
type OutboundTLSConfig struct {
	// Mode when set to Enforced enables outbound TLS.
	// Note: outbound TLS configuration provider must be given as an option
	// which is used for fetching client tls.Config.
	Mode yarpctls.Mode `config:"mode,interpolate"`
	// SpiffeIDs is list of accepted server spiffe IDs. This cannot be empty
	// list.
	SpiffeIDs []string `config:"spiffe-ids"`
}

func (o OutboundTLSConfig) options(provider yarpctls.OutboundTLSConfigProvider) ([]OutboundOption, error) {
	if o.Mode == yarpctls.Disabled {
		return nil, nil
	}

	if o.Mode == yarpctls.Permissive {
		return nil, errors.New("outbound does not support permissive TLS mode")
	}

	if provider == nil {
		return nil, errors.New("outbound TLS enforced but outbound TLS config provider is nil")
	}

	config, err := provider.ClientTLSConfig(o.SpiffeIDs)
	if err != nil {
		return nil, err
	}

	return []OutboundOption{OutboundTLSConfiguration(config)}, nil
}

func (ts *transportSpec) buildOutbound(oc *OutboundConfig, t transport.Transport, k *yarpcconfig.Kit) (*Outbound, error) {
	x := t.(*Transport)

	opts := []OutboundOption{OutboundDestinationServiceName(k.OutboundServiceName())}
	opts = append(opts, ts.OutboundOptions...)
	if len(oc.AddHeaders) > 0 {
		for k, v := range oc.AddHeaders {
			opts = append(opts, AddHeader(k, v))
		}
	}

	option, err := oc.TLS.options(x.ouboundTLSConfigProvider)
	if err != nil {
		return nil, err
	}
	opts = append(option, opts...)

	// Peer options: the outbound's own pool override first, then any
	// DialOptions given to TransportSpec (so those win), then the live
	// provider for this outbound.
	var dialOpts []DialOption
	hasLiveProvider := false
	if oc.ClientConnectionPool != nil {
		if err := validateClientConnectionPoolConfig(*oc.ClientConnectionPool); err != nil {
			return nil, err
		}
		dialOpts = append(dialOpts, OutboundConnectionPool(*oc.ClientConnectionPool))
	}
	dialOpts = append(dialOpts, ts.DialOptions...)
	if f := x.h2OutboundPoolFactory; f != nil {
		if p := f(k.OutboundKey(), oc.ClientConnectionPool); p != nil {
			dialOpts = append(dialOpts, outboundLiveProvider(p))
			hasLiveProvider = true
		}
	}
	// Connection isolation stays opt-in (IsolateConnectionsPerOutbound). An
	// outbound with its own pool override or live provider is isolated
	// regardless, otherwise its settings would land on a peer shared with
	// other outbounds to the same address. The dialer is shared by this
	// client's unary and oneway outbounds.
	isolate := x.isolateOutboundConnections || oc.ClientConnectionPool != nil || hasLiveProvider
	peerTransport := x.configuredOutboundPeerTransport(k.OutboundKey(), isolate, dialOpts...)
	if oc.ClientConnectionPool != nil {
		// Validate the pool the peer will actually use: outbound fields
		// overlaid on the transport config, including fields the outbound
		// left unset.
		if _, err := x.resolveH2PoolConfig(peerTransport.(*Dialer).options); err != nil {
			return nil, err
		}
	}

	// Special case where the URL implies the single peer.
	if oc.Empty() {
		return x.newSingleOutbound(oc.URL, peerTransport, opts...), nil
	}

	chooser, err := oc.BuildPeerChooser(peerTransport, hostport.Identify, k)
	if err != nil {
		return nil, fmt.Errorf("cannot configure peer chooser for HTTP outbound: %v", err)
	}

	if oc.URL != "" {
		opts = append(opts, URLTemplate(oc.URL))
	}
	return x.NewOutbound(chooser, opts...), nil
}

func (ts *transportSpec) buildUnaryOutbound(oc *OutboundConfig, t transport.Transport, k *yarpcconfig.Kit) (transport.UnaryOutbound, error) {
	return ts.buildOutbound(oc, t, k)
}

func (ts *transportSpec) buildOnewayOutbound(oc *OutboundConfig, t transport.Transport, k *yarpcconfig.Kit) (transport.OnewayOutbound, error) {
	return ts.buildOutbound(oc, t, k)
}
