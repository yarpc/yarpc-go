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

package http2

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/net/metrics"
	xhttp2 "golang.org/x/net/http2"
)

const (
	// noIdleTimeout is an idle timeout that does not pass during tests: they
	// start closing once idle themselves, with closeIdle.
	noIdleTimeout = time.Hour

	// shortIdleTimeout is an idle timeout that passes during tests.
	shortIdleTimeout = 50 * time.Millisecond

	// waitFor bounds how long tests wait for goroutines to get somewhere. Tests
	// only assert lower bounds on how long things take, so that slow machines
	// do not fail them.
	waitFor = 5 * time.Second
)

// newIdlePipe returns an [h2Pipe] whose [TrackedConn] closes once idle for
// idleTimeout, once it read the client's SETTINGS frame, followed by frames.
func newIdlePipe(t *testing.T, idleTimeout time.Duration, frames ...[]byte) *h2Pipe {
	return newH2PipeWith(t, func(tc *TrackedConn) {
		tc.idleTimeout = idleTimeout
	}, append([][]byte{settingsFrame()}, frames...)...)
}

// startCloseIdle simulates tc's idle timer firing once the idle timeout
// elapsed, and returns a channel closed once closeIdle returned.
func startCloseIdle(tc *TrackedConn) <-chan struct{} {
	tc.lmu.Lock()
	tc.idle.deadline = time.Now().Add(-time.Second)
	tc.lmu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.closeIdle()
	}()
	return done
}

func awaitDone(t *testing.T, done <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(waitFor):
		require.FailNow(t, msg)
	}
}

// awaitWoken waits for tc to want the GOAWAY injected at the next frame
// boundary, once the PING ACK timed out, and for its reader to have woken.
func awaitWoken(t *testing.T, tc *TrackedConn) {
	t.Helper()
	require.Eventually(t, func() bool {
		return tc.idle.inject.Load() == injectWanted && !tc.waking.Load()
	}, waitFor, time.Millisecond, "the PING ACK must time out")
}

// awaitServed waits for the HTTP/2 server to have read the client preface
// followed by frames, and nothing else.
func (p *h2Pipe) awaitServed(t *testing.T, frames ...[]byte) {
	t.Helper()
	want := append([]byte(xhttp2.ClientPreface), bytes.Join(frames, nil)...)
	deadline := time.Now().Add(waitFor)
	for !bytes.Equal(p.served.Bytes(), want) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, want, p.served.Bytes(), "the HTTP/2 server must read these frames")
}

// assertSilent asserts that the client reads nothing for d.
func (p *h2Pipe) assertSilent(t *testing.T, d time.Duration, msg string) {
	t.Helper()
	require.NoError(t, p.client.SetReadDeadline(time.Now().Add(d)))
	f, err := p.fr.ReadFrame()
	var netErr net.Error
	if assert.ErrorAs(t, err, &netErr, "%s, got %v", msg, f) {
		assert.True(t, netErr.Timeout(), msg)
	}
	require.NoError(t, p.client.SetReadDeadline(time.Time{}))
}

// lastStreamID returns the last stream ID that tc read.
func lastStreamID(tc *TrackedConn) uint32 {
	tc.idMu.Lock()
	defer tc.idMu.Unlock()
	return tc.lastStreamID
}

// newIdleCounters returns counters for a [TrackedConn] to count idle closes.
func newIdleCounters(t *testing.T) idleCounters {
	scope := metrics.New().Scope()
	closes, err := scope.Counter(metrics.Spec{Name: "idle_closes", Help: "Idle closes."})
	require.NoError(t, err)
	hardCloses, err := scope.Counter(metrics.Spec{Name: "idle_hard_closes", Help: "Idle hard closes."})
	require.NoError(t, err)
	return idleCounters{closes: closes, hardCloses: hardCloses}
}

// goIdle reports the connection idle, as the HTTP/2 server does once its last
// stream closes, after its first one opened.
func goIdle(tc *TrackedConn) {
	tc.ConnState(http.StateActive)
	tc.ConnState(http.StateIdle)
}

// serverGoAway writes the GOAWAY that the HTTP/2 server writes as it shuts
// down gracefully, as when it reads the injected GOAWAY.
func (p *h2Pipe) serverGoAway(lastStreamID uint32) {
	go func() { _, _ = p.tc.Write(goAwayFrame(lastStreamID)) }()
}

