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
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	"golang.org/x/net/http2"
)

var _ http2.ClientConnPool = (*h2ConnDeaths)(nil)

// h2ConnDeaths notifies connection watchers as soon as an HTTP/2 connection
// gets GOAWAY or breaks. x/net reports these through ClientConnPool.MarkDead,
// so it is installed as h2Transport's ConnPool. On Go 1.27+, x/net wraps
// net/http.ClientConn and only calls MarkDead once a connection is fully
// closed, so dialH2Conn also attaches an h2FrameObserver that calls MarkDead
// as soon as a GOAWAY frame is read.
//
// It never hands out connections: h2Transport is only used to create them
// (see dialH2Conn). All methods are safe on a nil receiver.
type h2ConnDeaths struct {
	conns sync.Map // *http2.ClientConn -> *h2ConnDeath
}

type h2ConnDeath struct {
	once sync.Once
	done chan struct{}
}

func (d *h2ConnDeath) mark() { d.once.Do(func() { close(d.done) }) }

// GetClientConn implements http2.ClientConnPool. There is never a cached
// connection to return.
func (*h2ConnDeaths) GetClientConn(*http.Request, string) (*http2.ClientConn, error) {
	return nil, http2.ErrNoCachedConn
}

// MarkDead implements http2.ClientConnPool. It runs on the connection's own
// reader goroutine, so it must not block.
func (d *h2ConnDeaths) MarkDead(cc *http2.ClientConn) {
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
//
// One narrow gap remains: x/net calls MarkDead for a GOAWAY before recording
// it in the connection's state, so a GOAWAY arriving just before registration
// can be missed. The watcher's state poll catches it within a poll interval.
func (d *h2ConnDeaths) watch(cc *http2.ClientConn) <-chan struct{} {
	return d.watchWithObserver(cc, nil)
}

func (d *h2ConnDeaths) watchWithObserver(cc *http2.ClientConn, obs *h2FrameObserver) <-chan struct{} {
	if d == nil {
		return nil
	}
	e := &h2ConnDeath{done: make(chan struct{})}
	d.conns.Store(cc, e)
	if st := cc.State(); st.Closed || st.Closing || (obs != nil && obs.gotGoAway()) {
		d.MarkDead(cc)
		// x/net's reader may have won LoadAndDelete but not marked yet.
		e.mark()
	}
	return e.done
}

// forget stops tracking cc.
func (d *h2ConnDeaths) forget(cc *http2.ClientConn) {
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
// On Go 1.27+, golang.org/x/net/http2 wraps net/http.ClientConn, where:
//   - ConnPool.MarkDead and ClientConnState.Closing are not triggered on
//     GOAWAY while streams are still in flight (only once Err() != nil);
//   - ClientConnState.MaxConcurrentStreams is derived from
//     Available()+InFlight(), so it is non-zero before the server sends
//     SETTINGS.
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
	closed   bool
	onGoAway func()
	onClose  func()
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

func (o *h2FrameObserver) Close() error {
	o.mu.Lock()
	o.closed = true
	fn := o.onClose
	o.onClose = nil
	o.mu.Unlock()
	if fn != nil {
		fn()
	}
	return o.Conn.Close()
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
		frameType := http2.FrameType(o.hdr[3])
		flags := http2.Flags(o.hdr[4])
		streamID := (uint32(o.hdr[5])<<24 | uint32(o.hdr[6])<<16 | uint32(o.hdr[7])<<8 | uint32(o.hdr[8])) & 0x7fffffff
		o.payloadRem = length

		if o.firstFrame {
			o.firstFrame = false
			// RFC 9113 §3.4: the server connection preface begins with a
			// non-ACK SETTINGS frame on stream 0 with payload length a
			// multiple of 6.
			if frameType != http2.FrameSettings || flags&http2.FlagSettingsAck != 0 || streamID != 0 || length%6 != 0 {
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
		if frameType == http2.FrameGoAway && streamID == 0 && length >= 8 {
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

func (o *h2FrameObserver) setOnClose(fn func()) {
	o.mu.Lock()
	closed := o.closed
	if !closed {
		o.onClose = fn
	}
	o.mu.Unlock()
	if closed && fn != nil {
		fn()
	}
}

func (o *h2FrameObserver) clearOnClose() {
	o.mu.Lock()
	o.onClose = nil
	o.mu.Unlock()
}

func (o *h2FrameObserver) hasSeenSettings() bool {
	return o.seenSettings.Load()
}

func (o *h2FrameObserver) gotGoAway() bool {
	return o.goAway.Load()
}
