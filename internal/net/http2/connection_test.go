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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xhttp2 "golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

var errWrite = errors.New("great sadness")

// stubAddr is a [net.Addr] for tests.
type stubAddr string

func (a stubAddr) Network() string { return "stub" }
func (a stubAddr) String() string  { return string(a) }

// stubConn is a [net.Conn] that records the calls it receives, and fails
// each of them with err.
type stubConn struct {
	err      error
	calls    []string
	deadline time.Time
}

var _ net.Conn = (*stubConn)(nil)

func (c *stubConn) record(call string) { c.calls = append(c.calls, call) }

func (c *stubConn) Read(b []byte) (int, error) {
	c.record("Read")
	return copy(b, "read"), c.err
}

func (c *stubConn) Write(b []byte) (int, error) {
	c.record("Write")
	return len(b), c.err
}

func (c *stubConn) Close() error {
	c.record("Close")
	return c.err
}

func (c *stubConn) LocalAddr() net.Addr  { return stubAddr("local") }
func (c *stubConn) RemoteAddr() net.Addr { return stubAddr("remote") }

func (c *stubConn) SetDeadline(t time.Time) error {
	c.record("SetDeadline")
	c.deadline = t
	return c.err
}

func (c *stubConn) SetReadDeadline(t time.Time) error {
	c.record("SetReadDeadline")
	c.deadline = t
	return c.err
}

func (c *stubConn) SetWriteDeadline(t time.Time) error {
	c.record("SetWriteDeadline")
	c.deadline = t
	return c.err
}

// fakeConn is a [stubConn] that reads the given chunks, at most one per Read,
// and keeps what is written to it. Its failWrite-th Write fails, counting
// from 1.
type fakeConn struct {
	stubConn
	reads     [][]byte
	written   bytes.Buffer
	writes    int
	failWrite int
}

func (c *fakeConn) Read(b []byte) (int, error) {
	c.record("Read")
	if len(c.reads) == 0 {
		return 0, io.EOF
	}
	n := copy(b, c.reads[0])
	if c.reads[0] = c.reads[0][n:]; len(c.reads[0]) == 0 {
		c.reads = c.reads[1:]
	}
	return n, nil
}

func (c *fakeConn) Write(b []byte) (int, error) {
	c.record("Write")
	if c.writes++; c.writes == c.failWrite {
		return 0, errWrite
	}
	return c.written.Write(b)
}

// closeWriteConn is a [stubConn] that can be half-closed.
type closeWriteConn struct{ stubConn }

func (c *closeWriteConn) CloseWrite() error {
	c.record("CloseWrite")
	return c.err
}

// newTestConn returns an untracked [TrackedConn] over conn.
func newTestConn(conn net.Conn) *TrackedConn {
	return newTrackedConn(conn, nil).(*TrackedConn)
}

// newTrackedFakeConn returns a [TrackedConn] that the helper tracks, once it
// read the client preface followed by frames, and wrote the server preface.
func newTrackedFakeConn(t *testing.T, helper *recordingHelper, frames ...[]byte) (*TrackedConn, *fakeConn) {
	tc, conn := newTrackedFakeConnNoPreface(t, helper, frames...)
	_, err := tc.Write(settingsFrame())
	require.NoError(t, err)
	conn.written.Reset()
	conn.calls, conn.writes = nil, 0
	return tc, conn
}

// newTrackedFakeConnNoPreface is newTrackedFakeConn, before the server
// writes its preface.
func newTrackedFakeConnNoPreface(t *testing.T, helper *recordingHelper, frames ...[]byte) (*TrackedConn, *fakeConn) {
	return newFakeConnTrackedBy(t, helper.TrackConnection, frames...)
}

// newFakeConnTrackedBy returns a [TrackedConn] that fn tracks, once it read
// the client preface followed by frames.
func newFakeConnTrackedBy(t *testing.T, fn ConnectionTrackerFunc, frames ...[]byte) (*TrackedConn, *fakeConn) {
	conn := &fakeConn{reads: [][]byte{append([]byte(xhttp2.ClientPreface), bytes.Join(frames, nil)...)}}
	tc := newTrackedConn(conn, fn).(*TrackedConn)
	_, err := tc.Read(make([]byte, 1024))
	require.NoError(t, err)
	require.True(t, tc.tracked.Load(), "must be tracked")
	conn.calls = nil
	return tc, conn
}

// settingsFrame is an empty SETTINGS frame: the shortest server preface.
func settingsFrame() []byte {
	return rawFrame(xhttp2.FrameSettings, 0, 0, nil)
}

func headersFrame(streamID uint32) []byte {
	return rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, streamID, []byte{0x82})
}

// firstGoAway is what the first phase of the graceful shutdown writes.
func firstGoAway() []byte {
	return append(goAwayFrame(maxStreamID), pingFrame()...)
}

func TestNewTrackedConn(t *testing.T) {
	conn := &stubConn{}
	helper := &recordingHelper{}
	got := newTrackedConn(conn, helper.TrackConnection)

	tc, ok := got.(*TrackedConn)
	require.True(t, ok, "must return a *TrackedConn, got %T", got)
	assert.Same(t, conn, tc.conn, "must wrap the given connection")
	require.NotNil(t, tc.trackFn, "must keep the given tracker func")
	assert.NotNil(t, tc.pingAcked)
	assert.False(t, isClosed(tc.done()), "must not be done before Close")
	assert.False(t, tc.tracked.Load(), "must not be tracked before reading the client preface")

	tc.trackFn(tc)
	assert.Equal(t, []net.Conn{tc}, helper.trackedConns(), "trackFn must be the given tracker func")
	assert.Empty(t, conn.calls, "construction must not touch the connection")
}

func TestNoopTrackerFunc(t *testing.T) {
	conn := &stubConn{}
	assert.Nil(t, noopTrackerFunc(nil), "must not track")
	assert.Nil(t, noopTrackerFunc(conn), "must not track")
	assert.Empty(t, conn.calls, "noopTrackerFunc must not touch the connection")
}

func TestTrackedConnForwards(t *testing.T) {
	deadline := time.Unix(1700000000, 0)

	tests := []struct {
		desc string
		call func(net.Conn) (int, error) // n is ignored when not meaningful
		n    int
	}{
		{
			desc: "Read",
			call: func(c net.Conn) (int, error) { return c.Read(make([]byte, 8)) },
			n:    len("read"),
		},
		{
			desc: "Write",
			call: func(c net.Conn) (int, error) { return c.Write([]byte("hello")) },
			n:    len("hello"),
		},
		{
			desc: "Close",
			call: func(c net.Conn) (int, error) { return 0, c.Close() },
		},
		{
			desc: "SetDeadline",
			call: func(c net.Conn) (int, error) { return 0, c.SetDeadline(deadline) },
		},
		{
			desc: "SetReadDeadline",
			call: func(c net.Conn) (int, error) { return 0, c.SetReadDeadline(deadline) },
		},
		{
			desc: "SetWriteDeadline",
			call: func(c net.Conn) (int, error) { return 0, c.SetWriteDeadline(deadline) },
		},
	}

	for _, tt := range tests {
		for _, wantErr := range []error{nil, errWrite} {
			name := tt.desc + "/success"
			if wantErr != nil {
				name = tt.desc + "/error"
			}
			t.Run(name, func(t *testing.T) {
				conn := &stubConn{err: wantErr}
				tc := newTrackedConn(conn, noopTrackerFunc)

				n, err := tt.call(tc)
				assert.Equal(t, wantErr, err, "must return the connection's error")
				assert.Equal(t, tt.n, n, "must return the connection's byte count")
				assert.Equal(t, []string{tt.desc}, conn.calls, "must forward exactly one call")
				if tt.desc[:3] == "Set" {
					assert.Equal(t, deadline, conn.deadline, "must forward the deadline")
				}
			})
		}
	}
}