func TestTrackedConnIdleClose(t *testing.T) {
	pingAck := rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:])

	t.Run("closes once idle", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, shortIdleTimeout, headersFrame(1))
		assert.True(t, p.tc.ClosesOnceIdle())

		start := time.Now()
		goIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		assert.GreaterOrEqual(t, time.Since(start), shortIdleTimeout, "must not close before the idle timeout")
		p.readPing(t)
	})

	t.Run("Active stops the idle timeout", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		goIdle(p.tc)
		p.tc.ConnState(http.StateActive)
		assert.False(t, p.tc.idle.timer.Stop(), "must not time active connections")
		p.tc.ConnState(http.StateIdle)
		assert.True(t, p.tc.idle.timer.Stop(), "must time idle connections again")
	})

	t.Run("Idle while closing", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		p.tc.idle.closing.Store(true)
		p.tc.ConnState(http.StateIdle)
		assert.Nil(t, p.tc.idle.timer, "must not start the idle timeout once closing")
	})

	t.Run("active as the timeout fires", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		p.tc.ConnState(http.StateActive)
		p.tc.closeIdle()
		assert.False(t, p.tc.idle.closing.Load(), "must not close active connections")
	})

	t.Run("stale callback after Active then Idle does not close early", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		// Simulate a new request completing and resetting the idle timer to a
		// new deadline (noIdleTimeout = 1h) after an earlier AfterFunc callback
		// was already scheduled.
		goIdle(p.tc)
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.tc.closeIdle()
		}()
		p.assertSilent(t, 50*time.Millisecond, "stale callback must not send GOAWAY before the new idle deadline")
		awaitDone(t, done, "stale closeIdle must return immediately")
		assert.False(t, p.tc.idle.closing.Load(), "stale callback must not mark the connection closing")
	})

	t.Run("callback before StateIdle does not close connection", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		// Model an AfterFunc callback already queued before StateIdle was ever
		// reported: deadline is zero, so closeIdle must not start closing.
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.tc.closeIdle()
		}()
		p.assertSilent(t, 50*time.Millisecond, "pre-StateIdle callback must not send GOAWAY")
		awaitDone(t, done, "pre-StateIdle closeIdle must return immediately")
		assert.False(t, p.tc.idle.closing.Load(), "pre-StateIdle callback must not mark the connection closing")
		assert.False(t, p.tc.isClosed(), "pre-StateIdle callback must not close the connection")
	})

	t.Run("first GOAWAY write error closes connection", func(t *testing.T) {
		t.Parallel()
		conn := &stubConn{err: errWrite}
		tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
		tc.idleTimeout = noIdleTimeout
		tc.idleCloseTimeout = noIdleTimeout // the watchdog must not be what closes it
		tc.tracked.Store(true)
		tc.prefaceSent = true
		tc.lmu.Lock()
		tc.setUpIdleClose()
		tc.idle.deadline = time.Now().Add(-time.Second)
		tc.lmu.Unlock()
		t.Cleanup(func() { _ = tc.Close() })

		done := make(chan struct{})
		go func() {
			defer close(done)
			tc.closeIdle()
		}()
		awaitDone(t, done, "closeIdle must return promptly on first GOAWAY write error")
		assert.True(t, tc.isClosed(), "first GOAWAY write error must close the connection instead of leaving idle.closing wedged")
		assert.True(t, tc.readStopped.Load(), "first GOAWAY write error must stop reading")
	})

	t.Run("first GOAWAY write timeout keeps it pending", func(t *testing.T) {
		t.Parallel()
		conn := &shortWriteReadConn{
			reads: [][]byte{
				append([]byte(xhttp2.ClientPreface), settingsFrame()...),
				pingAck,
			},
		}
		tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
		tc.idleTimeout = noIdleTimeout
		tc.idleCloseTimeout = noIdleTimeout
		t.Cleanup(func() { _ = tc.Close() })

		_, err := tc.Read(make([]byte, 256))
		require.NoError(t, err)
		require.True(t, tc.tracked.Load())
		_, err = tc.Write(settingsFrame())
		require.NoError(t, err)

		// The write of the first GOAWAY + PING times out, writing nothing.
		conn.setLimit(0, os.ErrDeadlineExceeded)
		done := startCloseIdle(tc)
		require.Eventually(t, func() bool {
			tc.wmu.Lock()
			defer tc.wmu.Unlock()
			return tc.goAway == goAwayFirst && len(tc.pending) > 0
		}, waitFor, time.Millisecond, "a timed-out first GOAWAY must stay pending")

		// The next write of the HTTP/2 server writes it.
		_, err = tc.Write(rawFrame(xhttp2.FrameSettings, xhttp2.FlagSettingsAck, 0, nil))
		require.NoError(t, err)
		require.True(t, tc.firstFlushed.Load())

		// The client acknowledges the PING: the GOAWAY is injected.
		n, err := tc.Read(make([]byte, 256))
		require.NoError(t, err, "a timed-out first GOAWAY write must not close the connection")
		require.Equal(t, len(pingAck), n)
		buf := make([]byte, 256)
		n, err = tc.Read(buf)
		require.NoError(t, err)
		require.Equal(t, clientGoAway, buf[:n])
		awaitDone(t, done, "must be done once the GOAWAY is injected")
		assert.False(t, tc.isClosed())
	})

	t.Run("server GOAWAY written already", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		// The first GOAWAY + PING go before the GOAWAY of the HTTP/2 server.
		p.serverGoAway(1)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		assert.Equal(t, uint32(1), p.readGoAway(t))

		done := startCloseIdle(p.tc)
		select {
		case <-done:
		case <-time.After(pingAckTimeout / 2):
			require.FailNow(t, "must not wait for the PING ACK once the HTTP/2 server wrote its GOAWAY")
		}
		assert.Equal(t, injectNone, p.tc.idle.inject.Load(), "closing is up to the HTTP/2 server")
		assert.False(t, p.tc.isClosed())
	})

	t.Run("watchdog stays armed until queued first GOAWAY flushes", func(t *testing.T) {
		t.Run("blocked writer closes at idleCloseTimeout even after injection", func(t *testing.T) {
			t.Parallel()
			conn := newBlockingWriteConn(
				append([]byte(xhttp2.ClientPreface), settingsFrame()...),
				pingAck,
			)
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 150 * time.Millisecond
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)

			// Leave a 1-byte trailing payload unwritten so advance(goAwayFirst)
			// queues the first GOAWAY in tc.pending instead of flushing it.
			partialFrame := rawFrame(xhttp2.FramePing, 0, 0, make([]byte, 8))
			_, err = tc.Write(partialFrame[:len(partialFrame)-1])
			require.NoError(t, err)

			// Block the completing write before closeIdle queues firstGoAway.
			conn.startBlockingWrites()
			tc.lmu.Lock()
			tc.idle.deadline = time.Now().Add(-time.Second)
			tc.lmu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.closeIdle()
			}()

			// Wait for closeIdle to queue firstGoAway in tc.pending.
			require.Eventually(t, func() bool {
				tc.wmu.Lock()
				defer tc.wmu.Unlock()
				return tc.goAway == goAwayFirst && len(tc.pending) > 0
			}, time.Second, time.Millisecond)

			// Now block the writer completing the partial frame (so firstGoAway
			// stays queued behind the blocked write).
			writeErr := make(chan error, 1)
			go func() {
				_, werr := tc.Write(partialFrame[len(partialFrame)-1:])
				writeErr <- werr
			}()
			<-conn.writeStarted

			// Deliver PING ACK and read the injected clientGoAway: even though
			// tc.idle.injected closes, the first GOAWAY has NOT flushed yet, so
			// the watchdog must stay armed and abort the connection at idleCloseTimeout.
			n, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.Equal(t, len(pingAck), n)
			buf := make([]byte, 256)
			n, err = tc.Read(buf)
			require.NoError(t, err)
			require.Equal(t, clientGoAway, buf[:n])

			select {
			case <-done:
			case <-time.After(time.Second):
				conn.unblock()
				require.FailNow(t, "closeIdle must finish via watchdog when queued first GOAWAY is blocked")
			}
			if !assert.True(t, tc.isClosed(), "watchdog must close connection while queued first GOAWAY is blocked") {
				conn.unblock()
			}
			assert.Error(t, <-writeErr, "blocked writer must unblock with an error")
		})

		t.Run("queued first GOAWAY flushes before idleCloseTimeout without closing", func(t *testing.T) {
			t.Parallel()
			conn := newBlockingWriteConn(
				append([]byte(xhttp2.ClientPreface), settingsFrame()...),
				pingAck,
			)
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 400 * time.Millisecond
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)

			partialFrame := rawFrame(xhttp2.FramePing, 0, 0, make([]byte, 8))
			_, err = tc.Write(partialFrame[:len(partialFrame)-1])
			require.NoError(t, err)

			tc.lmu.Lock()
			tc.idle.deadline = time.Now().Add(-time.Second)
			tc.lmu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.closeIdle()
			}()

			require.Eventually(t, func() bool {
				tc.wmu.Lock()
				defer tc.wmu.Unlock()
				return tc.goAway == goAwayFirst && len(tc.pending) > 0
			}, time.Second, time.Millisecond)

			// Inject clientGoAway while firstGoAway is still queued.
			n, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.Equal(t, len(pingAck), n)
			buf := make([]byte, 256)
			n, err = tc.Read(buf)
			require.NoError(t, err)
			require.Equal(t, clientGoAway, buf[:n])

			// closeIdle must still be waiting for the first GOAWAY to flush.
			select {
			case <-done:
				require.FailNow(t, "closeIdle must not return before the queued first GOAWAY flushes")
			case <-time.After(40 * time.Millisecond):
			}

			// Finishing the partial frame flushes the first GOAWAY, completing handoff.
			_, err = tc.Write(partialFrame[len(partialFrame)-1:])
			require.NoError(t, err)
			awaitDone(t, done, "closeIdle must return once queued first GOAWAY flushes")
			assert.False(t, tc.isClosed(), "must not close once both first GOAWAY flush and injection completed")
		})

		t.Run("queued first GOAWAY timeout on flush recovers on retry without closing", func(t *testing.T) {
			t.Parallel()
			conn := &shortWriteReadConn{
				reads: [][]byte{
					append([]byte(xhttp2.ClientPreface), settingsFrame()...),
					pingAck,
				},
			}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 250 * time.Millisecond
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)

			partialFrame := rawFrame(xhttp2.FramePing, 0, 0, make([]byte, 8))
			_, err = tc.Write(partialFrame[:len(partialFrame)-1])
			require.NoError(t, err)

			tc.lmu.Lock()
			tc.idle.deadline = time.Now().Add(-time.Second)
			tc.lmu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.closeIdle()
			}()

			require.Eventually(t, func() bool {
				tc.wmu.Lock()
				defer tc.wmu.Unlock()
				return tc.goAway == goAwayFirst && len(tc.pending) > 0
			}, time.Second, time.Millisecond)

			// Finishing the partial frame writes the last byte (Write 3), then
			// flushing queued firstGoAway (Write 4) hits a 0-byte write timeout.
			conn.setLimitAtWrite(4, 0, os.ErrDeadlineExceeded)
			n, err := tc.Write(partialFrame[len(partialFrame)-1:])
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			require.Equal(t, 1, n)

			// Deliver PING ACK and injected clientGoAway.
			n, err = tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.Equal(t, len(pingAck), n)
			buf := make([]byte, 256)
			n, err = tc.Read(buf)
			require.NoError(t, err)
			require.Equal(t, clientGoAway, buf[:n])

			// Server writes its own GOAWAY after writes recover: queued firstGoAway
			// must still be flushed ahead of it, unblocking closeIdle without watchdog abort.
			_, err = tc.Write(goAwayFrame(1))
			require.NoError(t, err)

			awaitDone(t, done, "closeIdle must complete once recovered write flushes firstGoAway")
			assert.False(t, tc.isClosed(), "must not hard-close an active connection after transient flush timeout")
			assert.True(t, tc.firstFlushed.Load())
		})

		t.Run("PING ACK timeout starts once the queued first GOAWAY flushes", func(t *testing.T) {
			t.Parallel()
			conn := newBlockingWriteConn(append([]byte(xhttp2.ClientPreface), settingsFrame()...))
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 4 * pingAckTimeout
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)
			partialFrame := rawFrame(xhttp2.FramePing, 0, 0, make([]byte, 8))
			_, err = tc.Write(partialFrame[:len(partialFrame)-1])
			require.NoError(t, err)

			done := startCloseIdle(tc)
			require.Eventually(t, func() bool {
				tc.wmu.Lock()
				defer tc.wmu.Unlock()
				return tc.goAway == goAwayFirst && len(tc.pending) > 0
			}, waitFor, time.Millisecond)

			// Queued for longer than the client has to acknowledge the PING.
			time.Sleep(pingAckTimeout + pingAckTimeout/4)
			require.False(t, tc.firstFlushed.Load())
			assert.Equal(t, injectNone, tc.idle.inject.Load(),
				"the PING ACK must not time out before the PING is written")

			flushed := time.Now()
			_, err = tc.Write(partialFrame[len(partialFrame)-1:])
			require.NoError(t, err)
			require.True(t, tc.firstFlushed.Load())
			require.Eventually(t, func() bool {
				return tc.idle.inject.Load() == injectWanted
			}, waitFor, time.Millisecond, "the PING ACK must time out")
			assert.GreaterOrEqual(t, time.Since(flushed), pingAckTimeout,
				"the client must have pingAckTimeout to acknowledge the PING once written")

			// Never at a frame boundary with no stream open: closeIdle closes.
			awaitDone(t, done, "must be done once closed")
			assert.True(t, tc.isClosed())
		})
	})

	t.Run("blocked writer does not prevent closeIdle timeout", func(t *testing.T) {
		t.Run("another writer holds write lock", func(t *testing.T) {
			t.Parallel()
			conn := newBlockingWriteConn(append([]byte(xhttp2.ClientPreface), settingsFrame()...))
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 100 * time.Millisecond
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)

			conn.startBlockingWrites()
			writeErr := make(chan error, 1)
			go func() {
				_, err := tc.Write(rawFrame(xhttp2.FrameData, 0, 1, []byte("stuck")))
				writeErr <- err
			}()
			<-conn.writeStarted

			start := time.Now()
			done := startCloseIdle(tc)
			select {
			case <-done:
			case <-time.After(time.Second):
				conn.unblock()
				require.FailNow(t, "closeIdle blocked past idleCloseTimeout behind stuck writer")
			}
			assert.GreaterOrEqual(t, time.Since(start), tc.idleCloseTimeout*9/10)
			assert.True(t, tc.isClosed(), "must close the connection when idleCloseTimeout elapses")
			assert.Error(t, <-writeErr, "stuck writer must unblock with an error")
		})

		t.Run("first GOAWAY write blocks", func(t *testing.T) {
			t.Parallel()
			conn := newBlockingWriteConn(append([]byte(xhttp2.ClientPreface), settingsFrame()...))
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 100 * time.Millisecond
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)

			conn.startBlockingWrites()
			start := time.Now()
			done := startCloseIdle(tc)
			<-conn.writeStarted

			select {
			case <-done:
			case <-time.After(time.Second):
				conn.unblock()
				require.FailNow(t, "closeIdle blocked past idleCloseTimeout on first GOAWAY write")
			}
			assert.GreaterOrEqual(t, time.Since(start), tc.idleCloseTimeout*9/10)
			assert.True(t, tc.isClosed(), "must close the connection when first GOAWAY write blocks past idleCloseTimeout")
		})

		t.Run("writer blocks after first GOAWAY", func(t *testing.T) {
			t.Parallel()
			conn := newBlockingWriteConn(append([]byte(xhttp2.ClientPreface), settingsFrame()...))
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 150 * time.Millisecond
			t.Cleanup(func() { _ = tc.Close() })

			_, err := tc.Read(make([]byte, 256))
			require.NoError(t, err)
			require.True(t, tc.tracked.Load())
			_, err = tc.Write(settingsFrame())
			require.NoError(t, err)

			done := startCloseIdle(tc)
			require.Eventually(t, func() bool {
				return conn.writeCount() >= 2 // settings + firstGoAway
			}, time.Second, time.Millisecond)

			conn.startBlockingWrites()
			writeErr := make(chan error, 1)
			go func() {
				_, err := tc.Write(rawFrame(xhttp2.FrameData, 0, 1, []byte("stuck")))
				writeErr <- err
			}()
			<-conn.writeStarted

			select {
			case <-done:
			case <-time.After(time.Second):
				conn.unblock()
				require.FailNow(t, "closeIdle blocked past idleCloseTimeout waiting to write second GOAWAY")
			}
			assert.True(t, tc.isClosed(), "must close the connection even when writer is stuck after first GOAWAY")
			assert.Error(t, <-writeErr, "stuck writer must unblock with an error")
		})
	})

	t.Run("hard idle close stops reading before second GOAWAY", func(t *testing.T) {
		t.Parallel()
		readEntered := make(chan struct{})
		releaseRead := make(chan struct{})
		conn := &gatedReadConn{
			reads:       [][]byte{bytes.Join([][]byte{[]byte(xhttp2.ClientPreface), settingsFrame(), headersFrame(1)}, nil)},
			gatedRead:   headersFrame(3),
			readEntered: readEntered,
			releaseRead: releaseRead,
		}
		tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
		tc.idleTimeout = noIdleTimeout
		tc.idleCloseTimeout = 100 * time.Millisecond
		t.Cleanup(func() { _ = tc.Close() })

		_, err := tc.Read(make([]byte, 1024))
		require.NoError(t, err)
		require.True(t, tc.tracked.Load())
		_, err = tc.Write(settingsFrame())
		require.NoError(t, err)
		conn.mu.Lock()
		conn.written.Reset()
		conn.mu.Unlock()

		type readResult struct {
			n   int
			err error
		}
		readRes := make(chan readResult, 1)
		go func() {
			n, err := tc.Read(make([]byte, 1024))
			readRes <- readResult{n: n, err: err}
		}()
		<-readEntered

		done := startCloseIdle(tc)
		awaitDone(t, done, "closeIdle must finish at idleCloseTimeout")
		conn.mu.Lock()
		written := append([]byte(nil), conn.written.Bytes()...)
		conn.mu.Unlock()
		assert.Equal(t, append(firstGoAway(), goAwayFrame(1)...), written,
			"hard idle close must advertise lastStreamID=1")

		close(releaseRead)
		res := <-readRes
		assert.ErrorIs(t, res.err, net.ErrClosed,
			"Read must not deliver stream 3 after hard idle close wrote GOAWAY(1)")
		assert.Zero(t, res.n)
	})

	t.Run("abortIdle is a no-op once GOAWAY was delivered", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))
		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		p.send(t, pingAck)
		p.awaitServed(t, settingsFrame(), headersFrame(1), pingAck, clientGoAway)
		awaitDone(t, done, "must be done once GOAWAY is delivered")

		p.tc.abortIdle()
		assert.False(t, p.tc.isClosed(), "abortIdle must not close a connection that already handed off to x/net")
		assert.False(t, p.tc.readStopped.Load(), "abortIdle must not stop reading once GOAWAY was delivered")
	})

	t.Run("client acknowledges", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// Streams opened with the ACK are served, even in the same read after
		// it: the GOAWAY goes at the end of that read, before what follows.
		p.send(t, headersFrame(3), bytes.Join([][]byte{pingAck, headersFrame(5)}, nil))
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), pingAck, headersFrame(5), clientGoAway)
		awaitDone(t, done, "must be done once the GOAWAY is injected")
		p.send(t, headersFrame(7))
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), pingAck, headersFrame(5), clientGoAway, headersFrame(7))
		assert.Equal(t, uint32(5), lastStreamID(p.tc), "must not count streams read after the GOAWAY")

		// The HTTP/2 server answers with the second GOAWAY.
		p.serverGoAway(5)
		assert.Equal(t, uint32(5), p.readGoAway(t))
	})

	t.Run("PING ACK late", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		start := time.Now()

		// The reader wakes up to inject the GOAWAY.
		p.awaitServed(t, settingsFrame(), headersFrame(1), clientGoAway)
		// The PING ACK timeout starts as the PING is written, a bit before.
		assert.GreaterOrEqual(t, time.Since(start), pingAckTimeout*9/10, "must wait for the PING ACK until it times out")
		awaitDone(t, done, "must be done once the GOAWAY is injected")
		assert.False(t, p.tc.waking.Load(), "must restore the read deadline")

		p.send(t, headersFrame(3), pingAck)
		p.awaitServed(t, settingsFrame(), headersFrame(1), clientGoAway, headersFrame(3), pingAck)
		assert.Equal(t, uint32(1), lastStreamID(p.tc), "must not count streams read after the GOAWAY")

		p.serverGoAway(1)
		assert.Equal(t, uint32(1), p.readGoAway(t))
	})

	t.Run("PING ACK late, in the middle of a frame", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		h3 := headersFrame(3)
		p.send(t, h3[:4])
		p.awaitServed(t, settingsFrame(), headersFrame(1), h3[:4])
		awaitWoken(t, p.tc) // waits for the end of the frame

		p.send(t, h3[4:])
		p.awaitServed(t, settingsFrame(), headersFrame(1), h3, clientGoAway)
		assert.Equal(t, uint32(3), lastStreamID(p.tc))
		awaitDone(t, done, "must be done once the GOAWAY is injected")
	})

	t.Run("client stops in the middle of a frame", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		start := time.Now()

		p.send(t, headersFrame(3)[:4])
		assert.Equal(t, uint32(1), p.readGoAway(t), "must send the second GOAWAY itself")
		assert.GreaterOrEqual(t, time.Since(start), 2*pingAckTimeout*9/10,
			"must wait for the end of the frame until the PING ACK times out again")
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
		require.Eventually(t, p.tc.isClosed, waitFor, time.Millisecond)
	})

	t.Run("client stops in the middle of a frame, with a stream open", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		h5 := headersFrame(5)
		p.send(t, bytes.Join([][]byte{headersFrame(3), h5[:4]}, nil))
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), h5[:4])
		p.tc.ConnState(http.StateActive) // serves stream 3
		p.assertSilent(t, 2*pingAckTimeout+pingAckTimeout/4, "must not close while serving")
		assert.False(t, p.tc.isClosed())

		p.tc.ConnState(http.StateIdle)
		assert.Equal(t, uint32(3), p.readGoAway(t))
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("client stalls mid-HEADERS payload", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// Send the full 9-byte header plus partial payload of stream 3's
		// HEADERS frame, then stall without completing the payload.
		h3 := rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 3, bytes.Repeat([]byte{0x82}, 20))
		p.send(t, h3[:frameHeaderLen+4])
		p.awaitServed(t, settingsFrame(), headersFrame(1), h3[:frameHeaderLen+4])

		assert.Equal(t, uint32(1), p.readGoAway(t),
			"must not report stream 3 when its HEADERS payload never completed")
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("client sends HEADERS without END_HEADERS then stalls", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout)

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		h1 := rawFrame(xhttp2.FrameHeaders, 0, 1, []byte{0x82})
		p.send(t, h1)
		p.awaitServed(t, settingsFrame(), h1)

		assert.Equal(t, uint32(0), p.readGoAway(t),
			"must not report stream 1 when END_HEADERS never arrived")
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("client stalls mid-DATA with stream open bounds wait", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// Open stream 3 and stall in the middle of a DATA frame without ACKing
		// the PING. Even while active, closeIdle must eventually bound the wait,
		// write the second GOAWAY, and close the connection.
		partialData := rawFrame(xhttp2.FrameData, 0, 3, make([]byte, 100))[:frameHeaderLen+5]
		p.send(t, bytes.Join([][]byte{headersFrame(3), partialData}, nil))
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), partialData)
		p.tc.ConnState(http.StateActive)

		require.NoError(t, p.client.SetReadDeadline(time.Now().Add(7*time.Second)))
		assert.Equal(t, uint32(3), p.readGoAway(t),
			"must eventually send the second GOAWAY even when active and stalled mid-DATA")
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("custom IdleCloseTimeout shorter than pingAckTimeout", func(t *testing.T) {
		t.Parallel()
		p := newH2PipeWith(t, func(tc *TrackedConn) {
			tc.idleTimeout = noIdleTimeout
			tc.idleCloseTimeout = 100 * time.Millisecond
		}, settingsFrame(), headersFrame(1))

		start := time.Now()
		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		assert.Equal(t, uint32(1), p.readGoAway(t), "must send second GOAWAY when IdleCloseTimeout fires")
		assert.Less(t, time.Since(start), pingAckTimeout, "must not wait past IdleCloseTimeout")
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("counts closes", func(t *testing.T) {
		t.Run("graceful", func(t *testing.T) {
			t.Parallel()
			counters := newIdleCounters(t)
			p := newH2PipeWith(t, func(tc *TrackedConn) {
				tc.idleTimeout = noIdleTimeout
				tc.idleCounters = counters
			}, settingsFrame(), headersFrame(1))

			done := startCloseIdle(p.tc)
			assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
			p.readPing(t)
			p.send(t, pingAck)
			p.awaitServed(t, settingsFrame(), headersFrame(1), pingAck, clientGoAway)
			awaitDone(t, done, "must be done once the GOAWAY is injected")
			p.tc.abortIdle() // a no-op once handed off to the HTTP/2 server
			assert.Equal(t, int64(1), counters.closes.Load(), "must count the idle close")
			assert.Zero(t, counters.hardCloses.Load(), "must not count a graceful idle close as a hard close")
		})

		t.Run("hard", func(t *testing.T) {
			t.Parallel()
			counters := newIdleCounters(t)
			p := newH2PipeWith(t, func(tc *TrackedConn) {
				tc.idleTimeout = noIdleTimeout
				tc.idleCloseTimeout = 100 * time.Millisecond
				tc.idleCounters = counters
			}, settingsFrame(), headersFrame(1))

			done := startCloseIdle(p.tc)
			assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
			p.readPing(t)
			assert.Equal(t, uint32(1), p.readGoAway(t))
			p.readEOF(t)
			awaitDone(t, done, "must be done once closed")
			assert.Equal(t, int64(1), counters.closes.Load(), "must count the idle close")
			assert.Equal(t, int64(1), counters.hardCloses.Load(), "must count the hard close")
		})
	})

	t.Run("PING ACK late before client SETTINGS", func(t *testing.T) {
		t.Parallel()
		// Start with only the client preface (no SETTINGS frame yet).
		p := newH2PipeWith(t, func(tc *TrackedConn) {
			tc.idleTimeout = noIdleTimeout
		})

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		awaitWoken(t, p.tc)

		// Must not inject clientGoAway before the client's first SETTINGS frame.
		assert.Equal(t, []byte(xhttp2.ClientPreface), p.served.Bytes(),
			"must not inject GOAWAY ahead of client SETTINGS")
		assert.False(t, isClosed(p.tc.idle.injected))

		p.send(t, settingsFrame())
		p.awaitServed(t, settingsFrame(), clientGoAway)
		awaitDone(t, done, "must be done once GOAWAY is injected after SETTINGS")
	})

	t.Run("preface only without SETTINGS", func(t *testing.T) {
		t.Parallel()
		p := newH2PipeWith(t, func(tc *TrackedConn) {
			tc.idleTimeout = noIdleTimeout
		})

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		assert.Equal(t, uint32(0), p.readGoAway(t), "must fall back to second GOAWAY(0)")
		assert.Equal(t, []byte(xhttp2.ClientPreface), p.served.Bytes(),
			"must never inject GOAWAY ahead of client SETTINGS")
		p.readEOF(t)
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("re-wakes reader while active in middle of frame", func(t *testing.T) {
		t.Parallel()
		server, client := net.Pipe()
		var wakes atomic.Int32
		wrapped := &wakeCountingConn{Conn: server, wakes: &wakes}
		p := &h2Pipe{helper: &recordingHelper{}, client: client, fr: xhttp2.NewFramer(nil, client)}
		p.tc = newTrackedConn(wrapped, p.helper.TrackConnection).(*TrackedConn)
		p.tc.idleTimeout = noIdleTimeout

		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			_, _ = io.Copy(&p.served, p.tc)
		}()
		t.Cleanup(func() {
			_ = client.Close()
			_ = p.tc.Close()
			<-readDone
		})

		p.send(t, []byte(xhttp2.ClientPreface), settingsFrame(), headersFrame(1))
		require.Eventually(t, p.tc.tracked.Load, time.Second, time.Millisecond, "must track")
		go func() { _, _ = p.tc.Write(settingsFrame()) }()
		f, err := p.fr.ReadFrame()
		require.NoError(t, err)
		require.IsType(t, &xhttp2.SettingsFrame{}, f)

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		h5 := headersFrame(5)
		p.send(t, bytes.Join([][]byte{headersFrame(3), h5[:4]}, nil))
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), h5[:4])
		p.tc.ConnState(http.StateActive)

		// First wake happens after pingAckTimeout; the active fallback loop
		// re-wakes the reader on the next tick.
		require.Eventually(t, func() bool {
			return wakes.Load() >= 2 && !p.tc.waking.Load()
		}, waitFor, 10*time.Millisecond, "must re-wake the reader while active mid-frame")

		// Completing the frame reaches a boundary so the reader injects GOAWAY.
		p.send(t, h5[4:])
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), h5, clientGoAway)
		awaitDone(t, done, "must be done once GOAWAY is injected")
	})

	t.Run("first GOAWAY fails", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))
		require.NoError(t, p.client.Close())

		done := startCloseIdle(p.tc)
		awaitDone(t, done, "must return immediately when first GOAWAY fails")
		assert.True(t, p.tc.idle.closing.Load())
		assert.True(t, p.tc.isClosed(), "must close connection when first GOAWAY fails")
		assert.Equal(t, injectNone, p.tc.idle.inject.Load(), "must not wait for the PING ACK")
	})

	t.Run("closed before the PING ACK", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		require.NoError(t, p.tc.Close())
		awaitDone(t, done, "must be done once closed")
		assert.Equal(t, injectNone, p.tc.idle.inject.Load(), "must stop waiting for the PING ACK")
	})

	t.Run("closed in the middle of a frame", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		p.send(t, headersFrame(3)[:4])
		awaitWoken(t, p.tc)

		require.NoError(t, p.tc.Close())
		awaitDone(t, done, "must be done once closed")
	})

	t.Run("Close stops the idle timeout", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		goIdle(p.tc)
		require.NoError(t, p.tc.Close())
		assert.False(t, p.tc.idle.timer.Stop(), "must stop the idle timeout")
	})

	t.Run("Idle after Close", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		goIdle(p.tc)
		require.NoError(t, p.tc.Close())
		p.tc.ConnState(http.StateIdle)
		assert.False(t, p.tc.idle.timer.Stop(), "must not restart the idle timeout once closed")
	})

	t.Run("PING ACK while waking", func(t *testing.T) {
		t.Parallel()
		conn := &stubConn{}
		tc := newTestConn(conn)
		tc.idleTimeout = noIdleTimeout
		tc.setUpIdleClose()
		t1 := time.Unix(100, 0)
		require.NoError(t, tc.SetReadDeadline(t1))

		tc.wakeReader()
		assert.True(t, tc.waking.Load())
		assert.Equal(t, aLongTimeAgo, conn.deadline)

		tc.markInjected()
		assert.False(t, tc.waking.Load(), "must clear waking once injected")
		assert.Equal(t, t1, conn.deadline, "must restore the read deadline once injected")
	})

	t.Run("shutdown while closing once idle", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		startDrain(t, p.tc)
		p.send(t, headersFrame(3), pingAck)
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), pingAck, clientGoAway)
		awaitDone(t, done, "must be done once the GOAWAY is injected")

		// The HTTP/2 server writes the authoritative second GOAWAY; a repeat is dropped.
		settingsAck := rawFrame(xhttp2.FrameSettings, xhttp2.FlagSettingsAck, 0, nil)
		go func() {
			_, _ = p.tc.Write(bytes.Join([][]byte{goAwayFrame(3), goAwayFrame(3), settingsAck}, nil))
		}()
		assert.Equal(t, uint32(3), p.readGoAway(t), "the HTTP/2 server must write the second GOAWAY")
		f, err := p.fr.ReadFrame()
		require.NoError(t, err)
		assert.IsType(t, &xhttp2.SettingsFrame{}, f, "must drop the repeated GOAWAY of the HTTP/2 server")
	})

	t.Run("idle after the first phase of a shutdown", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		startDrain(t, p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		p.send(t, pingAck)
		p.awaitServed(t, settingsFrame(), headersFrame(1), pingAck, clientGoAway)

		// The shutdown already injected clientGoAway: closeIdle completes at once
		// without injecting a second GOAWAY.
		done := startCloseIdle(p.tc)
		awaitDone(t, done, "must be done once the GOAWAY was already injected")
		p.awaitServed(t, settingsFrame(), headersFrame(1), pingAck, clientGoAway)
		assert.False(t, p.tc.idle.closing.Load(), "must leave closing to the shutdown")
	})

	t.Run("shutdown stops closing once idle", func(t *testing.T) {
		t.Run("stops the idle timeout", func(t *testing.T) {
			t.Parallel()
			p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

			goIdle(p.tc)
			require.True(t, p.tc.startShutdown())
			assert.False(t, p.tc.idle.timer.Stop(), "must stop the idle timeout once shutting down")
		})

		t.Run("Idle does not start the idle timeout", func(t *testing.T) {
			t.Parallel()
			p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

			require.True(t, p.tc.startShutdown())
			goIdle(p.tc)
			assert.Nil(t, p.tc.idle.timer, "must not start the idle timeout once shutting down")
		})

		t.Run("Idle does not restart the idle timeout", func(t *testing.T) {
			t.Parallel()
			p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

			goIdle(p.tc)
			require.True(t, p.tc.startShutdown())
			goIdle(p.tc)
			assert.False(t, p.tc.idle.timer.Stop(), "must not restart the idle timeout once shutting down")
		})

		t.Run("idle timeout firing as shutdown starts", func(t *testing.T) {
			t.Parallel()
			p := newH2PipeWith(t, func(tc *TrackedConn) {
				tc.idleTimeout = noIdleTimeout
				tc.idleCloseTimeout = 50 * time.Millisecond
			}, settingsFrame(), headersFrame(1))

			goIdle(p.tc)
			require.True(t, p.tc.startShutdown())
			done := startCloseIdle(p.tc)
			awaitDone(t, done, "must not close once idle while shutting down")
			assert.False(t, p.tc.idle.closing.Load(), "must leave closing to the shutdown")
			p.assertSilent(t, 4*p.tc.idleCloseTimeout, "must neither write a GOAWAY nor close past idleCloseTimeout")
			assert.False(t, p.tc.isClosed())
		})
	})

	t.Run("not closing once idle", func(t *testing.T) {
		t.Parallel()
		p := newH2Pipe(t, settingsFrame(), headersFrame(1))
		assert.False(t, p.tc.ClosesOnceIdle())
		goIdle(p.tc)
		assert.Nil(t, p.tc.idle.timer, "must not time connections without an idle timeout")
	})

	t.Run("untracked", func(t *testing.T) {
		t.Parallel()
		tc := newTestConn(&stubConn{})
		tc.idleTimeout = noIdleTimeout
		assert.False(t, tc.ClosesOnceIdle())
		goIdle(tc)
		assert.Nil(t, tc.idle.timer, "must not time untracked connections")
		n, ok, err := tc.readInjected(make([]byte, 1))
		assert.NoError(t, err)
		assert.False(t, ok)
		assert.Zero(t, n)
	})
}

