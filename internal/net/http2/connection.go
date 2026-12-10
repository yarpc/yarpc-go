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

// Package http2 provides functionality useful for HTTP/2 transport.
// This source file contains the implementation of a [net.Conn] wrapper.
package http2

import (
	"net"
	"sync"
	"sync/atomic"
	"time"

	xhttp2 "golang.org/x/net/http2"
)

// ConnectionTrackerFunc is the function signature for keeping track of a
// connection.
// It returns the function to stop tracking it, or nil if it is not tracked.
type ConnectionTrackerFunc func(net.Conn) (untrack func())

// noopTrackerFunc is a no-op implementation of [ConnectionTrackerFunc].
func noopTrackerFunc(conn net.Conn) func() { return nil }

var _ net.Conn = (*TrackedConn)(nil)

// TrackedConn represents a connection tracked for shutdown purposes.
// Implements the [net.Conn] interface.
//
// Once it reads the HTTP/2 client preface, it follows HTTP/2 frames in both
// directions, so that it can shut down gracefully with two GOAWAY frames
// written between them, as RFC 9113 §6.8 describes.
type TrackedConn struct {
	conn    net.Conn
	trackFn ConnectionTrackerFunc

	// Set on creation, by the listener.
	idleTimeout      time.Duration // closes gracefully once idle for that long, if > 0: see ConnState
	idleCloseTimeout time.Duration // caps closeIdle fallback wait after the first GOAWAY; <= 0 uses defaultIdleCloseTimeout

	// Only used by the goroutine reading.
	sniffed     int  // bytes of the HTTP/2 client preface read so far
	untracked   bool // not HTTP/2 with prior knowledge, or not tracked
	rscan       frameScanner
	ackRead     bool   // the PING ACK was read, but pingAcked is only closed on the next Read
	sawSettings bool   // the client's SETTINGS frame, its first, was read
	injected    bool   // the GOAWAY was injected: lastStreamID is final
	injectAt    int    // where the PING ACK that the GOAWAY is injected after ends, in what Read read, if > 0
	injecting   []byte // what is left to read of the injected GOAWAY
	held        []byte // what was read after the PING ACK, to read after the injected GOAWAY

	lmu     sync.Mutex // serializes the end of tracking with Close; protects untrack and idle.timer
	untrack func()
	tracked atomic.Bool

	idMu         sync.Mutex // protects lastStreamID
	lastStreamID uint32     // highest stream ID the client opened

	shuttingDown atomic.Bool
	pingAcked    chan struct{}
	ackOnce      sync.Once
	closed       chan struct{}
	closeOnce    sync.Once

	idle idleState // closing once idle: only set up once tracked, if idleTimeout > 0

	dmu          sync.Mutex  // serializes changes of the read deadline with waking the reader; protects readDeadline
	readDeadline time.Time   // the read deadline last set, which waking the reader replaces until it woke
	waking       atomic.Bool // the read deadline is in the past, to wake the reader: see wakeReader

	wmu              sync.Mutex // serializes writes, so frames go between frames; protects the next fields
	wscan            frameScanner
	prefaceSent      bool // the server started its connection preface
	goAway           goAwayState
	pending          []byte // frames to write at the next frame boundary
	pendingSecond    bool   // the last goAwayFrameLen bytes of pending are our second GOAWAY
	split            int    // where Write writes pending frames ahead of a server GOAWAY, or -1
	swallow          int    // bytes of a repeated server GOAWAY that Write drops at split
	sentLastStreamID uint32 // last stream ID of the second GOAWAY, once sent
}

// newTrackedConn is the constructor for [TrackedConn].
func newTrackedConn(conn net.Conn, fn ConnectionTrackerFunc) net.Conn {
	return &TrackedConn{
		conn:      conn,
		trackFn:   fn,
		pingAcked: make(chan struct{}),
		closed:    make(chan struct{}),
	}
}

// track hands tc to trackFn, unless already closed, and reports whether
// tc is tracked. trackFn may close tc to refuse it.
func (tc *TrackedConn) track() bool {
	if tc.trackFn == nil || tc.isClosed() {
		return false
	}
	// Tracked before trackFn returns, as it may shut tc down right away.
	tc.tracked.Store(true)
	untrack := tc.trackFn(tc)

	tc.lmu.Lock()
	closed := tc.isClosed()
	if !closed {
		tc.untrack = untrack
		if untrack != nil && tc.idleTimeout > 0 {
			tc.setUpIdleClose()
		}
	}
	tc.lmu.Unlock()
	if untrack == nil || closed {
		tc.tracked.Store(false)
		if untrack != nil {
			untrack() // Closed meanwhile, with nothing to untrack yet.
		}
		return false
	}
	return true
}

// startShutdown marks a tracked connection as shutting down, so that Close
// writes the GOAWAY frames still owed, and reports whether the caller must
// now run [TrackedConn.drain]: only the first call does.
func (tc *TrackedConn) startShutdown() bool {
	return tc.tracked.Load() && tc.shuttingDown.CompareAndSwap(false, true)
}

// done returns a channel that is closed once tc is closed.
func (tc *TrackedConn) done() <-chan struct{} {
	return tc.closed
}

// isClosed reports whether tc is closed.
func (tc *TrackedConn) isClosed() bool {
	select {
	case <-tc.closed:
		return true
	default:
		return false
	}
}

