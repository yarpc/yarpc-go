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
	"net"
	"net/http"
	"sync"
	"sync/atomic"
)

// RFC 9113 HTTP/2 frame type and flag constants parsed by h2FrameObserver.
const (
	h2FrameSettings   byte = 0x4
	h2FrameGoAway     byte = 0x7
	h2FlagSettingsAck byte = 0x1
)

// h2ClientConn pairs a Go stdlib *http.ClientConn with its wire-level
// h2FrameObserver and an atomic in-flight request counter.
//
// Using *http.ClientConn directly avoids golang.org/x/net/http2's Go 1.27
// wrapper mutex while keeping:
//   - immediate GOAWAY detection while streams are in flight (h2FrameObserver),
//   - accurate seen-SETTINGS detection before peer SETTINGS arrive (h2FrameObserver),
//   - lock-free pending-stream accounting for connpool metrics (inFlight - cc.InFlight()).
type h2ClientConn struct {
	cc       *http.ClientConn
	observer *h2FrameObserver

	// inFlight counts requests submitted to this connection (active streams
	// plus requests waiting for a free stream slot) until their response body
	// reaches EOF, fails, or closes.
	inFlight atomic.Int64
}

func (c *h2ClientConn) Close() error {
	return c.cc.Close()
}

func (c *h2ClientConn) Err() error {
	return c.cc.Err()
}

func (c *h2ClientConn) Available() int {
	return c.cc.Available()
}

func (c *h2ClientConn) InFlight() int {
	return c.cc.InFlight()
}

func (c *h2ClientConn) closed() bool {
	return c.cc.Err() != nil
}

func (c *h2ClientConn) closing() bool {
	return c.cc.Err() != nil || (c.observer != nil && c.observer.gotGoAway())
}

func (c *h2ClientConn) seenSettings() bool {
	return c.observer != nil && c.observer.hasSeenSettings()
}

func (c *h2ClientConn) maxConcurrentStreams() int {
	if c.cc.Err() != nil {
		return 0
	}
	return c.cc.Available() + c.cc.InFlight()
}

// Ping sends an HTTP/2 PING frame and waits for the peer's ACK or ctx ending.
// Go 1.27 net/http.ClientConn does not expose an exported Ping method yet, but
// RoundTrip recognizes Method ":ping" with a nil URL (net/http/clientconn.go).
func (c *h2ClientConn) Ping(ctx context.Context) error {
	_, err := c.cc.RoundTrip((&http.Request{Method: ":ping"}).WithContext(ctx))
	return err
}

// RoundTrip sends req on the underlying *http.ClientConn while tracking
// in-flight requests so h2StreamState can report queued requests.
func (c *h2ClientConn) RoundTrip(req *http.Request) (*http.Response, error) {
	c.inFlight.Add(1)
	resp, err := c.cc.RoundTrip(req)
	if err != nil {
		c.inFlight.Add(-1)
		return resp, err
	}
	resp.Body = &streamCountBody{
		ReadCloser: resp.Body,
		release:    func() { c.inFlight.Add(-1) },
	}
	return resp, nil
}

// h2ConnDeaths notifies connection watchers as soon as an HTTP/2 connection
// gets GOAWAY or breaks. dialH2Conn wires both http.ClientConn.SetStateHook
// (for closed/broken connections) and h2FrameObserver.setOnGoAway (for GOAWAY
// while streams are still in flight) to MarkDead.
//
// All methods are safe on a nil receiver.
type h2ConnDeaths struct {
	conns sync.Map // *h2ClientConn -> *h2ConnDeath
}

type h2ConnDeath struct {
	once sync.Once
	done chan struct{}
}

func (d *h2ConnDeath) mark() { d.once.Do(func() { close(d.done) }) }

// MarkDead signals any watcher registered for cc. It may run on the
// connection's reader goroutine or state hook, so it must not block.
func (d *h2ConnDeaths) MarkDead(cc *h2ClientConn) {
	if d == nil {
		return
	}
	if v, ok := d.conns.LoadAndDelete(cc); ok {
		v.(*h2ConnDeath).mark()
	}
}

// watch returns a channel that is closed once cc is dead (nil, never firing,
// for a nil receiver). The state is checked after registering, so a death
// before registration is not missed.
func (d *h2ConnDeaths) watch(cc *h2ClientConn) <-chan struct{} {
	if d == nil {
		return nil
	}
	e := &h2ConnDeath{done: make(chan struct{})}
	d.conns.Store(cc, e)
	if cc.closed() || cc.closing() {
		d.MarkDead(cc)
		// A concurrent MarkDead may have won LoadAndDelete before closing done.
		e.mark()
	}
	return e.done
}

