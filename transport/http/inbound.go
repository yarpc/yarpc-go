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
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/opentracing/opentracing-go"
	"go.uber.org/net/metrics"
	"go.uber.org/yarpc/api/transport"
	yarpctls "go.uber.org/yarpc/api/transport/tls"
	"go.uber.org/yarpc/api/x/introspection"
	intnet "go.uber.org/yarpc/internal/net"
	intneth2 "go.uber.org/yarpc/internal/net/http2"
	"go.uber.org/yarpc/pkg/lifecycle"
	"go.uber.org/yarpc/transport/internal/tls/muxlistener"
	"go.uber.org/yarpc/yarpcerrors"
	"go.uber.org/zap"
)

const (
	// We want a value that's around 5 seconds, but slightly higher than how
	// long a successful HTTP shutdown can take.
	// There's a specific path in the HTTP shutdown path that can take 5 seconds:
	// https://golang.org/src/net/http/server.go?s=83923:83977#L2710
	// This avoids timeouts in shutdown caused by new idle connections, without
	// making the timeout too large.
	defaultShutdownTimeout = 6 * time.Second
)

// InboundOption customizes the behavior of an HTTP Inbound constructed with
// NewInbound.
type InboundOption func(*Inbound)

func (InboundOption) httpOption() {}

// HeaderPreallocationStrategy controls how an HTTP inbound sizes the
// transport header maps built for each request.
type HeaderPreallocationStrategy string

const (
	// HeaderPreallocationUnfiltered uses the unfiltered number of HTTP headers
	// remaining after YARPC system headers are removed. This is the default.
	HeaderPreallocationUnfiltered HeaderPreallocationStrategy = "unfiltered"

	// HeaderPreallocationScan scans the remaining HTTP headers and preallocates
	// for header forms that YARPC will propagate. Duplicate raw and prefixed
	// forms may cause a small overestimate.
	HeaderPreallocationScan HeaderPreallocationStrategy = "scan"

	// HeaderPreallocationDisabled disables inbound transport header
	// preallocation. Header maps are allocated lazily when first populated.
	HeaderPreallocationDisabled HeaderPreallocationStrategy = "disabled"
)

func (s HeaderPreallocationStrategy) valid() bool {
	switch s {
	case HeaderPreallocationUnfiltered, HeaderPreallocationScan, HeaderPreallocationDisabled:
		return true
	default:
		return false
	}
}

// Mux specifies that the HTTP server should make the YARPC endpoint available
// under the given pattern on the given ServeMux. By default, the YARPC
// service is made available on all paths of the HTTP server. By specifying a
// ServeMux, users can narrow the endpoints under which the YARPC service is
// available and offer their own non-YARPC endpoints.
func Mux(pattern string, mux *http.ServeMux) InboundOption {
	return func(i *Inbound) {
		i.mux = mux
		i.muxPattern = pattern
	}
}

// Interceptor specifies a function which can wrap the YARPC handler. If
// provided, this function will be called with an http.Handler which will
// route requests through YARPC. The http.Handler returned by this function
// may delegate requests to the provided YARPC handler to route them through
// YARPC.
// Interceptors are applied in LIFO order, leading to an earlier interceptor's
// handler being executed before latter interceptor handlers
func Interceptor(interceptor func(yarpcHandler http.Handler) http.Handler) InboundOption {
	return func(i *Inbound) {
		i.interceptors = append(i.interceptors, interceptor)
	}
}

// GrabHeaders specifies additional headers that are not prefixed with
// ApplicationHeaderPrefix that should be propagated to the caller.
//
// All headers given must begin with x- or X- or the Inbound that the
// returned option is passed to will return an error when Start is called.
//
// Headers specified with GrabHeaders are case-insensitive.
// https://www.w3.org/Protocols/rfc2616/rfc2616-sec4.html#sec4.2
func GrabHeaders(headers ...string) InboundOption {
	return func(i *Inbound) {
		for _, header := range headers {
			i.grabHeaders[strings.ToLower(header)] = struct{}{}
		}
	}
}