func TestTrackedConnAddrs(t *testing.T) {
	conn := &stubConn{}
	tc := newTrackedConn(conn, noopTrackerFunc)

	assert.Equal(t, stubAddr("local"), tc.LocalAddr())
	assert.Equal(t, stubAddr("remote"), tc.RemoteAddr())
}

func TestTrackedConnCloseWrite(t *testing.T) {
	t.Run("unsupported", func(t *testing.T) {
		conn := &stubConn{err: errWrite}
		assert.NoError(t, newTestConn(conn).CloseWrite())
		assert.Empty(t, conn.calls)
	})

	for _, wantErr := range []error{nil, errWrite} {
		conn := &closeWriteConn{stubConn{err: wantErr}}
		assert.Equal(t, wantErr, newTestConn(conn).CloseWrite(), "must return the connection's error")
		assert.Equal(t, []string{"CloseWrite"}, conn.calls, "must forward exactly one call")
	}

	t.Run("TCP", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()
		client, err := net.Dial("tcp", l.Addr().String())
		require.NoError(t, err)
		defer client.Close()
		server, err := l.Accept()
		require.NoError(t, err)
		tc := newTestConn(server)
		defer tc.Close()

		require.NoError(t, tc.CloseWrite())
		_, err = client.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF, "the client must see the write side close")
		_, err = client.Write([]byte("x"))
		require.NoError(t, err)
		_, err = io.ReadFull(tc, make([]byte, 1))
		assert.NoError(t, err, "the read side must remain open")
	})
}

func TestTrackedConnOverPipe(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()

	helper := &recordingHelper{}
	tc := newTrackedConn(server, helper.TrackConnection)

	t.Run("write", func(t *testing.T) {
		go func() { _, _ = tc.Write([]byte("PING")) }()
		buf := make([]byte, 4)
		_, err := io.ReadFull(client, buf)
		require.NoError(t, err)
		assert.Equal(t, "PING", string(buf))
	})

	t.Run("read", func(t *testing.T) {
		go func() { _, _ = client.Write([]byte("PONG")) }()
		buf := make([]byte, 4)
		_, err := io.ReadFull(tc, buf)
		require.NoError(t, err)
		assert.Equal(t, "PONG", string(buf))
	})

	t.Run("read deadline", func(t *testing.T) {
		require.NoError(t, tc.SetReadDeadline(time.Now().Add(-time.Second)))
		_, err := tc.Read(make([]byte, 1))
		assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
		require.NoError(t, tc.SetDeadline(time.Time{}))
	})

	t.Run("close", func(t *testing.T) {
		require.NoError(t, tc.Close())
		_, err := tc.Write([]byte("x"))
		assert.ErrorIs(t, err, io.ErrClosedPipe, "writes must fail once closed")
		_, err = client.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF, "the peer must see the connection close")
	})

	assert.Empty(t, helper.trackedConns(), "must not track a connection that is not HTTP/2")
}

func TestTrackedConnTracking(t *testing.T) {
	preface := []byte(xhttp2.ClientPreface)
	withFrames := func(frames ...[]byte) []byte {
		return append(append([]byte(nil), preface...), bytes.Join(frames, nil)...)
	}
	byteByByte := func(b []byte) [][]byte {
		chunks := make([][]byte, len(b))
		for i := range b {
			chunks[i] = b[i : i+1]
		}
		return chunks
	}

	tests := []struct {
		desc      string
		reads     [][]byte
		refuse    bool // the helper does not track
		noTrackFn bool

		wantAsked        bool // trackFn called
		wantTracked      bool
		wantLastStreamID uint32
	}{
		{
			desc:  "HTTP/1.1",
			reads: [][]byte{[]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")},
		},
		{
			desc:  "HTTP/1.1 sharing the method prefix",
			reads: [][]byte{[]byte("PRI * HTTP/1.1\r\n\r\n")},
		},
		{
			desc:  "client preface diverging past the first read",
			reads: [][]byte{preface[:10], []byte("HTTP/1.1\r\n\r\n")},
		},
		{
			desc:        "client preface",
			reads:       [][]byte{preface},
			wantAsked:   true,
			wantTracked: true,
		},
		{
			desc:        "client preface split",
			reads:       [][]byte{preface[:3], preface[3:20], preface[20:]},
			wantAsked:   true,
			wantTracked: true,
		},
		{
			desc:        "client preface byte by byte",
			reads:       byteByByte(preface),
			wantAsked:   true,
			wantTracked: true,
		},
		{
			desc:             "client preface and frames",
			reads:            [][]byte{withFrames(headersFrame(1), headersFrame(3), rawFrame(xhttp2.FrameData, 0, 3, []byte("hi")))},
			wantAsked:        true,
			wantTracked:      true,
			wantLastStreamID: 3,
		},
		{
			desc:             "frames in later reads",
			reads:            append([][]byte{preface}, byteByByte(bytes.Join([][]byte{headersFrame(1), headersFrame(5)}, nil))...),
			wantAsked:        true,
			wantTracked:      true,
			wantLastStreamID: 5,
		},
		{
			desc:      "refused by the helper",
			reads:     [][]byte{withFrames(headersFrame(1))},
			refuse:    true,
			wantAsked: true,
		},
		{
			desc:      "no tracker func",
			reads:     [][]byte{withFrames(headersFrame(1))},
			noTrackFn: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			want := bytes.Join(tt.reads, nil)
			conn := &fakeConn{reads: tt.reads}
			helper := &recordingHelper{refuse: tt.refuse}
			var fn ConnectionTrackerFunc = helper.TrackConnection
			if tt.noTrackFn {
				fn = nil
			}
			tc := newTrackedConn(conn, fn).(*TrackedConn)

			var got []byte
			buf := make([]byte, 64)
			for {
				n, err := tc.Read(buf)
				got = append(got, buf[:n]...)
				if err != nil {
					require.ErrorIs(t, err, io.EOF)
					break
				}
			}
			assert.Equal(t, want, got, "must read everything unchanged")

			if tt.wantAsked {
				assert.Equal(t, []net.Conn{tc}, helper.trackedConns(), "must ask to be tracked once")
			} else {
				assert.Empty(t, helper.trackedConns(), "must not ask to be tracked")
			}
			assert.Equal(t, tt.wantTracked, tc.tracked.Load())
			assert.Equal(t, tt.wantLastStreamID, tc.lastStreamID)
		})
	}
}

func TestTrackedConnTrackAfterClose(t *testing.T) {
	conn := &fakeConn{reads: [][]byte{[]byte(xhttp2.ClientPreface)}}
	helper := &recordingHelper{}
	tc := newTrackedConn(conn, helper.TrackConnection).(*TrackedConn)

	require.NoError(t, tc.Close())
	n, err := tc.Read(make([]byte, 64))
	assert.ErrorIs(t, err, net.ErrClosed)
	assert.Zero(t, n, "must not serve what a closed connection read")
	assert.Empty(t, helper.trackedConns(), "must not track a closed connection")
	assert.False(t, tc.tracked.Load())
}

