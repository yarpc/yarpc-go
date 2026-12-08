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
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// startCloseIdle starts closing tc once idle, as its idle timer does, and
// returns a channel closed once closeIdle returned.
func startCloseIdle(tc *TrackedConn) <-chan struct{} {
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
		assert.False(t, p.tc.idle.timer.Stop(), "must not restart the idle timeout once closing")
	})

	t.Run("active as the timeout fires", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		p.tc.ConnState(http.StateActive)
		p.tc.closeIdle()
		assert.False(t, p.tc.idle.closing.Load(), "must not close active connections")
	})

	t.Run("client acknowledges", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		done := startCloseIdle(p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// Streams opened with the ACK are served; the GOAWAY goes right after
		// it, before what follows in the same read.
		p.send(t, headersFrame(3), bytes.Join([][]byte{pingAck, headersFrame(5)}, nil))
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), pingAck, clientGoAway, headersFrame(5))
		assert.Equal(t, uint32(3), lastStreamID(p.tc), "must not count streams read after the GOAWAY")
		awaitDone(t, done, "must be done once the GOAWAY is injected")

		// The HTTP/2 server answers with the second GOAWAY.
		p.serverGoAway(3)
		assert.Equal(t, uint32(3), p.readGoAway(t))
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

	t.Run("first GOAWAY fails", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))
		require.NoError(t, p.client.Close())

		p.tc.closeIdle()
		assert.True(t, p.tc.idle.closing.Load())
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
		assert.Equal(t, uint32(3), p.readGoAway(t), "the shutdown must send the second GOAWAY")
		awaitDone(t, done, "must be done once the GOAWAY is injected")

		// The GOAWAY of the HTTP/2 server only repeats it.
		settingsAck := rawFrame(xhttp2.FrameSettings, xhttp2.FlagSettingsAck, 0, nil)
		go func() { _, _ = p.tc.Write(bytes.Join([][]byte{goAwayFrame(3), settingsAck}, nil)) }()
		f, err := p.fr.ReadFrame()
		require.NoError(t, err)
		assert.IsType(t, &xhttp2.SettingsFrame{}, f, "must drop the GOAWAY of the HTTP/2 server")
	})

	t.Run("idle after the first phase of a shutdown", func(t *testing.T) {
		t.Parallel()
		p := newIdlePipe(t, noIdleTimeout, headersFrame(1))

		startDrain(t, p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		p.send(t, pingAck)
		assert.Equal(t, uint32(1), p.readGoAway(t))

		// The HTTP/2 server still serves the connection: closing it once idle
		// takes the GOAWAY injected after the ACK read already.
		done := startCloseIdle(p.tc)
		p.awaitServed(t, settingsFrame(), headersFrame(1), pingAck, clientGoAway)
		awaitDone(t, done, "must be done once the GOAWAY is injected")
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
		n, ok := tc.readInjected(make([]byte, 1))
		assert.False(t, ok)
		assert.Zero(t, n)
	})
}

func TestTrackedConnIdleCloseShortReads(t *testing.T) {
	// The HTTP/2 server may read the injected GOAWAY and what follows it in
	// pieces.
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
	tests := []struct {
		desc string
		opts []ShutdownHelperOption
		want time.Duration
	}{
		{desc: "set", opts: []ShutdownHelperOption{IdleTimeout(time.Minute)}, want: time.Minute},
		{desc: "not set"},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			l := WrapListener(&stubListener{conn: &stubConn{}}, NewShutdownHelper(tt.opts...))
			conn, err := l.Accept()
			require.NoError(t, err)
			tc, ok := conn.(*TrackedConn)
			require.True(t, ok, "want a *TrackedConn, got %T", conn)
			assert.Equal(t, tt.want, tc.idleTimeout)
		})
	}
}
