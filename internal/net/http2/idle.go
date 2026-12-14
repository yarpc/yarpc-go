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
// This source file contains how a [TrackedConn] closes once idle.
package http2

import (
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/net/metrics"
)

// States of the GOAWAY that a [TrackedConn] closing once idle injects into
// what the HTTP/2 server reads.
const (
	injectNone   int32 = iota // Not wanted yet.
	injectWanted              // Wanted at the next frame boundary: the PING ACK did not come in time.
	injectDone                // Injected; final state.

	// defaultIdleCloseTimeout bounds how long closeIdle waits after sending the
	// first GOAWAY when the client neither acknowledges the PING nor reaches a
	// frame boundary (for example, it opens a stream after the first GOAWAY and
	// stalls inside a DATA frame).
	defaultIdleCloseTimeout = 5 * time.Second
)

var (
	// clientGoAway is the GOAWAY that a [TrackedConn] closing once idle
	// injects, as if the client sent it: it opened no stream for the client
	// to push.
	clientGoAway = goAwayFrame(0)

	// aLongTimeAgo is a read deadline that makes a Read return at once.
	aLongTimeAgo = time.Unix(1, 0)
)

// idleState is the state of a [TrackedConn] closing once idle or injecting a
// client GOAWAY during shutdown.
type idleState struct {
	enabled    bool          // closes gracefully once idle: set once tracked, under lmu
	timer      *time.Timer   // fires once idle for the idle timeout; created lazily on StateIdle under lmu
	deadline   time.Time     // when the current idle period expires; set under lmu
	active     atomic.Bool   // the HTTP/2 server has open streams, as it last reported
	closing    atomic.Bool   // closeIdle started
	inject     atomic.Int32  // injectNone, then injectWanted, then injectDone
	injected   chan struct{} // closed once the reader delivered the injected GOAWAY
	injectOnce sync.Once     // closes injected
	abortOnce  sync.Once     // runs abortIdle at most once
}

// idleCounters count the connections that close once idle: see
// IdleCloseCounters. Nil counters count nothing.
type idleCounters struct {
	closes     *metrics.Counter // closeIdle started closing
	hardCloses *metrics.Counter // abortIdle closed, without handing off to the HTTP/2 server
}

// setUpIdleClose readies tc to close once idle for its idle timeout, once
// the HTTP/2 server reports the connection idle: see ConnState.
// Note: only thread-safe if tc.lmu is held, while tracking tc.
func (tc *TrackedConn) setUpIdleClose() {
	tc.idle.enabled = true
}

// ClosesOnceIdle reports whether tc closes gracefully once idle: tracked, with
// an idle timeout > 0. The HTTP/2 server serving tc must then report changes
// of state to ConnState, and must not close it once idle itself.
func (tc *TrackedConn) ClosesOnceIdle() bool {
	tc.lmu.Lock()
	defer tc.lmu.Unlock()
	return tc.idle.enabled
}

// ConnState lets tc close gracefully once idle for its idle timeout, if > 0:
// the HTTP/2 server serving tc must report every change of state of the
// connection, as it does to [net/http.Server.ConnState], and must not close
// it once idle itself. Only [net/http.StateActive] and [net/http.StateIdle]
// matter: an HTTP/2 connection is idle while it has no open stream. Once tc
// starts shutting down, it no longer closes once idle: the shutdown closes it.
func (tc *TrackedConn) ConnState(state http.ConnState) {
	if tc.idleTimeout <= 0 {
		return // not closing once idle
	}
	switch state {
	case http.StateActive:
		tc.lmu.Lock()
		tc.idle.active.Store(true)
		tc.idle.deadline = time.Time{}
		if tc.idle.timer != nil {
			tc.idle.timer.Stop()
		}
		tc.lmu.Unlock()
	case http.StateIdle:
		tc.lmu.Lock()
		tc.idle.active.Store(false)
		if tc.idle.enabled && !tc.isClosed() && !tc.idle.closing.Load() && !tc.shuttingDown.Load() {
			tc.idle.deadline = time.Now().Add(tc.idleTimeout)
			if tc.idle.timer == nil {
				tc.idle.timer = time.AfterFunc(tc.idleTimeout, tc.closeIdle)
			} else {
				tc.idle.timer.Reset(tc.idleTimeout)
			}
		}
		tc.lmu.Unlock()
	}
}