// ShutdownTimeout specifies the maximum duration the inbound should wait for
// closing idle connections, and pending calls to complete.
//
// Set to 0 to wait for a complete drain.
//
// Defaults to 5 seconds.
func ShutdownTimeout(timeout time.Duration) InboundOption {
	return func(i *Inbound) {
		i.shutdownTimeout = timeout
	}
}

// InboundTLSConfiguration returns an InboundOption that provides the TLS
// confiugration used for setting up TLS inbound.
func InboundTLSConfiguration(tlsConfig *tls.Config) InboundOption {
	return func(i *Inbound) {
		i.tlsConfig = tlsConfig
	}
}

// InboundTLSMode returns an InboundOption that sets inbound TLS mode.
// It must be noted that TLS configuration must be passed separately using inbound
// option InboundTLSConfiguration.
func InboundTLSMode(mode yarpctls.Mode) InboundOption {
	return func(i *Inbound) {
		i.tlsMode = mode
	}
}

// DisableHTTP2 returns an InboundOption that disables HTTP/2 support.
func DisableHTTP2(flag bool) InboundOption {
	return func(i *Inbound) {
		i.disableHTTP2 = flag
	}
}

// DisableHTTP2ShutdownHelper returns an InboundOption that disables the HTTP/2
// shutdown helper.
// The helper is only enabled if HTTP/2 is supported.
func DisableHTTP2ShutdownHelper(flag bool) InboundOption {
	return func(i *Inbound) {
		i.disableHTTP2ShutdownHelper = flag
	}
}

// EnableOverrideOriginalItemWithCanonicalizedKey returns an InboundOption that enables overrideOriginalItemWithCanonicalizedKey
func EnableOverrideOriginalItemWithCanonicalizedKey() InboundOption {
	return func(i *Inbound) {
		i.overrideOriginalItemWithCanonicalizedKey = true
	}
}

// HeaderCaseMapping returns an InboundOption that sets a mapping from
// canonicalized (lowercase) header keys to one or more original casings
// (e.g. the casings used by TChannel). When set, this mapping is applied to
// the originalItems of incoming request headers, inserting the value under
// every mapped key variant to restore original key casings that may be lost
// during transport migration from TChannel to HTTP/2.
//
// Keys must be lowercase. Values are the desired original casings.
// Example: map[string][]string{"key-one": {"keY-one", "Key-One"}}
func HeaderCaseMapping(mapping map[string][]string) InboundOption {
	return func(i *Inbound) {
		i.headerCaseMapping = mapping
	}
}

// InboundHeaderPreallocation returns an InboundOption that controls how the
// inbound sizes the two transport header maps built for each request.
//
// HeaderPreallocationUnfiltered preserves the default behavior and uses the
// number of HTTP headers remaining after YARPC system headers are removed.
// HeaderPreallocationScan performs an additional scan to count header forms
// that YARPC will propagate. Duplicate raw and prefixed forms may cause a small
// overestimate. HeaderPreallocationDisabled skips preallocation.
func InboundHeaderPreallocation(strategy HeaderPreallocationStrategy) InboundOption {
	return func(i *Inbound) {
		i.headerPreallocationStrategy = strategy
	}
}

// ReadHeaderTimeout returns an InboundOption that sets the http.Server ReadHeaderTimeout
func ReadHeaderTimeout(timeout time.Duration) InboundOption {
	return func(i *Inbound) {
		i.server.ReadHeaderTimeout = timeout
	}
}

// ReadTimeout returns an InboundOption that sets the http.Server ReadTimeout
//
// If IdleTimeout is zero, ReadTimeout is also the idle timeout of HTTP/2
// connections, and drives the graceful idle close of prior-knowledge h2c
// connections described in IdleTimeout.
func ReadTimeout(timeout time.Duration) InboundOption {
	return func(i *Inbound) {
		i.server.ReadTimeout = timeout
	}
}

