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
	"net/http"
	"sync"

	"golang.org/x/net/http2"
)

var _ http2.ClientConnPool = (*h2ConnDeaths)(nil)

// h2ConnDeaths notifies connection watchers as soon as an HTTP/2 connection
// gets GOAWAY or breaks. x/net reports these only through
// ClientConnPool.MarkDead, so it is installed as h2Transport's ConnPool. This
// relies on x/net internals; if MarkDead stops being called, watchers fall
// back to polling.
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
	if d == nil {
		return nil
	}
	e := &h2ConnDeath{done: make(chan struct{})}
	d.conns.Store(cc, e)
	if st := cc.State(); st.Closed || st.Closing {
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
