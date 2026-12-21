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
	idleCounters     idleCounters  // count idle closes

	// Only used by the goroutine reading (scanning and injection fields are
	// synchronized with stopReading via rmu once tracked).
	rmu         sync.Mutex  // serializes Read's scanning/injection with stopReading
	readStopped atomic.Bool // Read must stop returning bytes to the HTTP/2 server
	sniffed     int         // bytes of the HTTP/2 client preface read so far
	untracked   bool        // not HTTP/2 with prior knowledge, or not tracked
	rscan       frameScanner
	ackRead     bool   // the PING ACK was read, but pingAcked is only closed on the next Read
	sawSettings bool   // the client's SETTINGS frame, its first, was read
	injected    bool   // the GOAWAY was injected: lastStreamID is final
	injectAt    int    // offset in p where the GOAWAY is injected, or -1
	ackSeen     bool   // the PING ACK was read: the GOAWAY is injected at the last frame boundary of that Read
	injecting   []byte // what is left to read of the injected GOAWAY
	held        []byte // what was read after the injection boundary, to read after the injected GOAWAY
	heldErr     error  // read error accompanying an injection boundary, returned once held drains

	lmu            sync.Mutex // serializes the end of tracking with Close; protects untrack, idle.enabled/timer/deadline, and firstFlushWait
	untrack        func()
	tracked        atomic.Bool
	firstFlushed   atomic.Bool   // the first GOAWAY + PING was written to conn
	firstFlushWait chan struct{} // lazily allocated if closeIdle or drain waits for a queued first GOAWAY to flush

	idMu         sync.Mutex // protects lastStreamID
	lastStreamID uint32     // highest stream ID the client opened

	shuttingDown atomic.Bool
	pingAcked    chan struct{}
	ackOnce      sync.Once
	closed       chan struct{}
	closeOnce    sync.Once

	idle idleState // idle closing and client GOAWAY injection state

	dmu          sync.Mutex  // serializes changes of the read deadline with waking the reader; protects readDeadline
	readDeadline time.Time   // the read deadline last set, which waking the reader replaces until it woke
	waking       atomic.Bool // the read deadline is in the past, to wake the reader: see wakeReader

	wmu              sync.Mutex // serializes writes, so frames go between frames; protects the next fields
	wscan            frameScanner
	wbuf             [goAwayFrameLen]byte // buffered partial header (< 9B) or partial server GOAWAY (< 17B)
	wn               int                  // valid bytes in wbuf
	wsent            int                  // bytes of wbuf[:wn] already written to conn (0 <= wsent <= wn)
	wgoAway          bool                 // wbuf holds at least the 9-byte header of a server GOAWAY (length >= 8)
	wgoAwayReady     bool                 // server GOAWAY in wbuf has already committed goAway/sentLastStreamID state
	wdrop            int                  // remaining payload bytes of a dropped server GOAWAY to discard
	wpartialPending  bool                 // pending holds the unwritten tail of a partially written pending frame
	prefaceSent      bool                 // the server started its connection preface
	goAway           goAwayState
	pending          []byte // frames to write at the next frame boundary
	pendingSecond    bool   // the last goAwayFrameLen bytes of pending are our second GOAWAY
	sentLastStreamID uint32 // last stream ID of the second GOAWAY, once sent
}