// WriteTimeout returns an InboundOption that sets the http.Server WriteTimeout
func WriteTimeout(timeout time.Duration) InboundOption {
	return func(i *Inbound) {
		i.server.WriteTimeout = timeout
	}
}

// IdleTimeout returns an InboundOption that sets the http.Server IdleTimeout
//
// It is also the idle timeout of HTTP/2 connections; if it is zero,
// ReadTimeout is used instead. When HTTP/2 and the HTTP/2 shutdown helper are
// enabled (the default) and the TLS mode is Disabled, the inbound closes
// prior-knowledge h2c connections that have had no open stream for that long
// itself, instead of net/http's HTTP/2 server: it writes a GOAWAY and a PING,
// waits up to 1 second for the client's PING ACK, then hands the connection
// over to the HTTP/2 server, which writes the final GOAWAY and closes the
// connection once its streams finish. HTTP2IdleCloseTimeout bounds this close.
// TLS connections keep net/http's own idle close.
func IdleTimeout(timeout time.Duration) InboundOption {
	return func(i *Inbound) {
		i.server.IdleTimeout = timeout
	}
}

// HTTP2IdleCloseTimeout returns an InboundOption that bounds how long a
// graceful idle close of a prior-knowledge h2c connection waits to hand off
// shutdown to the HTTP/2 server (including writing the first GOAWAY and
// waiting for the PING ACK or a frame boundary). Once timeout elapses without
// a handoff (for example, the client stalls inside a frame, sends a single
// very large frame slower than timeout without acknowledging the PING, or
// stops reading so the socket writer blocks), the inbound stops reading, makes
// a best-effort time-bounded write of any owed GOAWAY frames, and closes the
// connection even if a stream is still open. In a hard close, the final GOAWAY
// may not reach a peer that has stopped reading. Below 1 second, it
// hard-closes a connection whose client does not acknowledge the PING before
// the inbound falls back to injecting the GOAWAY at the next frame boundary.
// With a Meter, the transport counts idle closes in
// http2_inbound_idle_closes_total, and hard closes in
// http2_inbound_idle_hard_closes_total.
//
// Only applies when the HTTP/2 shutdown helper is enabled and IdleTimeout (or
// ReadTimeout) is positive. Once Stop begins, ShutdownTimeout bounds the
// connections that are not closing once idle already. Non-positive values use
// the default of 5 seconds. If ReadTimeout is set and shorter, it bounds
// stalled request bodies earlier.
func HTTP2IdleCloseTimeout(timeout time.Duration) InboundOption {
	return func(i *Inbound) {
		i.http2IdleCloseTimeout = timeout
	}
}

// NewInbound builds a new HTTP inbound that listens on the given address and
// sharing this transport.
func (t *Transport) NewInbound(addr string, opts ...InboundOption) *Inbound {
	i := &Inbound{
		once:                        lifecycle.NewOnce(),
		addr:                        addr,
		shutdownTimeout:             defaultShutdownTimeout,
		tracer:                      t.tracer,
		logger:                      t.logger,
		transport:                   t,
		grabHeaders:                 make(map[string]struct{}),
		bothResponseError:           true,
		disableHTTP2:                false,
		disableHTTP2ShutdownHelper:  false,
		headerPreallocationStrategy: HeaderPreallocationUnfiltered,
	}
	server := &http.Server{
		Addr: i.addr,
	}
	i.server = intnet.NewHTTPServer(server)

	for _, opt := range opts {
		opt(i)
	}
	return i
}