// closeIdle closes tc gracefully once idle for its idle timeout, as RFC 9113
// §6.8 describes: a GOAWAY with last stream ID 2^31-1 and a PING, then, once
// the client acknowledges the PING, a GOAWAY with the last stream ID read by
// then.
//
// The HTTP/2 server must write the second GOAWAY itself, so that it stops
// serving the streams that the GOAWAY leaves out. So the reader injects a
// GOAWAY into what it reads, at the last frame boundary of the read with the
// PING ACK (see boundaryRead), as if the client sent it: the HTTP/2 server
// then shuts the connection down gracefully, as it does
// once idle itself. It writes a GOAWAY with the last stream it read, which
// takes the place of the second GOAWAY (see finishServerGoAwayLocked), serves
// the streams left, and closes the connection.
//
// The client has pingAckTimeout to acknowledge the PING once the first GOAWAY
// and the PING are written, which a write in progress may delay, or one that
// timed out, until the next frame boundary. If the HTTP/2 server wrote a
// GOAWAY of its own already, closing is up to it. Once tc starts shutting
// down, closeIdle does nothing: the shutdown closes tc.
//
// If the PING ACK does not come in time, the reader injects the GOAWAY at
// the next frame boundary, which it wakes up for. If it never gets to one,
// with no stream open, tc stops reading, makes a best-effort write of the
// second GOAWAY, and closes; even with a stream open or a blocked socket
// writer, the wait is bounded by idleCloseTimeout (defaulting to
// defaultIdleCloseTimeout) until the HTTP/2 server takes over. Once the
// GOAWAY is injected and the first GOAWAY written, closing is up to the
// HTTP/2 server, as when it closes once idle itself: its write of the second
// GOAWAY is then only bounded by its WriteByteTimeout (from
// golang.org/x/net v0.30.0, if set), or by the shutdown timeout. The first
// GOAWAY being written, that write only blocks if the client stops reading
// right in between.
func (tc *TrackedConn) closeIdle() {
	tc.lmu.Lock()
	proceed := !tc.idle.active.Load() && !tc.isClosed() && !tc.shuttingDown.Load() &&
		!tc.idle.deadline.IsZero() && !time.Now().Before(tc.idle.deadline) &&
		tc.idle.closing.CompareAndSwap(false, true)
	tc.lmu.Unlock()
	if !proceed {
		return
	}
	tc.idleCounters.closes.Inc()

	idleCloseTimeout := tc.idleCloseTimeout
	if idleCloseTimeout <= 0 {
		idleCloseTimeout = defaultIdleCloseTimeout
	}
	// Start the watchdog before writing the first GOAWAY so a blocked socket
	// writer cannot delay closure past idleCloseTimeout.
	watchdog := time.AfterFunc(idleCloseTimeout, tc.abortIdle)
	defer watchdog.Stop()

	// As in drain, a write that timed out keeps the frames left pending, to
	// write at the next frame boundary: only other errors break the connection.
	over, err := tc.advanceFirst()
	if err != nil && !os.IsTimeout(err) {
		watchdog.Stop()
		tc.stopReading()
		_ = tc.Close()
		return
	}
	if over {
		return
	}
	tc.awaitFirstGoAwayFlushed()

	pingTimer := time.NewTimer(pingAckTimeout)
	select {
	case <-tc.idle.injected:
		pingTimer.Stop()
		return
	case <-tc.closed:
		pingTimer.Stop()
		return
	case <-pingTimer.C:
	}

	tc.requestInjection()
	ticker := time.NewTicker(pingAckTimeout)
	defer ticker.Stop()
	for {
		select {
		case <-tc.idle.injected:
			return
		case <-tc.closed:
			return
		case <-ticker.C:
			if !tc.idle.active.Load() {
				// The client stopped in the middle of a frame, with no stream
				// open: no need to wait for the end of it.
				tc.abortIdle()
				return
			}
			if tc.idle.inject.Load() == injectWanted {
				tc.wakeReader()
			}
		}
	}
}