func TestTrackedConnIdleCloseShortReads(t *testing.T) {
	// The HTTP/2 server may read the injected GOAWAY and what follows it in
	// pieces.
	t.Run("after PING ACK", func(t *testing.T) {
		pingAck := rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:])
		conn := &fakeConn{reads: [][]byte{
			[]byte(xhttp2.ClientPreface),
			settingsFrame(),
			bytes.Join([][]byte{pingAck, headersFrame(3)}, nil),
		}}
		helper := &recordingHelper{}
		tc := newTrackedConn(conn, helper.TrackConnection).(*TrackedConn)
		tc.idleTimeout = noIdleTimeout
		tc.idle.closing.Store(true) // as if closeIdle wrote the first GOAWAY

		var got []byte
		b := make([]byte, 5)
		for {
			n, err := tc.Read(b)
			got = append(got, b[:n]...)
			if err != nil {
				break
			}
		}
		want := bytes.Join([][]byte{[]byte(xhttp2.ClientPreface), settingsFrame(), pingAck, clientGoAway, headersFrame(3)}, nil)
		assert.Equal(t, want, got)
		assert.Equal(t, uint32(0), lastStreamID(tc), "must not count streams read after the GOAWAY")
		assert.True(t, isClosed(tc.pingAcked))
	})

	t.Run("injectWanted with buffer smaller than GOAWAY", func(t *testing.T) {
		// clientGoAway is 17 bytes (9-byte header + 8-byte payload). Reading
		// into a buffer smaller than 17 bytes when injectWanted fires must
		// split clientGoAway across Read calls without dropping or corrupting
		// any bytes, followed cleanly by subsequent frames.
		require.Len(t, clientGoAway, frameHeaderLen+8)
		conn := &fakeConn{reads: [][]byte{
			[]byte(xhttp2.ClientPreface),
			settingsFrame(),
			headersFrame(1),
			headersFrame(3),
		}}
		helper := &recordingHelper{}
		tc := newTrackedConn(conn, helper.TrackConnection).(*TrackedConn)
		tc.idleTimeout = noIdleTimeout

		var got []byte
		// Read preface, SETTINGS, and stream 1 HEADERS so tc is tracked,
		// sawSettings is true, and rscan is at a frame boundary.
		wantPrefix := bytes.Join([][]byte{[]byte(xhttp2.ClientPreface), settingsFrame(), headersFrame(1)}, nil)
		buf := make([]byte, 128)
		for len(got) < len(wantPrefix) {
			n, err := tc.Read(buf[:len(wantPrefix)-len(got)])
			require.NoError(t, err)
			got = append(got, buf[:n]...)
		}
		require.Equal(t, wantPrefix, got)
		require.True(t, tc.sawSettings)
		require.True(t, tc.rscan.atBoundary())

		// Simulate PING ACK timeout requesting injection at next boundary.
		tc.idle.inject.Store(injectWanted)

		// Read the injected 17-byte GOAWAY and the trailing frame through a
		// 5-byte buffer (< 17 bytes).
		small := make([]byte, 5)
		n, err := tc.Read(small)
		require.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.Equal(t, clientGoAway[:5], small[:n])
		assert.Len(t, tc.injecting, len(clientGoAway)-5, "remaining GOAWAY bytes must stay queued in tc.injecting")
		assert.True(t, isClosed(tc.idle.injected))
		got = append(got, small[:n]...)

		for {
			n, err := tc.Read(small)
			got = append(got, small[:n]...)
			if err != nil {
				require.ErrorIs(t, err, io.EOF)
				break
			}
		}
		want := bytes.Join([][]byte{wantPrefix, clientGoAway, headersFrame(3)}, nil)
		assert.Equal(t, want, got)
		assert.Equal(t, uint32(1), lastStreamID(tc), "must not count streams read after the GOAWAY")
	})

	t.Run("injectWanted injects at intra-read boundary", func(t *testing.T) {
		t.Run("between DATA and next HEADERS + partial DATA", func(t *testing.T) {
			data1 := rawFrame(xhttp2.FrameData, 0, 1, bytes.Repeat([]byte("a"), 20))
			data3 := rawFrame(xhttp2.FrameData, 0, 3, bytes.Repeat([]byte("b"), 20))
			prefix := bytes.Join([][]byte{
				[]byte(xhttp2.ClientPreface),
				settingsFrame(),
				headersFrame(1),
				data1[:frameHeaderLen+4],
			}, nil)
			// Single read that finishes data1 (a frame boundary!), then opens
			// stream 3 and ends mid-data3 (not at a frame boundary).
			straddling := bytes.Join([][]byte{
				data1[frameHeaderLen+4:],
				headersFrame(3),
				data3[:frameHeaderLen+4],
			}, nil)
			tail := data3[frameHeaderLen+4:]

			conn := &fakeConn{reads: [][]byte{prefix, straddling, tail}}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout

			buf := make([]byte, 4096)
			n, err := tc.Read(buf)
			require.NoError(t, err)
			got := append([]byte(nil), buf[:n]...)
			require.Equal(t, prefix, got)
			require.False(t, tc.rscan.atBoundary(), "must start in middle of DATA frame 1")

			tc.idle.inject.Store(injectWanted)

			for {
				n, err := tc.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					require.ErrorIs(t, err, io.EOF)
					break
				}
			}
			want := bytes.Join([][]byte{
				[]byte(xhttp2.ClientPreface),
				settingsFrame(),
				headersFrame(1),
				data1,
				clientGoAway,
				headersFrame(3),
				data3,
			}, nil)
			assert.Equal(t, want, got, "must inject GOAWAY at the first frame boundary inside the read")
			assert.Equal(t, uint32(1), lastStreamID(tc),
				"must not count stream 3 arriving after the intra-read boundary")
			assert.True(t, isClosed(tc.idle.injected))
		})

		t.Run("after completing HEADERS block before next stream", func(t *testing.T) {
			h3 := rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 3, []byte{0x82, 0x86, 0x84, 0x41})
			data5 := rawFrame(xhttp2.FrameData, 0, 5, bytes.Repeat([]byte("c"), 20))
			prefix := bytes.Join([][]byte{
				[]byte(xhttp2.ClientPreface),
				settingsFrame(),
				headersFrame(1),
				h3[:frameHeaderLen+1],
			}, nil)
			straddling := bytes.Join([][]byte{
				h3[frameHeaderLen+1:],
				headersFrame(5),
				data5[:frameHeaderLen+4],
			}, nil)
			tail := data5[frameHeaderLen+4:]

			conn := &fakeConn{reads: [][]byte{prefix, straddling, tail}}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout

			buf := make([]byte, 4096)
			n, err := tc.Read(buf)
			require.NoError(t, err)
			got := append([]byte(nil), buf[:n]...)
			require.Equal(t, prefix, got)

			tc.idle.inject.Store(injectWanted)

			for {
				n, err := tc.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					require.ErrorIs(t, err, io.EOF)
					break
				}
			}
			want := bytes.Join([][]byte{
				[]byte(xhttp2.ClientPreface),
				settingsFrame(),
				headersFrame(1),
				h3,
				clientGoAway,
				headersFrame(5),
				data5,
			}, nil)
			assert.Equal(t, want, got, "must inject GOAWAY right after stream 3's HEADERS completes")
			assert.Equal(t, uint32(3), lastStreamID(tc),
				"stream 3 completed before the injected GOAWAY; stream 5 arrived after")
		})

		t.Run("injectWanted set concurrently while Read returns partial frame at boundary", func(t *testing.T) {
			data3 := rawFrame(xhttp2.FrameData, 0, 3, bytes.Repeat([]byte("d"), 20))
			prefix := bytes.Join([][]byte{
				[]byte(xhttp2.ClientPreface),
				settingsFrame(),
				headersFrame(1),
			}, nil)
			var tc *TrackedConn
			conn := &hookReadConn{
				fakeConn: fakeConn{reads: [][]byte{prefix, data3[:frameHeaderLen+3], data3[frameHeaderLen+3:]}},
				onRead: func(call int) {
					if call == 2 {
						tc.idle.inject.Store(injectWanted)
					}
				},
			}
			tc = newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout

			buf := make([]byte, 4096)
			n, err := tc.Read(buf)
			require.NoError(t, err)
			got := append([]byte(nil), buf[:n]...)
			require.Equal(t, prefix, got)
			require.True(t, tc.rscan.atBoundary())

			for {
				n, err := tc.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					require.ErrorIs(t, err, io.EOF)
					break
				}
			}
			want := bytes.Join([][]byte{prefix, clientGoAway, data3}, nil)
			assert.Equal(t, want, got, "must inject GOAWAY before partial frame when injectWanted raced with Read")
			assert.True(t, isClosed(tc.idle.injected))
		})

		t.Run("read error accompanying injection boundary is preserved", func(t *testing.T) {
			errBoom := errors.New("boom")
			pingAck := rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:])
			prefix := append([]byte(xhttp2.ClientPreface), settingsFrame()...)
			admitted, tail := headersFrame(5), headersFrame(7)[:frameHeaderLen-2]
			conn := &errOnReadConn{
				chunks: []readChunk{
					{data: prefix},
					{data: bytes.Join([][]byte{pingAck, admitted, tail}, nil), err: errBoom},
				},
			}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.idleTimeout = noIdleTimeout

			buf := make([]byte, 4096)
			n, err := tc.Read(buf)
			require.NoError(t, err)
			require.Equal(t, prefix, buf[:n])
			tc.idle.closing.Store(true)

			var got []byte
			var gotErr error
			for i := 0; i < 10; i++ {
				n, err := tc.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					gotErr = err
					break
				}
			}
			assert.Equal(t, bytes.Join([][]byte{pingAck, admitted, clientGoAway, tail}, nil), got,
				"must inject at the last frame boundary of the read with the PING ACK")
			assert.ErrorIs(t, gotErr, errBoom, "must deliver the read error after injected GOAWAY and held bytes")
			assert.Equal(t, uint32(5), lastStreamID(tc), "must count the streams read before the GOAWAY")
		})
	})
}