// Inbound receives YARPC requests using an HTTP server. It may be constructed
// using the NewInbound method on the Transport.
type Inbound struct {
	addr                  string
	mux                   *http.ServeMux
	muxPattern            string
	server                *intnet.HTTPServer
	shutdownHelper        intneth2.ShutdownHelper // nil = no shutdown helper
	shutdownTimeout       time.Duration
	http2IdleCloseTimeout time.Duration
	router                transport.Router
	tracer                opentracing.Tracer
	logger                *zap.Logger
	transport             *Transport
	grabHeaders           map[string]struct{}
	interceptors          []func(http.Handler) http.Handler

	once *lifecycle.Once

	// should only be false in testing
	bothResponseError bool

	tlsConfig *tls.Config
	tlsMode   yarpctls.Mode

	disableHTTP2                             bool
	disableHTTP2ShutdownHelper               bool
	overrideOriginalItemWithCanonicalizedKey bool
	headerCaseMapping                        map[string][]string
	headerPreallocationStrategy              HeaderPreallocationStrategy
}

// Tracer configures a tracer on this inbound.
func (i *Inbound) Tracer(tracer opentracing.Tracer) *Inbound {
	i.tracer = tracer
	return i
}

// SetRouter configures a router to handle incoming requests.
// This satisfies the transport.Inbound interface, and would be called
// by a dispatcher when it starts.
func (i *Inbound) SetRouter(router transport.Router) {
	i.router = router
}

// Transports returns the inbound's HTTP transport.
func (i *Inbound) Transports() []transport.Transport {
	return []transport.Transport{i.transport}
}

// Start starts the inbound with a given service detail, opening a listening
// socket.
func (i *Inbound) Start() error {
	return i.once.Start(i.start)
}