// isSignaled reports whether ch has been closed.
func isSignaled(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// abortIdle force-closes tc when idle closing cannot hand off to the HTTP/2
// server via an injected GOAWAY and flushed first GOAWAY in time. Once handed
// off, it leaves tc to the HTTP/2 server, even while it writes. It stops the
// reader first so lastStreamID cannot lag any frame delivered to the server,
// makes a best-effort time-bounded write of owed GOAWAY frames (interrupting a
// stuck writer if the write lock is busy), and always closes tc.
func (tc *TrackedConn) abortIdle() {
	tc.idle.abortOnce.Do(func() {
		tc.rmu.Lock()
		if tc.isClosed() || (isSignaled(tc.idle.injected) && tc.firstFlushed.Load()) {
			tc.rmu.Unlock()
			return
		}
		tc.readStopped.Store(true)
		tc.rmu.Unlock()
		tc.idleCounters.hardCloses.Inc()

		if !tc.writeOwedFrames() {
			_ = tc.conn.SetWriteDeadline(aLongTimeAgo)
		}
		_ = tc.Close()
	})
}

// readInjectedLocked returns any injected bytes or net.ErrClosed if reading
// was stopped, avoiding rmu on the common path when nothing is pending.
func (tc *TrackedConn) readInjectedLocked(b []byte) (int, bool, error) {
	if len(tc.injecting) == 0 && len(tc.held) == 0 && tc.heldErr == nil &&
		tc.idle.inject.Load() != injectWanted && !tc.readStopped.Load() {
		return 0, false, nil
	}
	tc.rmu.Lock()
	defer tc.rmu.Unlock()
	if tc.readStopped.Load() {
		return 0, true, net.ErrClosed
	}
	return tc.readInjected(b)
}

// readInjected reads what the reader must read before reading the
// connection again, if anything: the injected GOAWAY, then what was read
// after the injection boundary, then any read error that accompanied it.
// If shutdown or idle close wants the GOAWAY injected at the next frame
// boundary, and this is one, it injects it.
// Note: only thread-safe if tc.rmu is held.
func (tc *TrackedConn) readInjected(b []byte) (int, bool, error) {
	switch {
	case len(tc.injecting) > 0:
		tc.deliverInjected()
		n := copy(b, tc.injecting)
		tc.injecting = tc.injecting[n:]
		return n, true, nil
	case len(tc.held) > 0:
		n := copy(b, tc.held)
		if tc.held = tc.held[n:]; len(tc.held) == 0 {
			tc.held = nil
		}
		return n, true, nil
	case tc.heldErr != nil:
		err := tc.heldErr
		tc.heldErr = nil
		return 0, true, err
	case tc.idle.inject.Load() == injectWanted:
		tc.unwake()
		// The HTTP/2 server fails the connection if the first frame is not
		// the client's SETTINGS.
		if !tc.sawSettings || !tc.rscan.atBoundary() {
			return 0, false, nil
		}
		tc.markInjected()
		return tc.startInjecting(b), true, nil
	}
	return 0, false, nil
}

// startInjecting copies the start of clientGoAway into b, queues any
// remaining bytes in tc.injecting, and signals delivery.
func (tc *TrackedConn) startInjecting(b []byte) int {
	tc.deliverInjected()
	n := copy(b, clientGoAway)
	tc.injecting = clientGoAway[n:]
	return n
}

// deliverInjected closes tc.idle.injected once the first bytes of the
// injected GOAWAY are handed to the HTTP/2 server.
func (tc *TrackedConn) deliverInjected() {
	tc.idle.injectOnce.Do(func() {
		close(tc.idle.injected)
		tc.unwake()
	})
}

// markInjected notes that the reader injected the GOAWAY, or is about to,
// so that the last stream ID does not change from then on: the HTTP/2 server
// does not serve streams read after it.
// Note: only used by the goroutine reading.
func (tc *TrackedConn) markInjected() {
	tc.injected = true
	tc.idle.inject.Store(injectDone)
	tc.unwake()
}

// requestInjection asks the reader to inject the GOAWAY at the next frame
// boundary, waking it up, unless it injected it with the PING ACK already.
func (tc *TrackedConn) requestInjection() {
	if tc.idle.inject.CompareAndSwap(injectNone, injectWanted) {
		tc.wakeReader()
	}
}

// wakeReader makes a Read waiting on the connection return, so that the
// reader injects the GOAWAY: see readInjected.
func (tc *TrackedConn) wakeReader() {
	tc.dmu.Lock()
	defer tc.dmu.Unlock()
	if !tc.waking.Swap(true) {
		_ = tc.conn.SetReadDeadline(aLongTimeAgo)
	}
}

// unwake restores the read deadline that wakeReader replaced.
func (tc *TrackedConn) unwake() {
	if !tc.waking.Load() {
		return
	}
	tc.dmu.Lock()
	defer tc.dmu.Unlock()
	if tc.waking.Swap(false) {
		_ = tc.conn.SetReadDeadline(tc.readDeadline)
	}
}

// woken reports whether a Read of the connection that returned n and err
// only did as wakeReader woke it, in which case it restores the read
// deadline, for the reader to read again.
func (tc *TrackedConn) woken(n int, err error) bool {
	if n > 0 || err == nil || !tc.waking.Load() || !errors.Is(err, os.ErrDeadlineExceeded) {
		return false
	}
	tc.unwake()
	return true
}
