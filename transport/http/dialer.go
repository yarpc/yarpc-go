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
	"go.uber.org/yarpc/api/peer"
)

// NewDialer creates a transport that is decorated to optionally isolate
// retained peers from other dialers, and to apply per-outbound options (such
// as OutboundConnectionPool) to every peer it retains.
func (t *Transport) NewDialer(options ...DialOption) *Dialer {
	return &Dialer{trans: t, options: newDialOptions(options)}
}

// Dialer is a decorator for an HTTP transport that can isolate its peers,
// and therefore connections, from other dialers, and that threads dial
// options through to every retained peer.
type Dialer struct {
	trans           *Transport
	options         *dialOptions
	connectionScope *connectionScope
}

var _ peer.Transport = (*Dialer)(nil)

// WithConnectionIsolation returns a copy of the Dialer whose peers, and
// therefore connections or connection pools, are not shared with other
// dialers retaining the same address.
//
// Callers should create one isolated Dialer per logical outbound. Requests
// within that outbound continue to share peers normally.
//
// OutboundConnectionPool on this Dialer applies to peers retained through it.
// Isolation is what keeps those peers (and their pools) from being shared
// with other dialers. Live outbound providers are attached at YAML
// buildOutbound from WithOutboundLiveConnectionPoolProvider.
func (d *Dialer) WithConnectionIsolation() *Dialer {
	isolated := *d
	optionsCopy := *d.options
	isolated.options = &optionsCopy
	isolated.connectionScope = new(connectionScope)
	return &isolated
}

// outboundPeerTransport returns the peer.Transport a new outbound built by this
// Transport retains its peers through: the Transport itself, or, with
// IsolateConnectionsPerOutbound, a Dialer with a connection scope of its own so
// that no other outbound shares the outbound's peers. Call it once per outbound.
func (t *Transport) outboundPeerTransport() peer.Transport {
	if t.isolateOutboundConnections {
		return t.NewDialer().WithConnectionIsolation()
	}
	return t
}

// configuredOutboundPeerTransport returns the peer.Transport for one configured
// client, shared by that client's unary and oneway outbounds. Use the client
// key, not the destination service name: separate clients may target the same
// service.
//
// With neither isolation nor dial options it returns the Transport itself, so
// every such client shares peers. Otherwise the Dialer is created once per key.
// isolate gives that Dialer its own connection scope. options (pool override,
// transport DialOptions, live provider) are applied when the Dialer is created.
func (t *Transport) configuredOutboundPeerTransport(key string, isolate bool, options ...DialOption) peer.Transport {
	if !isolate && len(options) == 0 {
		return t
	}

	t.lock.Lock()
	defer t.lock.Unlock()
	if t.configuredOutboundDialers == nil {
		t.configuredOutboundDialers = make(map[string]*Dialer)
	}
	d := t.configuredOutboundDialers[key]
	if d == nil {
		d = t.NewDialer(options...)
		if isolate {
			d = d.WithConnectionIsolation()
		}
		t.configuredOutboundDialers[key] = d
	}
	return d
}

// warmingPeerTransport returns, for an HTTP/2 outbound, a copy of
// peerTransport (a *Transport or *Dialer) whose retained peers are warmed
// (see httpPeer.warmH2). The copy keeps the same connection scope, so it
// retains and releases the same peers. Otherwise peerTransport is returned
// unchanged.
func warmingPeerTransport(peerTransport peer.Transport, useHTTP2 bool) peer.Transport {
	if !useHTTP2 {
		return peerTransport
	}
	switch pt := peerTransport.(type) {
	case *Transport:
		return &Dialer{trans: pt, options: &dialOptions{warmH2: true}}
	case *Dialer:
		warm := *pt
		options := *pt.options
		options.warmH2 = true
		warm.options = &options
		return &warm
	}
	return peerTransport
}

// RetainPeer retains the identified peer.
func (d *Dialer) RetainPeer(id peer.Identifier, ps peer.Subscriber) (peer.Peer, error) {
	return d.trans.retainPeer(id, d.options, d.connectionScope, ps)
}

// ReleasePeer releases the identified peer.
func (d *Dialer) ReleasePeer(id peer.Identifier, ps peer.Subscriber) error {
	return d.trans.releasePeer(id, d.connectionScope, ps)
}