func TestTrackedConnRefusedByClosing(t *testing.T) {
	preface := []byte(xhttp2.ClientPreface)

	t.Run("not tracked", func(t *testing.T) {
		conn := &fakeConn{reads: [][]byte{append(preface, headersFrame(1)...)}}
		var tc *TrackedConn
		tc = newTrackedConn(conn, func(c net.Conn) func() {
			assert.True(t, tc.tracked.Load(), "must be tracked while trackFn runs")
			require.NoError(t, c.Close(), "closing from trackFn must not deadlock")
			return nil
		}).(*TrackedConn)

		n, err := tc.Read(make([]byte, 64))
		assert.ErrorIs(t, err, net.ErrClosed, "the server must not serve a refused connection")
		assert.Zero(t, n)
		assert.False(t, tc.tracked.Load())
		assert.True(t, isClosed(tc.done()))
	})

	t.Run("closed while tracked", func(t *testing.T) {
		conn := &fakeConn{reads: [][]byte{preface}}
		untracked := 0
		tc := newTrackedConn(conn, func(c net.Conn) func() {
			require.NoError(t, c.Close()) // as by another goroutine, before trackFn returns
			return func() { untracked++ }
		}).(*TrackedConn)

		_, err := tc.Read(make([]byte, 64))
		assert.ErrorIs(t, err, net.ErrClosed)
		assert.Equal(t, 1, untracked, "must untrack what Close could not")
		require.NoError(t, tc.Close())
		assert.Equal(t, 1, untracked, "must untrack once")
		assert.False(t, tc.tracked.Load())
	})
}

func TestTrackedConnClose(t *testing.T) {
	t.Run("untracked", func(t *testing.T) {
		conn := &fakeConn{}
		tc := newTestConn(conn)
		assert.False(t, tc.startShutdown(), "must not shut down an untracked connection")

		require.NoError(t, tc.Close())
		require.NoError(t, tc.Close(), "closing again must be a no-op")
		assert.Equal(t, []string{"Close"}, conn.calls, "must close the connection once")
		assert.True(t, isClosed(tc.done()))
	})

	t.Run("error", func(t *testing.T) {
		conn := &stubConn{err: errWrite}
		tc := newTestConn(conn)
		assert.Equal(t, errWrite, tc.Close(), "must return the connection's error")
		assert.True(t, isClosed(tc.done()))
	})

	t.Run("tracked", func(t *testing.T) {
		helper := &recordingHelper{}
		tc, conn := newTrackedFakeConn(t, helper, headersFrame(7))

		require.NoError(t, tc.Close())
		require.NoError(t, tc.Close())
		assert.Equal(t, []string{"Close"}, conn.calls, "must not write when not shutting down")
		assert.Equal(t, []net.Conn{tc}, helper.untrackedConns(), "must untrack once")
		assert.True(t, isClosed(tc.done()))
	})

	t.Run("shutting down", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(7))
		tc.shuttingDown.Store(true) // as shutdown does, before draining

		require.NoError(t, tc.Close())
		assert.Equal(t, append(firstGoAway(), goAwayFrame(7)...), conn.written.Bytes(),
			"must write both GOAWAY frames before closing")
		assert.Equal(t, []string{"SetWriteDeadline", "Write", "Close"}, conn.calls)
		assert.WithinDuration(t, time.Now().Add(closeWriteTimeout), conn.deadline, closeWriteTimeout)
	})

	t.Run("shutting down after the first GOAWAY", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(7))
		tc.shuttingDown.Store(true)
		require.NoError(t, tc.advance(goAwayFirst))

		require.NoError(t, tc.Close())
		assert.Equal(t, append(firstGoAway(), goAwayFrame(7)...), conn.written.Bytes(),
			"must only write the second GOAWAY before closing")
	})

	t.Run("no GOAWAY once closed", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(7))
		require.NoError(t, tc.Close())

		assert.ErrorIs(t, tc.advance(goAwayFirst), net.ErrClosed)
		over, err := tc.advanceFirst()
		assert.ErrorIs(t, err, net.ErrClosed)
		assert.False(t, over)
		assert.Empty(t, conn.written.Bytes(), "must not write once closed")
		assert.Equal(t, goAwayNone, tc.goAway)
	})

	t.Run("shutting down during a write", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{})
		tc.shuttingDown.Store(true)

		tc.wmu.Lock()
		require.NoError(t, tc.Close(), "must not wait on the write in progress")
		tc.wmu.Unlock()
		assert.Equal(t, []string{"Close"}, conn.calls)
	})

	t.Run("stops reading before writing second GOAWAY", func(t *testing.T) {
		// Simulate the race where the underlying Read returns a new HEADERS
		// frame right as Close writes the second GOAWAY(1). Close must prevent
		// Read from handing stream 3 to the HTTP/2 server once GOAWAY(1) is
		// chosen.
		readEntered := make(chan struct{})
		releaseRead := make(chan struct{})
		conn := &gatedReadConn{
			reads:       [][]byte{append([]byte(xhttp2.ClientPreface), headersFrame(1)...)},
			gatedRead:   headersFrame(3),
			readEntered: readEntered,
			releaseRead: releaseRead,
		}
		tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
		buf := make([]byte, 1024)
		_, err := tc.Read(buf)
		require.NoError(t, err)
		require.True(t, tc.tracked.Load())
		_, err = tc.Write(settingsFrame())
		require.NoError(t, err)
		conn.written.Reset()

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

		tc.shuttingDown.Store(true)
		require.NoError(t, tc.Close())
		assert.Equal(t, append(firstGoAway(), goAwayFrame(1)...), conn.written.Bytes(),
			"Close must advertise lastStreamID=1")

		close(releaseRead)
		res := <-readRes
		assert.ErrorIs(t, res.err, net.ErrClosed,
			"Read must not deliver stream 3 to the HTTP/2 server after Close wrote GOAWAY(1)")
		assert.Zero(t, res.n)

		// Subsequent Read calls must also stop immediately without reading conn.
		n, err := tc.Read(make([]byte, 1024))
		assert.ErrorIs(t, err, net.ErrClosed)
		assert.Zero(t, n)
	})
}

// gatedReadConn serves initial reads immediately, then blocks the next Read on
// releaseRead and returns gatedRead even if Close was called in the meantime
// (modeling a kernel Read returning bytes concurrently with Close).
type gatedReadConn struct {
	stubConn
	mu          sync.Mutex
	reads       [][]byte
	gatedRead   []byte
	readEntered chan struct{}
	releaseRead chan struct{}
	gated       bool
	written     bytes.Buffer
}

func (c *gatedReadConn) Read(b []byte) (int, error) {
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
	if !c.gated {
		c.gated = true
		c.mu.Unlock()
		close(c.readEntered)
		<-c.releaseRead
		return copy(b, c.gatedRead), nil
	}
	c.mu.Unlock()
	return 0, io.EOF
}

func (c *gatedReadConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written.Write(b)
}

func (c *gatedReadConn) Close() error { return nil }