type readChunk struct {
	data []byte
	err  error
}

type errOnReadConn struct {
	stubConn
	chunks []readChunk
}

func (c *errOnReadConn) Read(b []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	ch := c.chunks[0]
	c.chunks = c.chunks[1:]
	n := copy(b, ch.data)
	return n, ch.err
}

type shortWriteReadConn struct {
	shortWriteConn
	mu    sync.Mutex
	reads [][]byte
}

func (c *shortWriteReadConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reads) == 0 {
		return 0, io.EOF
	}
	chunk := c.reads[0]
	n := copy(b, chunk)
	if c.reads[0] = chunk[n:]; len(c.reads[0]) == 0 {
		c.reads = c.reads[1:]
	}
	return n, nil
}

type hookReadConn struct {
	fakeConn
	readCalls int
	onRead    func(call int)
}

func (c *hookReadConn) Read(b []byte) (int, error) {
	c.readCalls++
	if c.onRead != nil {
		c.onRead(c.readCalls)
	}
	return c.fakeConn.Read(b)
}

// blockingWriteConn is a [net.Conn] whose Write blocks once armed until either
// Close is called or SetWriteDeadline is set in the past.
type blockingWriteConn struct {
	stubConn
	mu           sync.Mutex
	reads        [][]byte
	blockWrites  bool
	writes       int
	writeStarted chan struct{}
	startedOnce  sync.Once
	unblocked    chan struct{}
	unblockOnce  sync.Once
}