func (i *Inbound) start() error {
	if i.router == nil {
		return yarpcerrors.Newf(yarpcerrors.CodeInternal, "no router configured for transport inbound")
	}
	if !i.headerPreallocationStrategy.valid() {
		return yarpcerrors.Newf(
			yarpcerrors.CodeInvalidArgument,
			"unknown header preallocation strategy: %q",
			i.headerPreallocationStrategy,
		)
	}
	for header := range i.grabHeaders {
		if !strings.HasPrefix(header, "x-") {
			return yarpcerrors.Newf(yarpcerrors.CodeInvalidArgument, "header %s does not begin with 'x-'", header)
		}
	}

	var duplicateHeaderCounterVec *metrics.CounterVector
	if i.transport.meter != nil {
		counterVec, err := i.transport.meter.CounterVector(metrics.Spec{
			Name: "yarpc_duplicate_headers",
			Help: "Total number of requests with duplicate headers (one with rpc-header- prefix, one without)",
			VarTags: []string{
				"header_name",
				"source",
				"dest",
				"service",
			},
		})
		if err == nil {
			duplicateHeaderCounterVec = counterVec
		}
	}

	var skipSpanSetup bool
	switch i.tracer.(type) {
	case opentracing.NoopTracer, *opentracing.NoopTracer:
		// The built-in no-op tracer discards span setup, so the handler skips it.
		skipSpanSetup = true
	}

	var httpHandler http.Handler = handler{
		router:                                   i.router,
		tracer:                                   i.tracer,
		skipSpanSetup:                            skipSpanSetup,
		transport:                                i.transport,
		grabHeaders:                              i.grabHeaders,
		bothResponseError:                        i.bothResponseError,
		logger:                                   i.logger,
		overrideOriginalItemWithCanonicalizedKey: i.overrideOriginalItemWithCanonicalizedKey,
		headerCaseMapping:                        i.headerCaseMapping,
		headerPreallocationStrategy:              i.headerPreallocationStrategy,
		headerPreallocationGrabHeaders:           newHeaderPreallocationGrabHeaders(i.grabHeaders),
		duplicateHeaderCounterVec:                duplicateHeaderCounterVec,
	}

	// reverse iterating because we want the last from options to wrap the
	// the underlying yarpc http handlers.
	// This way, the first from the option will be the
	// outermost wrapper http.Handler and it will be invoked first during request handling.
	for j := len(i.interceptors) - 1; j >= 0; j-- {
		httpHandler = i.interceptors[j](httpHandler)
	}
	if i.mux != nil {
		i.mux.Handle(i.muxPattern, httpHandler)
		httpHandler = i.mux
	}

	i.server.Handler = httpHandler
	idleTimeout := i.h2cIdleTimeout()
	if i.disableHTTP2 {
		// Cannot enable shutdown helper if HTTP/2 is disabled.
		i.disableHTTP2ShutdownHelper = true
		var protos http.Protocols
		protos.SetHTTP1(true)
		i.server.Protocols = &protos
	} else {
		var protos http.Protocols
		protos.SetHTTP1(true)
		protos.SetHTTP2(true)
		protos.SetUnencryptedHTTP2(true)
		i.server.Protocols = &protos
		if idleTimeout > 0 {
			// The shutdown helper closes idle prior-knowledge h2c connections
			// gracefully with two GOAWAY frames: disable net/http's own
			// single-phase HTTP/2 idle timer while preserving IdleTimeout for
			// HTTP/1.1 connections.
			if err := initHTTP2WithoutIdleClose(i.server.Server); err != nil {
				return err
			}
			connState := i.server.ConnState
			i.server.ConnState = func(conn net.Conn, state http.ConnState) {
				if connState != nil {
					connState(conn, state)
				}
				h2cConnState(conn, state)
			}
		}
	}

	addr := i.addr
	if addr == "" {
		addr = ":http"
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if !i.disableHTTP2ShutdownHelper {
		i.shutdownHelper = intneth2.NewShutdownHelper(
			intneth2.IdleTimeout(idleTimeout),
			intneth2.IdleCloseTimeout(i.http2IdleCloseTimeout),
			intneth2.IdleCloseCounters(i.transport.h2IdleCloses, i.transport.h2IdleHardCloses),
		)
		listener = intneth2.WrapListener(listener, i.shutdownHelper)
	}

	if i.tlsMode != yarpctls.Disabled {
		if i.tlsConfig == nil {
			return errors.New("HTTP TLS enabled but configuration not provided")
		}

		tlsConfig := i.tlsConfig
		if !i.disableHTTP2 {
			// The mux listener terminates TLS with this config, not with
			// http.Server.TLSConfig, so "h2" must be advertised here.
			tlsConfig = withHTTP2ALPN(tlsConfig)
		}

		listener = muxlistener.NewListener(muxlistener.Config{
			Listener:      listener,
			TLSConfig:     tlsConfig,
			ServiceName:   i.transport.serviceName,
			TransportName: TransportName,
			Meter:         i.transport.meter,
			Logger:        i.logger,
			Mode:          i.tlsMode,
		})
	}

	if !i.disableHTTP2 {
		hasReadTimeout := i.server.ReadHeaderTimeout > 0 || i.server.ReadTimeout > 0
		listener = wrapH2Listener(listener, hasReadTimeout)
	}

	if err := i.server.Serve(listener); err != nil {
		return err
	}

	i.addr = i.server.Listener().Addr().String() // in case it changed
	i.logger.Info("started HTTP inbound", zap.String("address", i.addr))
	if len(i.router.Procedures()) == 0 {
		i.logger.Warn("no procedures specified for HTTP inbound")
	}
	return nil
}

// withHTTP2ALPN returns a TLS configuration advertising "h2" over ALPN, always
// ranked below "http/1.1".
//
// Go's TLS server picks the first of its own protocols that the client also
// offers, so whichever of the two is listed first decides the protocol for any
// client offering both. Offering "h2" does not mean a client can speak it over
// TLS: the HTTP/1.1 outbound of this package advertises both yet always speaks
// HTTP/1.1, and answering it in HTTP/2 breaks the connection. Ranking
// "http/1.1" first protects those peers, while clients offering only "h2" still
// match it. Clients using HTTP/2 with prior knowledge send no ALPN at all and
// are handled by tlsPriorKnowledgeConn instead.
//
// An "h2"-first configuration is therefore rewritten rather than honored. The
// relative order of every other protocol is preserved.
func withHTTP2ALPN(config *tls.Config) *tls.Config {
	h2Index := slices.Index(config.NextProtos, http2NextProtoTLS)
	http11Index := slices.Index(config.NextProtos, http11NextProtoTLS)

	// "http/1.1" already outranks "h2", nothing to do.
	if h2Index >= 0 && http11Index >= 0 && http11Index < h2Index {
		return config
	}

	// Clone leaves the caller's config untouched, but it copies the NextProtos
	// slice header, so build a fresh slice rather than appending in place.
	newConfig := config.Clone()

	if h2Index < 0 {
		// "h2" is ours to add, so it goes last and outranks nothing.
		protos := make([]string, 0, len(config.NextProtos)+2)
		protos = append(protos, config.NextProtos...)
		if http11Index < 0 {
			protos = append(protos, http11NextProtoTLS)
		}
		newConfig.NextProtos = append(protos, http2NextProtoTLS)
		return newConfig
	}

	// Move, or add, "http/1.1" immediately before the configured "h2".
	protos := make([]string, 0, len(config.NextProtos)+1)
	for _, proto := range config.NextProtos {
		switch proto {
		case http11NextProtoTLS:
			// Re-inserted below, immediately before "h2".
		case http2NextProtoTLS:
			if !slices.Contains(protos, http11NextProtoTLS) {
				protos = append(protos, http11NextProtoTLS)
			}
			protos = append(protos, proto)
		default:
			protos = append(protos, proto)
		}
	}
	newConfig.NextProtos = protos
	return newConfig
}

// h2cIdleTimeout returns how long h2c connections may stay idle, if the
// HTTP/2 shutdown helper closes them once idle, gracefully, or 0: as long as
// net/http lets them, IdleTimeout or else ReadTimeout, if the inbound serves
// h2c with the helper. The helper is not given TLS connections.
func (i *Inbound) h2cIdleTimeout() time.Duration {
	if i.disableHTTP2 || i.disableHTTP2ShutdownHelper || i.tlsMode != yarpctls.Disabled {
		return 0
	}
	if i.server.IdleTimeout != 0 {
		return max(i.server.IdleTimeout, 0)
	}
	return max(i.server.ReadTimeout, 0)
}

// Stop the inbound using Shutdown.
func (i *Inbound) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), i.shutdownTimeout)
	defer cancel()

	return i.shutdown(ctx)
}