func TestTrackedConnWrite(t *testing.T) {
	data := rawFrame(xhttp2.FrameData, 0, 1, []byte("hello"))
	serverGoAway := goAwayFrame(3)
	secondGoAway := func(tc *TrackedConn) {
		tc.lastStreamID = 3
		require.NoError(t, tc.advance(goAwaySecond))
	}
	var errGoAway bytes.Buffer
	require.NoError(t, xhttp2.NewFramer(&errGoAway, nil).WriteGoAway(3, xhttp2.ErrCodeProtocol, nil))
	var errGoAway5 bytes.Buffer
	require.NoError(t, xhttp2.NewFramer(&errGoAway5, nil).WriteGoAway(5, xhttp2.ErrCodeProtocol, nil))
	var debugGoAway bytes.Buffer
	require.NoError(t, xhttp2.NewFramer(&debugGoAway, nil).WriteGoAway(3, xhttp2.ErrCodeNo, []byte("debug-data")))
	headerBlockStart := rawFrame(xhttp2.FrameHeaders, 0, 1, []byte{0x82})
	headerBlockEnd := rawFrame(xhttp2.FrameContinuation, xhttp2.FlagContinuationEndHeaders, 1, []byte{0x84})
	cat := func(frames ...[]byte) []byte { return bytes.Join(frames, nil) }

	t.Run("untracked", func(t *testing.T) {
		conn := &fakeConn{}
		tc := newTestConn(conn)

		n, err := tc.Write(cat(data, serverGoAway))
		require.NoError(t, err)
		assert.Equal(t, len(data)+len(serverGoAway), n)
		assert.Equal(t, cat(data, serverGoAway), conn.written.Bytes(), "must write unchanged")
		assert.Equal(t, goAwayNone, tc.goAway, "must not follow frames")
	})

	t.Run("frames", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{})
		b := cat(rawFrame(xhttp2.FrameSettings, 0, 0, nil), headersFrame(1), data)

		n, err := tc.Write(b)
		require.NoError(t, err)
		assert.Equal(t, len(b), n)
		assert.Equal(t, b, conn.written.Bytes(), "must write unchanged")
		assert.Equal(t, []string{"Write"}, conn.calls, "must write at once")
	})

	t.Run("frame header split across three writes", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{})
		for _, chunk := range [][]byte{data[:3], data[3:6], data[6:]} {
			n, err := tc.Write(chunk)
			require.NoError(t, err)
			assert.Equal(t, len(chunk), n)
		}
		assert.Equal(t, data, conn.written.Bytes())
		assert.Equal(t, goAwayNone, tc.goAway)
		assert.Empty(t, tc.pending)
	})

	tests := []struct {
		desc   string
		before func(*TrackedConn)
		writes [][]byte
		want   []byte
		state  goAwayState // zero for goAwaySecond: the server GOAWAY takes the place of the second
	}{
		{
			desc:   "server GOAWAY",
			writes: [][]byte{cat(data, serverGoAway, data)},
			want:   cat(data, firstGoAway(), serverGoAway, data),
		},
		{
			desc:   "server GOAWAY first",
			writes: [][]byte{serverGoAway},
			want:   cat(firstGoAway(), serverGoAway),
		},
		{
			desc:   "server GOAWAY twice",
			writes: [][]byte{cat(serverGoAway, goAwayFrame(1))},
			want:   cat(firstGoAway(), serverGoAway, goAwayFrame(1)),
		},
		{
			desc:   "server GOAWAY in a later write",
			writes: [][]byte{data, serverGoAway, goAwayFrame(1)},
			want:   cat(data, firstGoAway(), serverGoAway, goAwayFrame(1)),
		},
		{
			desc:   "server GOAWAY after the first GOAWAY",
			before: func(tc *TrackedConn) { require.NoError(t, tc.advance(goAwayFirst)) },
			writes: [][]byte{serverGoAway},
			want:   cat(firstGoAway(), serverGoAway),
		},
		{
			desc:   "server GOAWAY header split",
			writes: [][]byte{serverGoAway[:4], serverGoAway[4:]},
			want:   cat(firstGoAway(), serverGoAway),
		},
		{
			desc:   "server GOAWAY split across three writes",
			writes: [][]byte{serverGoAway[:10], serverGoAway[10:14], serverGoAway[14:]},
			want:   cat(firstGoAway(), serverGoAway),
		},
		{
			desc: "server GOAWAY header split, first GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				require.NoError(t, tc.advance(goAwayFirst))
			},
			writes: [][]byte{cat(data[5:], serverGoAway[:4]), serverGoAway[4:]},
			want:   cat(data, firstGoAway(), serverGoAway), // must preserve queued first GOAWAY at boundary before split server GOAWAY
		},
		{
			desc: "first GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				require.NoError(t, tc.advance(goAwayFirst))
			},
			writes: [][]byte{data[5 : frameHeaderLen+2], data[frameHeaderLen+2:]},
			want:   cat(data, firstGoAway()),
			state:  goAwayFirst,
		},
		{
			desc: "first GOAWAY pending, then server GOAWAY",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				require.NoError(t, tc.advance(goAwayFirst))
			},
			writes: [][]byte{cat(data[5:], serverGoAway)},
			want:   cat(data, firstGoAway(), serverGoAway),
		},
		{
			desc: "first GOAWAY pending, writes starting and ending within frames",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				require.NoError(t, tc.advance(goAwayFirst))
			},
			writes: [][]byte{cat(data[5:], data, data[:frameHeaderLen+2]), data[frameHeaderLen+2:]},
			want:   cat(data, firstGoAway(), data, data), // must write it at the first frame boundary
			state:  goAwayFirst,
		},
		{
			desc:   "repeated server GOAWAY after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{cat(data, serverGoAway, data)},
			want:   cat(firstGoAway(), serverGoAway, data, data),
		},
		{
			desc:   "higher server GOAWAY after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{goAwayFrame(5)},
			want:   cat(firstGoAway(), serverGoAway), // a last stream ID must not rise
		},
		{
			desc:   "lower server GOAWAY after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{goAwayFrame(1)},
			want:   cat(firstGoAway(), serverGoAway, goAwayFrame(1)),
		},
		{
			desc:   "lower server GOAWAY after the second GOAWAY, then repeated",
			before: secondGoAway,
			writes: [][]byte{goAwayFrame(1), goAwayFrame(1)},
			want:   cat(firstGoAway(), serverGoAway, goAwayFrame(1)), // sentLastStreamID lowered to 1
		},
		{
			desc:   "server GOAWAY with an error after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{errGoAway.Bytes()},
			want:   cat(firstGoAway(), serverGoAway, errGoAway.Bytes()),
		},
		{
			desc:   "repeated server GOAWAY split after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{serverGoAway[:frameHeaderLen+2], serverGoAway[frameHeaderLen+2:]},
			want:   cat(firstGoAway(), serverGoAway), // split duplicate must still be dropped
		},
		{
			desc:   "higher server GOAWAY split after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{goAwayFrame(5)[:frameHeaderLen+2], goAwayFrame(5)[frameHeaderLen+2:]},
			want:   cat(firstGoAway(), serverGoAway), // a split server GOAWAY must not raise lastStreamID
		},
		{
			desc:   "higher server GOAWAY header split after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{goAwayFrame(5)[:4], goAwayFrame(5)[4:]},
			want:   cat(firstGoAway(), serverGoAway),
		},
		{
			desc:   "lower server GOAWAY split after the second GOAWAY, then repeated",
			before: secondGoAway,
			writes: [][]byte{goAwayFrame(1)[:frameHeaderLen+2], goAwayFrame(1)[frameHeaderLen+2:], goAwayFrame(1)},
			want:   cat(firstGoAway(), serverGoAway, goAwayFrame(1)), // lowers sentLastStreamID across split writes
		},
		{
			desc:   "higher server error GOAWAY split after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{errGoAway5.Bytes()[:frameHeaderLen+2], errGoAway5.Bytes()[frameHeaderLen+2:]},
			want:   cat(firstGoAway(), serverGoAway, errGoAway.Bytes()), // preserves error code while clamping lastStreamID to 3
		},
		{
			desc:   "repeated server GOAWAY with debug data split after the second GOAWAY",
			before: secondGoAway,
			writes: [][]byte{debugGoAway.Bytes()[:frameHeaderLen+2], debugGoAway.Bytes()[frameHeaderLen+2 : goAwayFrameLen+2], cat(debugGoAway.Bytes()[goAwayFrameLen+2:], data)},
			want:   cat(firstGoAway(), serverGoAway, data), // drops full split GOAWAY including debug data, keeps trailing frame
		},
		{
			desc: "repeated server GOAWAY, second GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{cat(data[5:], serverGoAway)},
			want:   cat(data, firstGoAway(), serverGoAway),
		},
		{
			desc: "lower server GOAWAY, second GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{cat(data[5:], goAwayFrame(1))},
			want:   cat(data, firstGoAway(), goAwayFrame(1)), // server's lower lastStreamID overrides pending second GOAWAY
		},
		{
			desc: "server error GOAWAY, second GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{cat(data[5:], errGoAway.Bytes())},
			want:   cat(data, firstGoAway(), errGoAway.Bytes()), // must not flush NO_ERROR GOAWAY after error GOAWAY
		},
		{
			desc: "server GOAWAY split, second GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{cat(data[5:], serverGoAway[:frameHeaderLen+2]), serverGoAway[frameHeaderLen+2:]},
			want:   cat(data, firstGoAway(), serverGoAway), // must preserve queued first GOAWAY and drop pending second
		},
		{
			desc: "lower server GOAWAY split, second GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{cat(data[5:], goAwayFrame(1)[:frameHeaderLen+2]), goAwayFrame(1)[frameHeaderLen+2:]},
			want:   cat(data, firstGoAway(), goAwayFrame(1)),
		},
		{
			desc: "server error GOAWAY split, second GOAWAY pending",
			before: func(tc *TrackedConn) {
				_, err := tc.Write(data[:5])
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{cat(data[5:], errGoAway.Bytes()[:frameHeaderLen+2]), errGoAway.Bytes()[frameHeaderLen+2:]},
			want:   cat(data, firstGoAway(), errGoAway.Bytes()),
		},
		{
			desc: "second GOAWAY pending in a header block",
			before: func(tc *TrackedConn) {
				require.NoError(t, tc.advance(goAwayFirst))
				_, err := tc.Write(headerBlockStart)
				require.NoError(t, err)
				secondGoAway(tc)
			},
			writes: [][]byte{headerBlockEnd},
			want:   cat(firstGoAway(), headerBlockStart, headerBlockEnd, serverGoAway),
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			if tt.before != nil {
				tt.before(tc)
			}
			for _, b := range tt.writes {
				n, err := tc.Write(b)
				require.NoError(t, err)
				assert.Equal(t, len(b), n, "must report the bytes of b written")
			}
			assert.Equal(t, tt.want, conn.written.Bytes())
			if tt.state == goAwayNone {
				tt.state = goAwaySecond
			}
			assert.Equal(t, tt.state, tc.goAway)
			assert.Empty(t, tc.pending)
		})
	}

	t.Run("errors", func(t *testing.T) {
		b := cat(data, serverGoAway)
		for failWrite, wantN := range map[int]int{1: 0, 2: len(data), 3: len(data)} {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			conn.failWrite = failWrite

			n, err := tc.Write(b)
			assert.Equal(t, errWrite, err, "write %d must fail", failWrite)
			assert.Equal(t, wantN, n, "write %d must count the bytes of b written", failWrite)
			assert.Equal(t, failWrite, conn.writes, "must stop writing on error")
		}

		t.Run("split server GOAWAY write error", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			n, err := tc.Write(serverGoAway[:10])
			require.NoError(t, err)
			require.Equal(t, 10, n)

			conn.failWrite = 1
			n, err = tc.Write(serverGoAway[10:])
			assert.Equal(t, errWrite, err)
			assert.Zero(t, n)
		})

		t.Run("split non-GOAWAY header write error", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			n, err := tc.Write(data[:4])
			require.NoError(t, err)
			require.Equal(t, 4, n)

			conn.failWrite = 1
			n, err = tc.Write(data[4:])
			assert.Equal(t, errWrite, err)
			assert.Zero(t, n)
		})

		t.Run("passthru error before trailing partial header", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			conn.failWrite = 1
			n, err := tc.Write(cat(data, data[:4]))
			assert.Equal(t, errWrite, err)
			assert.Zero(t, n)
		})

		t.Run("first GOAWAY pending at a frame boundary within a write", func(t *testing.T) {
			// Writes: 1 = the rest of the first frame, 2 = the first GOAWAY, 3 = the next frame.
			for failWrite, wantN := range map[int]int{1: 0, 2: len(data) - frameHeaderLen} {
				tc, conn := newTrackedFakeConn(t, &recordingHelper{})
				_, err := tc.Write(data[:frameHeaderLen])
				require.NoError(t, err)
				require.NoError(t, tc.advance(goAwayFirst))
				conn.writes, conn.failWrite = 0, failWrite

				n, err := tc.Write(cat(data[frameHeaderLen:], data))
				assert.Equal(t, errWrite, err, "write %d must fail", failWrite)
				assert.Equal(t, wantN, n, "write %d must count the bytes of b written", failWrite)
				assert.Equal(t, failWrite, conn.writes, "must stop writing on error")
			}
		})

		t.Run("short write on split non-GOAWAY header retains bytes and stays off boundary", func(t *testing.T) {
			for _, limit := range []int{2, 6} {
				t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
					conn := &shortWriteConn{}
					tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
					tc.tracked.Store(true)
					tc.prefaceSent = true

					frame := rawFrame(xhttp2.FrameSettings, xhttp2.FlagSettingsAck, 0, nil)
					n, err := tc.Write(frame[:4])
					require.NoError(t, err)
					require.Equal(t, 4, n)

					conn.setLimit(limit, os.ErrDeadlineExceeded)
					n, err = tc.Write(frame[4:])
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
					assert.Equal(t, max(0, limit-4), n)

					tc.wmu.Lock()
					atBoundary := tc.atBoundaryLocked()
					tc.wmu.Unlock()
					assert.False(t, atBoundary, "must not report frame boundary after short write of buffered header")

					// Closing/writing owed GOAWAY mid-truncated-header must not corrupt the wire.
					tc.writeOwedFrames()
					assert.Equal(t, limit, conn.written.Len(), "writeOwedFrames must not inject GOAWAY into truncated frame")

					// Retrying the unwritten tail must complete the exact frame, then flush pending GOAWAYs.
					m, err := tc.Write(frame[4+n:])
					require.NoError(t, err)
					assert.Equal(t, len(frame)-4-n, m)
					assert.Equal(t, cat(frame, firstGoAway(), goAwayFrame(0)), conn.written.Bytes())
				})
			}
		})

		t.Run("short write on passthrough frame rewinds scanner for retry", func(t *testing.T) {
			for _, limit := range []int{5, frameHeaderLen + 2} {
				t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
					conn := &shortWriteConn{}
					tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
					tc.tracked.Store(true)
					tc.prefaceSent = true

					conn.setLimit(limit, os.ErrDeadlineExceeded)
					n, err := tc.Write(data)
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
					require.Equal(t, limit, n)

					tc.wmu.Lock()
					atBoundary := tc.atBoundaryLocked()
					tc.wmu.Unlock()
					assert.False(t, atBoundary, "must not report frame boundary after short passthrough write")

					tc.writeOwedFrames()
					assert.Equal(t, limit, conn.written.Len(), "writeOwedFrames must not inject GOAWAY mid-frame")

					m, err := tc.Write(data[n:])
					require.NoError(t, err)
					assert.Equal(t, len(data)-n, m)
					assert.Equal(t, cat(data, firstGoAway(), goAwayFrame(0)), conn.written.Bytes())
				})
			}
		})

		t.Run("short write on server GOAWAY retains state for retry", func(t *testing.T) {
			t.Run("split prefix short write before prev", func(t *testing.T) {
				conn := &shortWriteConn{}
				tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
				tc.tracked.Store(true)
				tc.prefaceSent = true

				n, err := tc.Write(serverGoAway[:10])
				require.NoError(t, err)
				require.Equal(t, 10, n)

				// Write 1 = firstGoAway succeeds; Write 2 = serverGoAway short-writes 2 bytes.
				conn.setLimitAtWrite(2, 2, os.ErrDeadlineExceeded)
				n, err = tc.Write(serverGoAway[10:])
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				assert.Zero(t, n)

				tc.wmu.Lock()
				atBoundary := tc.atBoundaryLocked()
				tc.wmu.Unlock()
				assert.False(t, atBoundary, "must not report frame boundary after short write of server GOAWAY")

				m, err := tc.Write(serverGoAway[10:])
				require.NoError(t, err)
				assert.Equal(t, len(serverGoAway)-10, m)
				assert.Equal(t, cat(firstGoAway(), serverGoAway), conn.written.Bytes())
			})

			t.Run("single write short write on server GOAWAY", func(t *testing.T) {
				conn := &shortWriteConn{}
				tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
				tc.tracked.Store(true)
				tc.prefaceSent = true

				// Write 1 = firstGoAway succeeds; Write 2 = serverGoAway short-writes 5 bytes.
				conn.setLimitAtWrite(2, 5, os.ErrDeadlineExceeded)
				n, err := tc.Write(serverGoAway)
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				assert.Equal(t, 5, n)

				tc.wmu.Lock()
				atBoundary := tc.atBoundaryLocked()
				tc.wmu.Unlock()
				assert.False(t, atBoundary)

				m, err := tc.Write(serverGoAway[n:])
				require.NoError(t, err)
				assert.Equal(t, len(serverGoAway)-n, m)
				assert.Equal(t, cat(firstGoAway(), serverGoAway), conn.written.Bytes())
			})

			t.Run("clamped error GOAWAY short write across retry", func(t *testing.T) {
				conn := &shortWriteConn{}
				tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
				tc.tracked.Store(true)
				tc.prefaceSent = true
				secondGoAway(tc)
				conn.written.Reset()

				raw := errGoAway5.Bytes()
				n, err := tc.Write(raw[:10])
				require.NoError(t, err)
				require.Equal(t, 10, n)

				conn.setLimit(11, os.ErrDeadlineExceeded)
				n, err = tc.Write(raw[10:])
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				assert.Equal(t, 1, n)

				m, err := tc.Write(raw[11:])
				require.NoError(t, err)
				assert.Equal(t, len(raw)-11, m)
				assert.Equal(t, errGoAway.Bytes(), conn.written.Bytes())
			})

			t.Run("clamped error GOAWAY does not corrupt LastStreamID on mid-ID short write", func(t *testing.T) {
				const (
					sentLast   uint32 = 0x01010103
					higherLast uint32 = 0x02000001
				)
				var higherErrGA, wantClampedGA bytes.Buffer
				require.NoError(t, xhttp2.NewFramer(&higherErrGA, nil).WriteGoAway(higherLast, xhttp2.ErrCodeProtocol, nil))
				require.NoError(t, xhttp2.NewFramer(&wantClampedGA, nil).WriteGoAway(sentLast, xhttp2.ErrCodeProtocol, nil))
				raw := higherErrGA.Bytes()

				for _, splitAt := range []int{10, 11, 12} {
					t.Run(fmt.Sprintf("single-write/split=%d", splitAt), func(t *testing.T) {
						conn := &shortWriteConn{}
						tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
						tc.tracked.Store(true)
						tc.prefaceSent = true
						tc.lastStreamID = sentLast
						require.NoError(t, tc.advance(goAwaySecond))
						conn.written.Reset()

						conn.setLimit(splitAt, os.ErrDeadlineExceeded)
						n, err := tc.Write(raw)
						require.ErrorIs(t, err, os.ErrDeadlineExceeded)
						require.Equal(t, splitAt, n)

						m, err := tc.Write(raw[n:])
						require.NoError(t, err)
						assert.Equal(t, len(raw)-n, m)
						assert.Equal(t, wantClampedGA.Bytes(), conn.written.Bytes(),
							"clamped LastStreamID must not mix high bytes of sentLastStreamID with low bytes of serverLast")
					})
				}

				t.Run("split-write zero-byte failure then retry", func(t *testing.T) {
					conn := &shortWriteConn{}
					tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
					tc.tracked.Store(true)
					tc.prefaceSent = true
					tc.lastStreamID = sentLast
					require.NoError(t, tc.advance(goAwaySecond))
					conn.written.Reset()

					n, err := tc.Write(raw[:11])
					require.NoError(t, err)
					require.Equal(t, 11, n)

					conn.setLimit(0, os.ErrDeadlineExceeded)
					n, err = tc.Write(raw[11:])
					require.ErrorIs(t, err, os.ErrDeadlineExceeded)
					assert.Zero(t, n)

					m, err := tc.Write(raw[11:])
					require.NoError(t, err)
					assert.Equal(t, len(raw)-11, m)
					assert.Equal(t, wantClampedGA.Bytes(), conn.written.Bytes(),
						"zero-byte failure must not leave tc.wbuf mutated for retry")
				})
			})

			t.Run("first GOAWAY timeout before server GOAWAY is retained for retry", func(t *testing.T) {
				conn := &shortWriteConn{}
				tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
				tc.tracked.Store(true)

				settings := settingsFrame()
				combined := cat(settings, serverGoAway)
				// Write 1 = settings succeeds (9B); Write 2 = firstGoAway times out with 0 bytes written.
				conn.setLimitAtWrite(2, 0, os.ErrDeadlineExceeded)
				n, err := tc.Write(combined)
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
				require.Equal(t, len(settings), n)

				// Retry remaining serverGoAway (as x/net writeWithByteTimeout does):
				// firstGoAway + PING must still precede serverGoAway on the wire.
				m, err := tc.Write(combined[n:])
				require.NoError(t, err)
				assert.Equal(t, len(serverGoAway), m)
				assert.Equal(t, cat(settings, firstGoAway(), serverGoAway), conn.written.Bytes())
				assert.True(t, tc.firstFlushed.Load())
			})
		})

		t.Run("short write on pending GOAWAY flush retains tail", func(t *testing.T) {
			conn := &shortWriteConn{}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.tracked.Store(true)
			tc.prefaceSent = true

			conn.setLimit(10, os.ErrDeadlineExceeded)
			err := tc.advance(goAwayFirst)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)

			tc.wmu.Lock()
			atBoundary := tc.atBoundaryLocked()
			tc.wmu.Unlock()
			assert.False(t, atBoundary, "must not report frame boundary while pending GOAWAY is partially written")

			// A failed retry of the partial pending flush must keep the remaining tail intact.
			conn.setLimit(0, os.ErrDeadlineExceeded)
			n, err := tc.Write(data)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			assert.Zero(t, n)

			// Subsequent Write must finish flushing the remaining tail of firstGoAway before writing data.
			n, err = tc.Write(data)
			require.NoError(t, err)
			assert.Equal(t, len(data), n)
			assert.Equal(t, cat(firstGoAway(), data), conn.written.Bytes())
		})

		t.Run("pending first GOAWAY full write with error still marks firstFlushed", func(t *testing.T) {
			conn := &shortWriteConn{}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.tracked.Store(true)
			tc.prefaceSent = true

			conn.setLimit(len(firstGoAway()), os.ErrDeadlineExceeded)
			err := tc.advance(goAwayFirst)
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			assert.Equal(t, firstGoAway(), conn.written.Bytes())
			assert.True(t, tc.firstFlushed.Load(), "must mark firstFlushed when all bytes of firstGoAway were written")
		})

		t.Run("drain timeout retains first GOAWAY for Close", func(t *testing.T) {
			conn := &shortWriteConn{}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.tracked.Store(true)
			tc.prefaceSent = true
			tc.lastStreamID = 7

			conn.setLimit(0, os.ErrDeadlineExceeded)
			tc.shuttingDown.Store(true)
			drained := make(chan (<-chan struct{}), 1)
			go func() { drained <- tc.drain() }()
			require.Eventually(t, func() bool {
				tc.wmu.Lock()
				defer tc.wmu.Unlock()
				return conn.writes == 1
			}, time.Second, time.Millisecond, "must try writing the first GOAWAY")
			tc.wmu.Lock()
			assert.Empty(t, conn.written.Bytes())
			assert.Equal(t, firstGoAway(), tc.pending, "must keep the first GOAWAY pending")
			tc.wmu.Unlock()
			assert.Never(t, func() bool { return len(drained) > 0 }, 50*time.Millisecond, time.Millisecond,
				"must still wait for the first GOAWAY to be written")

			require.NoError(t, tc.Close())
			<-<-drained
			assert.Equal(t, cat(firstGoAway(), goAwayFrame(7)), conn.written.Bytes(),
				"Close must still write firstGoAway + PING when drain's write timed out with 0 bytes")
		})

		t.Run("Close writes owed GOAWAY when buffered header prefix has 0 wire bytes", func(t *testing.T) {
			conn := &shortWriteConn{}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.tracked.Store(true)
			tc.prefaceSent = true
			tc.lastStreamID = 5

			n, err := tc.Write(data[:5])
			require.NoError(t, err)
			require.Equal(t, 5, n)
			require.Empty(t, conn.written.Bytes(), "partial header must still be buffered with 0 wire bytes")

			tc.shuttingDown.Store(true)
			require.NoError(t, tc.Close())
			assert.Equal(t, cat(firstGoAway(), goAwayFrame(5)), conn.written.Bytes(),
				"Close must flush owed GOAWAY frames when wire is at a frame boundary (wsent == 0)")
		})

		t.Run("split non-GOAWAY header returns full count with error", func(t *testing.T) {
			conn := &shortWriteConn{}
			tc := newTrackedConn(conn, (&recordingHelper{}).TrackConnection).(*TrackedConn)
			tc.tracked.Store(true)
			tc.prefaceSent = true

			n, err := tc.Write(data[:4])
			require.NoError(t, err)
			require.Equal(t, 4, n)

			conn.setLimit(frameHeaderLen, errWrite)
			n, err = tc.Write(data[4:])
			require.ErrorIs(t, err, errWrite)
			assert.Equal(t, frameHeaderLen-4, n)
			assert.Equal(t, data[:frameHeaderLen], conn.written.Bytes())
		})
	})
}