func newBlockingWriteConn(reads ...[]byte) *blockingWriteConn {
	return &blockingWriteConn{
		reads:        reads,
		writeStarted: make(chan struct{}),
		unblocked:    make(chan struct{}),
	}
}

func (c *blockingWriteConn) startBlockingWrites() {
	c.mu.Lock()
	c.blockWrites = true
	c.mu.Unlock()
}

func (c *blockingWriteConn) unblock() {
	c.unblockOnce.Do(func() { close(c.unblocked) })
}

func (c *blockingWriteConn) writeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

func (c *blockingWriteConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	if len(c.reads) > 0 {
		chunk := c.reads[0]
		n := copy(b, chunk)
		if c.reads[0] = chunk[n:]; len(c.reads[0]) == 0 {
			c.reads = c.reads[1:]
		}
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()
	<-c.unblocked
	return 0, io.EOF
}

func (c *blockingWriteConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	block := c.blockWrites
	c.mu.Unlock()
	if !block {
		return len(b), nil
	}
	c.startedOnce.Do(func() { close(c.writeStarted) })
	<-c.unblocked
	return 0, os.ErrDeadlineExceeded
}

func (c *blockingWriteConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		c.unblock()
	}
	return nil
}

func (c *blockingWriteConn) Close() error {
	c.unblock()
	return nil
}