// forget stops tracking cc.
func (d *h2ConnDeaths) forget(cc *h2ClientConn) {
	if d != nil {
		d.conns.Delete(cc)
	}
}

type connectionStater interface {
	ConnectionState() tls.ConnectionState
}

// h2FrameObserver wraps a client net.Conn to observe incoming HTTP/2 server
// frames (SETTINGS and GOAWAY) as the HTTP/2 read loop consumes them.
//
// Go's net/http.ClientConn does not expose:
//   - GOAWAY arrival while streams are still in flight (Err() only becomes
//     non-nil once the connection is closed), or
//   - whether the server has sent its initial SETTINGS frame (Available()+
//     InFlight() is non-zero before peer SETTINGS arrive).
//
// Parsing the 9-byte HTTP/2 frame headers on Read closes both gaps without
// extra syscalls, buffering, or allocations.
type h2FrameObserver struct {
	net.Conn

	// Frame parser state; accessed only by the single HTTP/2 reader goroutine.
	hdr             [9]byte
	hdrN            int
	payloadRem      uint32
	firstFrame      bool
	pendingSettings bool
	invalid         bool

	seenSettings atomic.Bool
	goAway       atomic.Bool

	mu       sync.Mutex
	onGoAway func()
}

type h2TLSFrameObserver struct {
	*h2FrameObserver
	cs connectionStater
}

func (o *h2TLSFrameObserver) ConnectionState() tls.ConnectionState {
	return o.cs.ConnectionState()
}

func newH2FrameObserver(conn net.Conn) (*h2FrameObserver, net.Conn) {
	obs := &h2FrameObserver{
		Conn:       conn,
		firstFrame: true,
	}
	if cs, ok := conn.(connectionStater); ok {
		return obs, &h2TLSFrameObserver{h2FrameObserver: obs, cs: cs}
	}
	return obs, obs
}

func (o *h2FrameObserver) Read(p []byte) (int, error) {
	n, err := o.Conn.Read(p)
	if n > 0 && !o.invalid {
		o.observe(p[:n])
	}
	return n, err
}

func (o *h2FrameObserver) observe(b []byte) {
	for len(b) > 0 {
		if o.payloadRem > 0 {
			skip := uint32(len(b))
			if skip > o.payloadRem {
				skip = o.payloadRem
			}
			o.payloadRem -= skip
			b = b[skip:]
			if o.payloadRem == 0 && o.pendingSettings {
				o.pendingSettings = false
				o.seenSettings.Store(true)
			}
			continue
		}
		need := 9 - o.hdrN
		take := len(b)
		if take > need {
			take = need
		}
		copy(o.hdr[o.hdrN:], b[:take])
		o.hdrN += take
		b = b[take:]
		if o.hdrN < 9 {
			break
		}
		o.hdrN = 0
		length := uint32(o.hdr[0])<<16 | uint32(o.hdr[1])<<8 | uint32(o.hdr[2])
		frameType := o.hdr[3]
		flags := o.hdr[4]
		streamID := (uint32(o.hdr[5])<<24 | uint32(o.hdr[6])<<16 | uint32(o.hdr[7])<<8 | uint32(o.hdr[8])) & 0x7fffffff
		o.payloadRem = length

		if o.firstFrame {
			o.firstFrame = false
			// RFC 9113 §3.4: the server connection preface begins with a
			// non-ACK SETTINGS frame on stream 0 with payload length a
			// multiple of 6.
			if frameType != h2FrameSettings || flags&h2FlagSettingsAck != 0 || streamID != 0 || length%6 != 0 {
				o.invalid = true
				return
			}
			if length == 0 {
				o.seenSettings.Store(true)
			} else {
				o.pendingSettings = true
			}
			continue
		}
		if frameType == h2FrameGoAway && streamID == 0 && length >= 8 {
			o.recordGoAway()
		}
	}
}

func (o *h2FrameObserver) recordGoAway() {
	o.goAway.Store(true)
	o.mu.Lock()
	fn := o.onGoAway
	o.onGoAway = nil
	o.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (o *h2FrameObserver) setOnGoAway(fn func()) {
	o.mu.Lock()
	already := o.goAway.Load()
	if !already {
		o.onGoAway = fn
	}
	o.mu.Unlock()
	if already && fn != nil {
		fn()
	}
}

func (o *h2FrameObserver) hasSeenSettings() bool {
	return o.seenSettings.Load()
}

func (o *h2FrameObserver) gotGoAway() bool {
	return o.goAway.Load()
}