type shortWriteConn struct {
	stubConn
	written      bytes.Buffer
	writes       int
	limitOnWrite int
	limit        int
	limitErr     error
}

func (c *shortWriteConn) setLimit(limit int, err error) {
	c.limitOnWrite = c.writes + 1
	c.limit = limit
	c.limitErr = err
}

func (c *shortWriteConn) setLimitAtWrite(writeNum, limit int, err error) {
	c.limitOnWrite = writeNum
	c.limit = limit
	c.limitErr = err
}

func (c *shortWriteConn) Write(b []byte) (int, error) {
	c.writes++
	if c.limitOnWrite == c.writes && c.limit <= len(b) {
		n, _ := c.written.Write(b[:c.limit])
		return n, c.limitErr
	}
	return c.written.Write(b)
}

// TestTrackedConnWriteHeaderBlock writes a response header block too large
// for one frame the way the HTTP/2 server does, through its 4KiB write buffer
// and in 16KiB fragments, whatever the client's SETTINGS_MAX_FRAME_SIZE. A
// shutdown starting between its HEADERS and CONTINUATION frames must leave it
// whole, and only write the first GOAWAY after it.
func TestTrackedConnWriteHeaderBlock(t *testing.T) {
	const fragmentSize = 16 << 10
	var block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	require.NoError(t, enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"}))
	require.NoError(t, enc.WriteField(hpack.HeaderField{Name: "x-large", Value: strings.Repeat("x", 2*fragmentSize)}))
	require.Greater(t, block.Len(), fragmentSize, "header block must span several frames")

	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%v", shutdown), func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			bw := bufio.NewWriterSize(tc, 4<<10)
			fr := xhttp2.NewFramer(bw, nil)
			require.NoError(t, fr.WriteHeaders(xhttp2.HeadersFrameParam{
				StreamID:      1,
				BlockFragment: block.Bytes()[:fragmentSize],
				EndStream:     true,
			}))
			want := []byte{}
			if shutdown {
				require.NoError(t, tc.advance(goAwayFirst))
				want = firstGoAway()
			}
			require.NoError(t, fr.WriteContinuation(1, true, block.Bytes()[fragmentSize:]))
			require.NoError(t, bw.Flush())

			written := bytes.NewReader(conn.written.Bytes())
			client := xhttp2.NewFramer(nil, written)
			client.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
			f, err := client.ReadFrame()
			require.NoError(t, err, "client must read the header block whole: %v", client.ErrorDetail())
			headers, ok := f.(*xhttp2.MetaHeadersFrame)
			require.True(t, ok, "want the header block, got %v", f)
			assert.Equal(t, "200", headers.PseudoValue("status"))
			rest, err := io.ReadAll(written)
			require.NoError(t, err)
			assert.Equal(t, want, rest, "must write the first GOAWAY after the header block")
		})
	}
}