// wakeCountingConn wraps a [net.Conn] and counts how many times wakeReader
// installs aLongTimeAgo as the read deadline.
type wakeCountingConn struct {
	net.Conn
	wakes *atomic.Int32
}

func (c *wakeCountingConn) SetReadDeadline(t time.Time) error {
	if t.Equal(aLongTimeAgo) {
		c.wakes.Add(1)
	}
	return c.Conn.SetReadDeadline(t)
}

func TestTrackedConnIdleCloseDeadlines(t *testing.T) {
	conn := &stubConn{}
	tc := newTestConn(conn)
	tc.idleTimeout = noIdleTimeout
	t1, t2, t3, t4 := time.Unix(100, 0), time.Unix(200, 0), time.Unix(300, 0), time.Unix(400, 0)

	require.NoError(t, tc.SetReadDeadline(t1))
	assert.Equal(t, t1, conn.deadline)

	tc.wakeReader()
	assert.Equal(t, aLongTimeAgo, conn.deadline, "must wake the reader")
	tc.wakeReader()
	assert.Equal(t, []string{"SetReadDeadline", "SetReadDeadline"}, conn.calls, "must wake the reader once")

	require.NoError(t, tc.SetReadDeadline(t2))
	assert.Equal(t, aLongTimeAgo, conn.deadline, "must set the read deadline once the reader woke")
	require.NoError(t, tc.SetDeadline(t3))
	assert.Equal(t, "SetWriteDeadline", conn.calls[len(conn.calls)-1], "must only set the write deadline")

	tc.unwake()
	assert.Equal(t, "SetReadDeadline", conn.calls[len(conn.calls)-1])
	assert.Equal(t, t3, conn.deadline, "must restore the read deadline set last")
	calls := len(conn.calls)
	tc.unwake()
	assert.Len(t, conn.calls, calls, "must restore the read deadline once")

	require.NoError(t, tc.SetDeadline(t4))
	assert.Equal(t, "SetDeadline", conn.calls[len(conn.calls)-1])
	assert.Equal(t, t4, conn.deadline)
}