// Read implements the [net.Conn] interface for [TrackedConn].
// It sniffs the HTTP/2 client preface to only track HTTP/2 connections, then frame headers.
// To close once idle, it may also inject a GOAWAY frame into what it reads: see closeIdle.
func (tc *TrackedConn) Read(b []byte) (n int, err error) {
	if tc.ackRead {
		// The reader consumed what it read with the PING ACK: see frameRead.
		tc.ackRead = false
		tc.ackOnce.Do(func() { close(tc.pingAcked) })
	}
	if tc.untracked {
		return tc.conn.Read(b)
	}
	if n, ok := tc.readInjected(b); ok {
		return n, nil
	}
	for {
		n, err = tc.conn.Read(b)
		if !tc.woken(n, err) {
			break
		}
		if n, ok := tc.readInjected(b); ok {
			return n, nil
		}
	}

	p := b[:n]
	if preface := xhttp2.ClientPreface; tc.sniffed < len(preface) {
		k := min(len(p), len(preface)-tc.sniffed)
		if string(p[:k]) != preface[tc.sniffed:tc.sniffed+k] {
			tc.untracked = true
			return n, err
		}
		tc.sniffed += k
		if tc.sniffed < len(preface) {
			return n, err
		}
		p = p[k:]

		// Track the connection only once it has been confirmed as HTTP/2
		if !tc.track() {
			tc.untracked = true
			if tc.isClosed() {
				// Refused, or closed meanwhile: nothing read must be served.
				return 0, net.ErrClosed
			}
			return n, err
		}
	}
	tc.rscan.scanWith(p, tc.frameRead, tc.headerBlockRead)
	if tc.injectAt > 0 {
		// The GOAWAY goes right after the PING ACK: what follows waits for it.
		end := n - len(p) + tc.injectAt
		tc.injectAt = 0
		tc.injecting = clientGoAway
		tc.held = append([]byte(nil), b[end:n]...)
		n = end
	}
	return n, err
}

// Write implements the [net.Conn] interface for [TrackedConn].
// A GOAWAY frame the HTTP/2 server writes itself takes the place
// of the second GOAWAY, so the first one is written ahead of it.
func (tc *TrackedConn) Write(b []byte) (n int, err error) {
	if !tc.tracked.Load() {
		return tc.conn.Write(b)
	}

	tc.wmu.Lock()
	defer tc.wmu.Unlock()
	tc.split, tc.swallow = -1, 0
	tc.wscan.scan(b, func(start int, frame []byte) { tc.frameWrite(b, start, frame) })
	split := len(b)
	if tc.split >= 0 {
		split = tc.split
	}

	n, err = tc.conn.Write(b[:split])
	if err == nil && (split < len(b) || tc.atBoundaryLocked()) {
		err = tc.flushLocked()
	}
	if err == nil && split < len(b) {
		n += tc.swallow
		if rest := b[split+tc.swallow:]; len(rest) > 0 {
			var m int
			m, err = tc.conn.Write(rest)
			n += m
		}
	}
	return n, err
}

// Close implements the [net.Conn] interface for [TrackedConn].
// If shutting down, it writes the GOAWAY frames still owed before closing,
// then stops tracking the connection.
func (tc *TrackedConn) Close() (err error) {
	tc.closeOnce.Do(func() {
		if tc.shuttingDown.Load() {
			tc.writeOwedFrames()
		}
		err = tc.conn.Close()

		tc.lmu.Lock()
		close(tc.closed)
		untrack := tc.untrack
		if tc.idle.timer != nil {
			tc.idle.timer.Stop()
		}
		tc.lmu.Unlock()
		if untrack != nil {
			untrack()
		}
	})
	return err
}

// CloseWrite lets net/http half-close the connection, as it does with
// a [net.TCPConn].
func (tc *TrackedConn) CloseWrite() error {
	if cw, ok := tc.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// LocalAddr implements the [net.Conn] interface for [TrackedConn].
func (tc *TrackedConn) LocalAddr() net.Addr {
	return tc.conn.LocalAddr()
}

// RemoteAddr implements the [net.Conn] interface for [TrackedConn].
func (tc *TrackedConn) RemoteAddr() net.Addr {
	return tc.conn.RemoteAddr()
}

// SetDeadline implements the [net.Conn] interface for [TrackedConn].
func (tc *TrackedConn) SetDeadline(t time.Time) error {
	if tc.idleTimeout <= 0 {
		return tc.conn.SetDeadline(t)
	}
	tc.dmu.Lock()
	defer tc.dmu.Unlock()
	tc.readDeadline = t
	if tc.waking.Load() {
		// The read deadline is set once the reader woke.
		return tc.conn.SetWriteDeadline(t)
	}
	return tc.conn.SetDeadline(t)
}

// SetReadDeadline implements the [net.Conn] interface for [TrackedConn].
func (tc *TrackedConn) SetReadDeadline(t time.Time) error {
	if tc.idleTimeout <= 0 {
		return tc.conn.SetReadDeadline(t)
	}
	tc.dmu.Lock()
	defer tc.dmu.Unlock()
	tc.readDeadline = t
	if tc.waking.Load() {
		// Set once the reader woke.
		return nil
	}
	return tc.conn.SetReadDeadline(t)
}

// SetWriteDeadline implements the [net.Conn] interface for [TrackedConn].
func (tc *TrackedConn) SetWriteDeadline(t time.Time) error {
	return tc.conn.SetWriteDeadline(t)
}