// h2Pipe connects a [TrackedConn], as the server side, to an HTTP/2 client.
type h2Pipe struct {
	tc     *TrackedConn
	helper *recordingHelper
	client net.Conn
	fr     *xhttp2.Framer
	served syncBuffer // what the HTTP/2 server read from tc
}

func newH2Pipe(t *testing.T, frames ...[]byte) *h2Pipe {
	return newH2PipeWith(t, nil, frames...)
}

// newH2PipeWith is newH2Pipe, with setUp customizing the [TrackedConn]
// before it reads anything, if not nil.
func newH2PipeWith(t *testing.T, setUp func(*TrackedConn), frames ...[]byte) *h2Pipe {
	server, client := net.Pipe()
	p := &h2Pipe{helper: &recordingHelper{}, client: client, fr: xhttp2.NewFramer(nil, client)}
	p.tc = newTrackedConn(server, p.helper.TrackConnection).(*TrackedConn)
	if setUp != nil {
		setUp(p.tc)
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&p.served, p.tc) // reads as the HTTP/2 server would
	}()
	t.Cleanup(func() {
		_ = client.Close()
		_ = p.tc.Close()
		<-readDone
	})

	p.send(t, append([][]byte{[]byte(xhttp2.ClientPreface)}, frames...)...)
	require.Eventually(t, p.tc.tracked.Load, time.Second, time.Millisecond, "must track")

	go func() { _, _ = p.tc.Write(settingsFrame()) }() // the server preface
	f, err := p.fr.ReadFrame()
	require.NoError(t, err)
	require.IsType(t, &xhttp2.SettingsFrame{}, f)
	return p
}