// newTrackedConn is the constructor for [TrackedConn].
func newTrackedConn(conn net.Conn, fn ConnectionTrackerFunc) net.Conn {
	tc := &TrackedConn{
		conn:      conn,
		trackFn:   fn,
		injectAt:  -1,
		pingAcked: make(chan struct{}),
		closed:    make(chan struct{}),
	}
	tc.idle.injected = make(chan struct{})
	return tc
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
// now run [TrackedConn.drain]: only the first call does. The shutdown takes
// over from closing once idle, which does not start from then on.
func (tc *TrackedConn) startShutdown() bool {
	if !tc.tracked.Load() || !tc.shuttingDown.CompareAndSwap(false, true) {
		return false
	}
	tc.lmu.Lock()
	if tc.idle.timer != nil {
		tc.idle.timer.Stop()
	}
	tc.lmu.Unlock()
	return true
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

// stopReading prevents Read from returning any further bytes to the HTTP/2
// server, synchronizing with any Read currently scanning frames so that
// lastStreamID reflects every header block already returned.
func (tc *TrackedConn) stopReading() {
	tc.rmu.Lock()
	tc.readStopped.Store(true)
	tc.rmu.Unlock()
}

// Read implements the [net.Conn] interface for [TrackedConn].
// It sniffs the HTTP/2 client preface to only track HTTP/2 connections, then frame headers.
// During shutdown or idle close, it may also inject a GOAWAY frame into what it reads.
func (tc *TrackedConn) Read(b []byte) (n int, err error) {
	if tc.ackRead {
		// The reader consumed what it read with the PING ACK: see frameRead.
		tc.ackRead = false
		tc.ackOnce.Do(func() { close(tc.pingAcked) })
	}
	if tc.untracked {
		return tc.conn.Read(b)
	}
	if n, ok, err := tc.readInjectedLocked(b); ok {
		return n, err
	}
	for {
		n, err = tc.conn.Read(b)
		if !tc.woken(n, err) {
			break
		}
		if n, ok, err := tc.readInjectedLocked(b); ok {
			return n, err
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

	tc.rmu.Lock()
	if tc.readStopped.Load() {
		tc.rmu.Unlock()
		return 0, net.ErrClosed
	}
	if !tc.injected {
		tc.injectAt = -1
		tc.rscan.scanWith(p, tc.frameRead, tc.headerBlockRead, tc.boundaryRead)
		if tc.injectAt >= 0 {
			// Only now: header blocks read up to injectAt count in lastStreamID.
			tc.markInjected()
			end := n - len(p) + tc.injectAt
			tc.injectAt = -1
			tc.heldErr = err
			if end == 0 {
				tc.held = append([]byte(nil), b[:n]...)
				k := tc.startInjecting(b)
				tc.rmu.Unlock()
				return k, nil
			}
			tc.injecting = clientGoAway
			tc.held = append([]byte(nil), b[end:n]...)
			tc.rmu.Unlock()
			return end, nil
		}
	}
	tc.rmu.Unlock()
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
	// With at most 15 returns in Write, the compiler open-codes this defer,
	// sparing every Write a deferred call through the runtime.
	defer tc.wmu.Unlock()

	if tc.wpartialPending || (len(tc.pending) > 0 && !tc.pendingSecond && tc.atBoundaryLocked()) {
		if err := tc.flushLocked(); err != nil {
			return 0, err
		}
	}

	passthru := 0
	savedSkip, savedInHeaderBlock, savedPrefaceSent := tc.wscan.skip, tc.wscan.inHeaderBlock, tc.prefaceSent
	for off := 0; off < len(b); {
		if tc.wscan.skip > 0 {
			k := min(tc.wscan.skip, len(b)-off)
			tc.wscan.skip -= k
			off += k
			if tc.wdrop > 0 {
				tc.wdrop -= k
				n += k
				passthru = off
				savedSkip, savedInHeaderBlock, savedPrefaceSent = tc.wscan.skip, tc.wscan.inHeaderBlock, tc.prefaceSent
			}
			continue
		}
		if tc.wgoAway {
			prev := tc.wn
			k := copy(tc.wbuf[tc.wn:goAwayFrameLen], b[off:])
			tc.wn += k
			off += k
			passthru = off
			if tc.wn < goAwayFrameLen {
				n += k
				break // the rest of b was buffered: nothing left to write
			}
			m, werr := tc.finishServerGoAwayLocked(prev)
			n += m
			if werr != nil {
				return n, werr
			}
			savedSkip, savedInHeaderBlock, savedPrefaceSent = tc.wscan.skip, tc.wscan.inHeaderBlock, tc.prefaceSent
			continue
		}
		if tc.wn > 0 {
			prev := tc.wn
			k := copy(tc.wbuf[tc.wn:frameHeaderLen], b[off:])
			tc.wn += k
			off += k
			passthru = off
			if tc.wn < frameHeaderLen {
				n += k
				break // the rest of b was buffered: nothing left to write
			}
			length := int(tc.wbuf[0])<<16 | int(tc.wbuf[1])<<8 | int(tc.wbuf[2])
			typ := xhttp2.FrameType(tc.wbuf[3])
			if typ == xhttp2.FrameGoAway && length >= 8 {
				tc.wgoAway = true
				n += k
				continue
			}
			m, werr := tc.conn.Write(tc.wbuf[tc.wsent:frameHeaderLen])
			sent := tc.wsent + m
			if sent < frameHeaderLen {
				if sent < prev {
					tc.wn = prev
					tc.wsent = sent
					return n, werr
				}
				tc.wn = sent
				tc.wsent = sent
				n += sent - prev
				return n, werr
			}
			tc.wn = 0
			tc.wsent = 0
			tc.wscan.updateHeaderBlock(typ, xhttp2.Flags(tc.wbuf[4]))
			tc.prefaceSent = true
			tc.wscan.skip = length
			n += k
			if werr != nil {
				return n, werr
			}
			savedSkip, savedInHeaderBlock, savedPrefaceSent = tc.wscan.skip, tc.wscan.inHeaderBlock, tc.prefaceSent
			continue
		}

		// The first GOAWAY and PING may be queued while the HTTP/2 server
		// streams frames in chunks that each start and end within a frame:
		// write them at the first frame boundary in between.
		if len(tc.pending) > 0 && !tc.pendingSecond && tc.atBoundaryLocked() {
			if off > passthru {
				m, werr := tc.writePassthruLocked(b[passthru:off], savedSkip, savedInHeaderBlock, savedPrefaceSent)
				n += m
				if werr != nil {
					return n, werr
				}
				passthru = off
				savedSkip, savedInHeaderBlock, savedPrefaceSent = tc.wscan.skip, tc.wscan.inHeaderBlock, tc.prefaceSent
			}
			if werr := tc.flushLocked(); werr != nil {
				return n, werr
			}
		}

		if len(b)-off < frameHeaderLen {
			if off > passthru {
				m, werr := tc.writePassthruLocked(b[passthru:off], savedSkip, savedInHeaderBlock, savedPrefaceSent)
				n += m
				if werr != nil {
					return n, werr
				}
			}
			tc.wn = copy(tc.wbuf[:], b[off:])
			n += tc.wn
			return n, nil
		}
		hdr := b[off : off+frameHeaderLen]
		length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		typ := xhttp2.FrameType(hdr[3])
		if typ != xhttp2.FrameGoAway || length < 8 {
			tc.wscan.updateHeaderBlock(typ, xhttp2.Flags(hdr[4]))
			tc.prefaceSent = true
			off += frameHeaderLen
			tc.wscan.skip = length
			continue
		}

		if off > passthru {
			m, werr := tc.writePassthruLocked(b[passthru:off], savedSkip, savedInHeaderBlock, savedPrefaceSent)
			n += m
			if werr != nil {
				return n, werr
			}
		}
		if len(b)-off < goAwayFrameLen {
			tc.wn = copy(tc.wbuf[:], b[off:])
			tc.wgoAway = true
			n += tc.wn
			return n, nil
		}
		copy(tc.wbuf[:goAwayFrameLen], b[off:off+goAwayFrameLen])
		tc.wn = goAwayFrameLen
		off += goAwayFrameLen
		passthru = off
		m, werr := tc.finishServerGoAwayLocked(0)
		n += m
		if werr != nil {
			return n, werr
		}
		savedSkip, savedInHeaderBlock, savedPrefaceSent = tc.wscan.skip, tc.wscan.inHeaderBlock, tc.prefaceSent
	}

	if passthru < len(b) {
		m, werr := tc.writePassthruLocked(b[passthru:], savedSkip, savedInHeaderBlock, savedPrefaceSent)
		n += m
		if werr != nil {
			return n, werr
		}
	}
	if tc.atBoundaryLocked() {
		err = tc.flushLocked()
	}
	return n, err
}

// Close implements the [net.Conn] interface for [TrackedConn].
// If shutting down, it stops reading and writes the GOAWAY frames still owed
// before closing, then stops tracking the connection.
func (tc *TrackedConn) Close() (err error) {
	tc.closeOnce.Do(func() {
		if tc.shuttingDown.Load() {
			tc.stopReading()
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