func TestTrackedConnWoken(t *testing.T) {
	tests := []struct {
		desc   string
		n      int
		err    error
		waking bool
		want   bool
	}{
		{desc: "woken", err: os.ErrDeadlineExceeded, waking: true, want: true},
		{desc: "woken, wrapped", err: &netTimeoutError{os.ErrDeadlineExceeded}, waking: true, want: true},
		{desc: "read", n: 1, err: os.ErrDeadlineExceeded, waking: true},
		{desc: "no error", waking: true},
		{desc: "other error", err: errors.New("great sadness"), waking: true},
		{desc: "deadline of the HTTP/2 server", err: os.ErrDeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tc := newTestConn(&stubConn{})
			tc.idleTimeout = noIdleTimeout
			tc.waking.Store(tt.waking)
			assert.Equal(t, tt.want, tc.woken(tt.n, tt.err))
			if tt.want {
				assert.False(t, tc.waking.Load(), "must restore the read deadline")
			}
		})
	}
}

// netTimeoutError wraps an error as [net.OpError] does.
type netTimeoutError struct{ err error }

func (e *netTimeoutError) Error() string { return "read: " + e.err.Error() }
func (e *netTimeoutError) Unwrap() error { return e.err }

func TestShutdownHelperIdleTimeout(t *testing.T) {
	counters := newIdleCounters(t)
	tests := []struct {
		desc          string
		opts          []ShutdownHelperOption
		wantIdle      time.Duration
		wantIdleClose time.Duration
		wantCounters  idleCounters
	}{
		{
			desc: "set",
			opts: []ShutdownHelperOption{
				IdleTimeout(time.Minute),
				IdleCloseTimeout(3 * time.Second),
				IdleCloseCounters(counters.closes, counters.hardCloses),
			},
			wantIdle:      time.Minute,
			wantIdleClose: 3 * time.Second,
			wantCounters:  counters,
		},
		{desc: "not set"},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			l := WrapListener(&stubListener{conn: &stubConn{}}, NewShutdownHelper(tt.opts...))
			conn, err := l.Accept()
			require.NoError(t, err)
			tc, ok := conn.(*TrackedConn)
			require.True(t, ok, "want a *TrackedConn, got %T", conn)
			assert.Equal(t, tt.wantIdle, tc.idleTimeout)
			assert.Equal(t, tt.wantIdleClose, tc.idleCloseTimeout)
			assert.Same(t, tt.wantCounters.closes, tc.idleCounters.closes)
			assert.Same(t, tt.wantCounters.hardCloses, tc.idleCounters.hardCloses)
		})
	}
}