// syncBuffer is a [bytes.Buffer] safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (p *h2Pipe) send(t *testing.T, frames ...[]byte) {
	for _, f := range frames {
		_, err := p.client.Write(f)
		require.NoError(t, err)
	}
}

func (p *h2Pipe) readGoAway(t *testing.T) uint32 {
	f, err := p.fr.ReadFrame()
	require.NoError(t, err)
	ga, ok := f.(*xhttp2.GoAwayFrame)
	require.True(t, ok, "want a GOAWAY frame, got %v", f)
	assert.Equal(t, xhttp2.ErrCodeNo, ga.ErrCode)
	return ga.LastStreamID
}

func (p *h2Pipe) readPing(t *testing.T) {
	f, err := p.fr.ReadFrame()
	require.NoError(t, err)
	ping, ok := f.(*xhttp2.PingFrame)
	require.True(t, ok, "want a PING frame, got %v", f)
	assert.False(t, ping.IsAck())
	assert.Equal(t, pingData, ping.Data)
}

func (p *h2Pipe) readEOF(t *testing.T) {
	_, err := p.fr.ReadFrame()
	assert.ErrorIs(t, err, io.EOF, "the client must see the connection close")
}

// startDrain starts the graceful shutdown of tc, as its helper does.
func startDrain(t *testing.T, tc *TrackedConn) {
	require.True(t, tc.startShutdown(), "must start shutting down")
	assert.True(t, tc.shuttingDown.Load())
	go tc.drain()
}