// shutdown the inbound, closing the listening socket, closing idle
// connections, and waiting for all pending calls to complete.
func (i *Inbound) shutdown(ctx context.Context) error {
	return i.once.Stop(func() error {
		if i.server == nil {
			return nil
		}

		if i.shutdownHelper == nil {
			return i.server.Shutdown(ctx)
		}
		i.shutdownHelper.BeginShutdown()
		// The server must only shut down once streams opened before the
		// first GOAWAY was acknowledged have been read.
		ready := i.shutdownHelper.IsShutdownReady(ctx)
		err := i.server.Shutdown(ctx)
		if !ready && err == nil {
			err = ctx.Err()
		}
		if !i.shutdownHelper.IsShutdownComplete(ctx) && err == nil {
			err = ctx.Err()
		}
		return err
	})
}

// IsRunning returns whether the inbound is currently running
func (i *Inbound) IsRunning() bool {
	return i.once.IsRunning()
}

// Addr returns the address on which the server is listening. Returns nil if
// Start has not been called yet.
func (i *Inbound) Addr() net.Addr {
	if i.server == nil {
		return nil
	}

	listener := i.server.Listener()
	if listener == nil {
		return nil
	}

	return listener.Addr()
}

// Introspect returns the state of the inbound for introspection purposes.
func (i *Inbound) Introspect() introspection.InboundStatus {
	state := "Stopped"
	if i.IsRunning() {
		state = "Started"
	}
	var addrString string
	if addr := i.Addr(); addr != nil {
		addrString = addr.String()
	}
	return introspection.InboundStatus{
		Transport: "http",
		Endpoint:  addrString,
		State:     state,
	}
}