func TestTrackedConnShutdown(t *testing.T) {
	pingAck := rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:])

	t.Run("untracked", func(t *testing.T) {
		conn := &fakeConn{}
		tc := newTestConn(conn)
		assert.False(t, tc.startShutdown(), "must not shut down an untracked connection")
		assert.False(t, tc.shuttingDown.Load(), "must not shut down an untracked connection")
		assert.Empty(t, conn.calls)
	})

	t.Run("client acknowledges", func(t *testing.T) {
		p := newH2Pipe(t, settingsFrame(), headersFrame(1), headersFrame(3))

		startDrain(t, p.tc)
		assert.False(t, p.tc.startShutdown(), "only the first call must start draining")
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// Opened before the client read the first GOAWAY: still processed.
		// The reader injects clientGoAway right after the PING ACK so the
		// HTTP/2 server stops admitting new streams and writes GOAWAY(5).
		p.send(t, headersFrame(5), pingAck)
		p.awaitServed(t, settingsFrame(), headersFrame(1), headersFrame(3), headersFrame(5), pingAck, clientGoAway)
		assert.Equal(t, uint32(5), lastStreamID(p.tc), "must count streams opened until the PING ACK")
		p.serverGoAway(5)
		assert.Equal(t, uint32(5), p.readGoAway(t))

		require.NoError(t, p.tc.Close())
		p.readEOF(t)
		assert.True(t, isClosed(p.tc.done()))
		assert.Equal(t, []net.Conn{p.tc}, p.helper.untrackedConns())
	})

	t.Run("client opens a stream along with the PING ACK", func(t *testing.T) {
		p := newH2Pipe(t, settingsFrame(), headersFrame(1))

		startDrain(t, p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// The client took the stream ID before it read the first GOAWAY, but
		// wrote its HEADERS right after the PING ACK: still processed.
		p.send(t, bytes.Join([][]byte{pingAck, headersFrame(3)}, nil))
		p.awaitServed(t, settingsFrame(), headersFrame(1), pingAck, headersFrame(3), clientGoAway)
		assert.Equal(t, uint32(3), lastStreamID(p.tc), "must count streams read with the PING ACK")
		p.serverGoAway(3)
		assert.Equal(t, uint32(3), p.readGoAway(t))

		require.NoError(t, p.tc.Close())
		p.readEOF(t)
	})

	t.Run("PING ACK timeout", func(t *testing.T) {
		p := newH2Pipe(t, settingsFrame(), headersFrame(1))

		start := time.Now()
		startDrain(t, p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)
		p.awaitServed(t, settingsFrame(), headersFrame(1), clientGoAway)
		assert.GreaterOrEqual(t, time.Since(start), pingAckTimeout*9/10, "must wait for the PING ACK")
		p.serverGoAway(1)
		assert.Equal(t, uint32(1), p.readGoAway(t))
	})

	t.Run("closed before the PING ACK", func(t *testing.T) {
		p := newH2Pipe(t, headersFrame(3))

		startDrain(t, p.tc)
		assert.Equal(t, uint32(maxStreamID), p.readGoAway(t))
		p.readPing(t)

		// Close does not wait on a write in progress: let drain finish writing.
		require.Eventually(t, func() bool {
			if !p.tc.wmu.TryLock() {
				return false
			}
			p.tc.wmu.Unlock()
			return true
		}, time.Second, time.Millisecond)

		closed := make(chan error, 1)
		go func() { closed <- p.tc.Close() }()
		assert.Equal(t, uint32(3), p.readGoAway(t), "Close must write the second GOAWAY")
		p.readEOF(t)
		require.NoError(t, <-closed)
	})
}

// TestTrackedConnPingAckRead checks that the PING ACK is only signalled once
// the reader consumed what it read with it: a reader that reads ahead, as a
// bufio.Reader does, may not have handed those frames to the HTTP/2 server.
func TestTrackedConnPingAckRead(t *testing.T) {
	server, client := net.Pipe()
	tc := newTrackedConn(server, (&recordingHelper{}).TrackConnection).(*TrackedConn)
	tc.shuttingDown.Store(true)
	t.Cleanup(func() {
		_ = client.Close()
		_ = tc.Close()
	})

	// A stream opened right before the PING ACK, read with it at once.
	sent := bytes.Join([][]byte{
		[]byte(xhttp2.ClientPreface),
		headersFrame(3),
		rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:]),
	}, nil)
	go func() { _, _ = client.Write(sent) }()
	b := make([]byte, 1024)
	n, err := tc.Read(b)
	require.NoError(t, err)
	require.Equal(t, len(sent), n, "must read the stream and the PING ACK at once")
	assert.Equal(t, uint32(3), tc.lastStreamID)
	assert.False(t, isClosed(tc.pingAcked), "must wait for the reader to consume what it read with the PING ACK")

	// The next Read must signal the PING ACK and deliver the injected GOAWAY
	// without waiting for the client to send more bytes.
	n, err = tc.Read(b)
	require.NoError(t, err)
	assert.Equal(t, clientGoAway, b[:n])
	assert.True(t, isClosed(tc.pingAcked), "must signal the PING ACK on the next Read")

	read := make(chan error, 1)
	go func() {
		_, err := tc.Read(b) // the client sends nothing more
		read <- err
	}()
	require.NoError(t, client.Close())
	assert.ErrorIs(t, <-read, io.EOF)
}

func TestTrackedConnServerPreface(t *testing.T) {
	t.Run("GOAWAY frames wait for it", func(t *testing.T) {
		tc, conn := newTrackedFakeConnNoPreface(t, &recordingHelper{}, headersFrame(1))
		require.NoError(t, tc.advance(goAwayFirst))
		_, err := tc.Write(nil)
		require.NoError(t, err)
		assert.Empty(t, conn.written.Bytes(), "must not write ahead of the server SETTINGS")

		_, err = tc.Write(settingsFrame())
		require.NoError(t, err)
		assert.Equal(t, append(settingsFrame(), firstGoAway()...), conn.written.Bytes(),
			"must write right after the server SETTINGS")
	})

	t.Run("closed before it", func(t *testing.T) {
		tc, conn := newTrackedFakeConnNoPreface(t, &recordingHelper{}, headersFrame(1))
		tc.shuttingDown.Store(true)

		require.NoError(t, tc.Close())
		assert.Equal(t, []string{"SetWriteDeadline", "Close"}, conn.calls, "must not write GOAWAY frames without it")
	})
}
