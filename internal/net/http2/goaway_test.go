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
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xhttp2 "golang.org/x/net/http2"
)

// rawFrame encodes an HTTP/2 frame byte by byte, so that tests can build
// frames the x/net/http2 framer refuses to write.
func rawFrame(typ xhttp2.FrameType, flags xhttp2.Flags, streamID uint32, payload []byte) []byte {
	f := make([]byte, frameHeaderLen, frameHeaderLen+len(payload))
	f[0], f[1], f[2] = byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	f[3], f[4] = byte(typ), byte(flags)
	binary.BigEndian.PutUint32(f[5:], streamID)
	return append(f, payload...)
}

// readFrame decodes the only frame in b with the x/net/http2 framer.
func readFrame(t *testing.T, b []byte) xhttp2.Frame {
	fr := xhttp2.NewFramer(nil, bytes.NewReader(b))
	f, err := fr.ReadFrame()
	require.NoError(t, err)
	_, err = fr.ReadFrame()
	require.ErrorIs(t, err, io.EOF, "must hold exactly one frame")
	return f
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestGoAwayFrame(t *testing.T) {
	for _, id := range []uint32{0, 1, 7, maxStreamID} {
		b := goAwayFrame(id)
		assert.Len(t, b, frameHeaderLen+8, "GOAWAY without debug data")

		f, ok := readFrame(t, b).(*xhttp2.GoAwayFrame)
		require.True(t, ok, "must be a GOAWAY frame")
		assert.Zero(t, f.StreamID, "GOAWAY applies to the connection")
		assert.Equal(t, id, f.LastStreamID)
		assert.Equal(t, xhttp2.ErrCodeNo, f.ErrCode)
		assert.Equal(t, uint32(8), f.Length, "must carry no debug data")
	}
}

func TestPingFrame(t *testing.T) {
	b := pingFrame()
	assert.Len(t, b, frameHeaderLen+len(pingData))

	f, ok := readFrame(t, b).(*xhttp2.PingFrame)
	require.True(t, ok, "must be a PING frame")
	assert.Zero(t, f.StreamID, "PING applies to the connection")
	assert.False(t, f.IsAck(), "must not be an ACK")
	assert.Equal(t, pingData, f.Data)
}

func TestFrameScanner(t *testing.T) {
	type scanned struct {
		start int    // offset of the frame in the stream
		frame []byte // what scan reports
	}

	var (
		stream []byte
		want   []scanned
	)
	add := func(frame []byte, reported int) {
		want = append(want, scanned{start: len(stream), frame: frame[:reported]})
		stream = append(stream, frame...)
	}
	add(rawFrame(xhttp2.FrameSettings, 0, 0, nil), frameHeaderLen)
	add(rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 1, []byte{0x82, 0x86}), frameHeaderLen)
	add(rawFrame(xhttp2.FrameData, 0, 1, make([]byte, 300)), frameHeaderLen)
	add(pingFrame(), frameHeaderLen+len(pingData))
	add(rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:]), frameHeaderLen+len(pingData))
	add(rawFrame(xhttp2.FramePing, 0, 0, []byte{1, 2, 3}), frameHeaderLen) // malformed: payload not kept
	add(goAwayFrame(3), frameHeaderLen)

	// No other frame may go between the frames of a header block.
	var inHeaderBlock []int
	addToHeaderBlock := func(frame []byte) {
		add(frame, frameHeaderLen)
		inHeaderBlock = append(inHeaderBlock, len(stream))
	}
	addToHeaderBlock(rawFrame(xhttp2.FrameHeaders, 0, 3, []byte{0x82}))
	addToHeaderBlock(rawFrame(xhttp2.FrameContinuation, 0, 3, []byte{0x86}))
	add(rawFrame(xhttp2.FrameContinuation, xhttp2.FlagContinuationEndHeaders, 3, []byte{0x84}), frameHeaderLen)
	addToHeaderBlock(rawFrame(xhttp2.FramePushPromise, 0, 3, []byte{0, 0, 0, 2, 0x82}))
	add(rawFrame(xhttp2.FrameContinuation, xhttp2.FlagContinuationEndHeaders, 3, []byte{0x84}), frameHeaderLen)

	boundaries := map[int]bool{len(stream): true}
	for _, w := range want {
		boundaries[w.start] = true
	}
	for _, off := range inHeaderBlock {
		delete(boundaries, off)
	}

	t.Run("zero value at boundary", func(t *testing.T) {
		var s frameScanner
		assert.True(t, s.atBoundary())
	})

	t.Run("whole stream", func(t *testing.T) {
		var (
			s   frameScanner
			got []scanned
		)
		s.scan(stream, func(start int, frame []byte) {
			got = append(got, scanned{start: start, frame: append([]byte(nil), frame...)})
		})
		assert.Equal(t, want, got)
		assert.True(t, s.atBoundary())
	})

	// Writes and reads may split frames anywhere: every chunk size must
	// report the same frames, with start relative to the chunk.
	for _, size := range []int{1, 2, 5, frameHeaderLen, frameHeaderLen + 1, 16, 17, 100, len(stream) - 1} {
		var (
			s   frameScanner
			got []scanned
		)
		for off := 0; off < len(stream); off += size {
			s.scan(stream[off:min(off+size, len(stream))], func(start int, frame []byte) {
				got = append(got, scanned{start: off + start, frame: append([]byte(nil), frame...)})
			})
			end := min(off+size, len(stream))
			if !assert.Equal(t, boundaries[end], s.atBoundary(), "chunk size %d: atBoundary after %d bytes", size, end) {
				break
			}
		}
		assert.Equal(t, want, got, "chunk size %d", size)
	}

	t.Run("empty input", func(t *testing.T) {
		var s frameScanner
		s.scan(nil, func(int, []byte) { t.Fatal("no frame to report") })
		assert.True(t, s.atBoundary())
	})
}

func TestTrackedConnFrameRead(t *testing.T) {
	t.Run("last stream ID", func(t *testing.T) {
		tc := newTestConn(&stubConn{})
		var s frameScanner

		steps := []struct {
			desc  string
			frame []byte
			want  uint32
		}{
			{"first stream", rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 1, []byte{0x82}), 1},
			{"higher stream", rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 5, []byte{0x82}), 5},
			{"lower stream", rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 3, []byte{0x82}), 5},
			{"server stream", rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 8, []byte{0x82}), 5},
			{"not HEADERS", rawFrame(xhttp2.FrameData, 0, 9, []byte("hello")), 5},
			{"PRIORITY", rawFrame(xhttp2.FramePriority, 0, 11, make([]byte, 5)), 5},
			{"reserved bit", rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 1<<31|7, []byte{0x82}), 7},
			{"max stream", rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, maxStreamID, nil), maxStreamID},
		}
		for _, step := range steps {
			s.scanWith(step.frame, tc.frameRead, tc.headerBlockRead, nil)
			assert.Equal(t, step.want, tc.lastStreamID, step.desc)
		}
	})

	t.Run("incomplete HEADERS does not advance last stream ID", func(t *testing.T) {
		readChunk := func(t *testing.T, tc *TrackedConn, conn *fakeConn, chunk []byte) {
			t.Helper()
			conn.reads = append(conn.reads, chunk)
			buf := make([]byte, max(len(chunk), 64))
			for len(conn.reads) > 0 {
				_, err := tc.Read(buf)
				require.NoError(t, err)
			}
		}

		t.Run("partial HEADERS payload", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(1))
			require.Equal(t, uint32(1), lastStreamID(tc))

			h3 := rawFrame(xhttp2.FrameHeaders, xhttp2.FlagHeadersEndHeaders, 3, []byte{0x82, 0x86, 0x84, 0x41})
			readChunk(t, tc, conn, h3[:frameHeaderLen+1])
			assert.Equal(t, uint32(1), lastStreamID(tc), "must not advance before HEADERS payload is complete")

			readChunk(t, tc, conn, h3[frameHeaderLen+1:])
			assert.Equal(t, uint32(3), lastStreamID(tc), "must advance once HEADERS payload completes")
		})

		t.Run("HEADERS without END_HEADERS", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{})
			require.Zero(t, lastStreamID(tc))

			h1 := rawFrame(xhttp2.FrameHeaders, 0, 1, []byte{0x82})
			readChunk(t, tc, conn, h1)
			assert.Zero(t, lastStreamID(tc), "must not advance without END_HEADERS")

			c1 := rawFrame(xhttp2.FrameContinuation, 0, 1, []byte{0x86})
			readChunk(t, tc, conn, c1)
			assert.Zero(t, lastStreamID(tc), "must not advance on CONTINUATION without END_HEADERS")

			c2 := rawFrame(xhttp2.FrameContinuation, xhttp2.FlagContinuationEndHeaders, 1, []byte{0x84, 0x41})
			readChunk(t, tc, conn, c2[:frameHeaderLen+1])
			assert.Zero(t, lastStreamID(tc), "must not advance before final CONTINUATION payload completes")

			readChunk(t, tc, conn, c2[frameHeaderLen+1:])
			assert.Equal(t, uint32(1), lastStreamID(tc), "must advance once header block completes")
		})

		t.Run("interrupted header block", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(1))
			require.Equal(t, uint32(1), lastStreamID(tc))

			readChunk(t, tc, conn, rawFrame(xhttp2.FrameHeaders, 0, 3, []byte{0x82}))
			readChunk(t, tc, conn, rawFrame(xhttp2.FramePing, 0, 0, make([]byte, 8)))
			assert.Equal(t, uint32(1), lastStreamID(tc), "must not advance on protocol-error frame inside header block")
		})
	})

	t.Run("PING ACK", func(t *testing.T) {
		otherData := []byte("12345678")
		tests := []struct {
			desc         string
			frame        []byte
			shuttingDown bool
			acked        bool
		}{
			{"PING", rawFrame(xhttp2.FramePing, 0, 0, pingData[:]), true, false},
			{"ACK of another PING", rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, otherData), true, false},
			{"ACK header only", rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:])[:frameHeaderLen], true, false},
			{"unsolicited ACK before shutdown", rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:]), false, false},
			{"ACK", rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:]), true, true},
		}
		for _, tt := range tests {
			t.Run(tt.desc, func(t *testing.T) {
				tc := newTestConn(&stubConn{})
				tc.shuttingDown.Store(tt.shuttingDown)
				tc.frameRead(0, tt.frame)
				assert.Equal(t, tt.acked, tc.ackRead)
				assert.False(t, isClosed(tc.pingAcked), "must only signal the PING ACK on the next Read")
				assert.Zero(t, tc.lastStreamID, "PING must not change the last stream ID")

				_, _ = tc.Read(make([]byte, 8))
				assert.Equal(t, tt.acked, isClosed(tc.pingAcked))
				assert.False(t, tc.ackRead)
			})
		}
	})

	t.Run("repeated PING ACK", func(t *testing.T) {
		tc := newTestConn(&stubConn{})
		tc.shuttingDown.Store(true)
		ack := rawFrame(xhttp2.FramePing, xhttp2.FlagPingAck, 0, pingData[:])

		var s frameScanner
		assert.NotPanics(t, func() {
			s.scan(append(append([]byte(nil), ack...), ack...), tc.frameRead)
			_, _ = tc.Read(make([]byte, 8))
			s.scan(ack, tc.frameRead)
			_, _ = tc.Read(make([]byte, 8))
		})
		assert.True(t, isClosed(tc.pingAcked))
	})
}

// bufferConn is a [stubConn] that keeps what is written to it.
type bufferConn struct {
	stubConn
	buf bytes.Buffer
}

func (c *bufferConn) Write(b []byte) (int, error) {
	c.record("Write")
	if c.err != nil {
		return 0, c.err
	}
	return c.buf.Write(b)
}

func TestTrackedConnWriteLocked(t *testing.T) {
	noFrame := func(int, []byte) {}

	t.Run("at frame boundary", func(t *testing.T) {
		conn := &bufferConn{}
		tc := newTestConn(conn)
		tc.prefaceSent = true
		tc.wmu.Lock()
		defer tc.wmu.Unlock()

		require.NoError(t, tc.writeLocked(goAwayFrame(1)))
		assert.Equal(t, goAwayFrame(1), conn.buf.Bytes(), "must write right away")
		assert.Empty(t, tc.pending)
	})

	t.Run("within a frame", func(t *testing.T) {
		conn := &bufferConn{}
		tc := newTestConn(conn)
		tc.prefaceSent = true
		tc.wmu.Lock()
		defer tc.wmu.Unlock()

		data := rawFrame(xhttp2.FrameData, 0, 1, []byte("hello"))
		tc.wscan.scan(data[:frameHeaderLen+2], noFrame)
		require.NoError(t, tc.writeLocked(goAwayFrame(maxStreamID)))
		require.NoError(t, tc.writeLocked(pingFrame()))
		assert.Empty(t, conn.calls, "must not write within a frame")

		tc.wscan.scan(data[frameHeaderLen+2:], noFrame)
		require.True(t, tc.wscan.atBoundary())
		require.NoError(t, tc.flushLocked())
		assert.Equal(t, append(goAwayFrame(maxStreamID), pingFrame()...), conn.buf.Bytes(),
			"must write the pending frames in order, at once")
		assert.Equal(t, []string{"Write"}, conn.calls)
		assert.Empty(t, tc.pending)
	})

	t.Run("before the server preface", func(t *testing.T) {
		conn := &bufferConn{}
		tc := newTestConn(conn)
		tc.wmu.Lock()
		defer tc.wmu.Unlock()

		require.NoError(t, tc.writeLocked(goAwayFrame(1)))
		assert.Empty(t, conn.calls, "must not write ahead of the server SETTINGS")
		assert.Equal(t, goAwayFrame(1), tc.pending)
	})

	t.Run("nothing pending", func(t *testing.T) {
		conn := &bufferConn{}
		tc := newTestConn(conn)
		tc.prefaceSent = true
		tc.wmu.Lock()
		defer tc.wmu.Unlock()

		require.NoError(t, tc.flushLocked())
		require.NoError(t, tc.writeLocked(nil))
		assert.Empty(t, conn.calls, "must not write without pending frames")
	})

	t.Run("write error", func(t *testing.T) {
		wantErr := errors.New("great sadness")
		conn := &bufferConn{stubConn: stubConn{err: wantErr}}
		tc := newTestConn(conn)
		tc.prefaceSent = true
		tc.wmu.Lock()
		defer tc.wmu.Unlock()

		assert.Equal(t, wantErr, tc.writeLocked(goAwayFrame(1)), "must return the connection's error")
		assert.Empty(t, tc.pending, "must not retry failed frames")
	})
}

func TestTrackedConnGoAwayFramesLocked(t *testing.T) {
	tests := []struct {
		from, to goAwayState
		want     []byte
	}{
		{goAwayNone, goAwayNone, nil},
		{goAwayNone, goAwayFirst, firstGoAway()},
		{goAwayNone, goAwaySecond, append(firstGoAway(), goAwayFrame(9)...)},
		{goAwayFirst, goAwayFirst, nil},
		{goAwayFirst, goAwaySecond, goAwayFrame(9)},
		{goAwaySecond, goAwayFirst, nil},
		{goAwaySecond, goAwaySecond, nil},
	}
	for _, tt := range tests {
		tc := newTestConn(&stubConn{})
		tc.lastStreamID = 9
		tc.goAway = tt.from

		assert.Equal(t, tt.want, tc.goAwayFramesLocked(tt.to), "from %v to %v", tt.from, tt.to)
		assert.Equal(t, max(tt.from, tt.to), tc.goAway, "from %v to %v: must never move back", tt.from, tt.to)
		assert.Empty(t, tc.goAwayFramesLocked(tt.to), "from %v to %v: must write each GOAWAY once", tt.from, tt.to)
	}
}

func TestTrackedConnDrain(t *testing.T) {
	t.Run("PING acknowledged", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(3))
		drained := make(chan (<-chan struct{}), 1)
		go func() { drained <- tc.drain() }()
		require.Eventually(t, tc.firstFlushed.Load, time.Second, time.Millisecond)
		close(tc.pingAcked)

		<-<-drained
		assert.Equal(t, firstGoAway(), conn.written.Bytes(),
			"drain must let the HTTP/2 server write the second GOAWAY via injected client GOAWAY")
		assert.Equal(t, injectWanted, tc.idle.inject.Load(), "must request client GOAWAY injection")
		assert.True(t, tc.waking.Load(), "must wake the reader to inject client GOAWAY")
	})

	t.Run("PING acknowledged before the first GOAWAY is written", func(t *testing.T) {
		tc, conn := newTrackedFakeConnNoPreface(t, &recordingHelper{}, headersFrame(3))
		close(tc.pingAcked)

		start := time.Now()
		written := tc.drain()
		assert.Less(t, time.Since(start), pingAckTimeout, "must not wait for the first GOAWAY to be written")
		assert.Equal(t, injectWanted, tc.idle.inject.Load(), "must request client GOAWAY injection")
		require.NoError(t, tc.Close())
		<-written
		assert.Empty(t, conn.written.Bytes(), "the first GOAWAY must wait for the server preface")
	})

	t.Run("already injected", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(3))
		tc.markInjected()
		tc.deliverInjected()

		start := time.Now()
		<-tc.drain()
		assert.Less(t, time.Since(start), pingAckTimeout, "must return immediately once already injected")
		assert.Empty(t, conn.written.Bytes(), "the HTTP/2 server already shuts the connection down")
	})

	t.Run("closed", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(3))
		require.NoError(t, tc.Close())

		start := time.Now()
		<-tc.drain()
		assert.Less(t, time.Since(start), pingAckTimeout, "must not wait for a PING ACK once closed")
		assert.Empty(t, conn.written.Bytes(), "must not write once closed")
	})

	t.Run("second GOAWAY already written", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(3))
		_, err := tc.Write(goAwayFrame(1))
		require.NoError(t, err)
		require.Equal(t, append(firstGoAway(), goAwayFrame(1)...), conn.written.Bytes())
		conn.written.Reset()

		start := time.Now()
		<-tc.drain()
		assert.Less(t, time.Since(start), pingAckTimeout, "the server's GOAWAY must end the first phase")
		assert.Empty(t, conn.written.Bytes(), "must not write any GOAWAY again")
		assert.Equal(t, injectNone, tc.idle.inject.Load(), "must not inject a client GOAWAY")
	})

	t.Run("write error", func(t *testing.T) {
		tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(3))
		conn.failWrite = 1

		start := time.Now()
		<-tc.drain()
		assert.Less(t, time.Since(start), pingAckTimeout, "must not wait for a PING ACK")
		assert.Equal(t, 1, conn.writes, "must give up on error")
		assert.Equal(t, goAwayFirst, tc.goAway, "must not write the first GOAWAY again")
	})

	for _, tt := range []struct {
		desc      string
		end       func(*testing.T, *TrackedConn)
		wantWrite []byte
	}{
		{
			desc:      "injected",
			end:       func(_ *testing.T, tc *TrackedConn) { tc.deliverInjected() },
			wantWrite: firstGoAway(),
		},
		{
			desc:      "closed",
			end:       func(t *testing.T, tc *TrackedConn) { require.NoError(t, tc.Close()) },
			wantWrite: []byte{},
		},
	} {
		t.Run(tt.desc+" while the first GOAWAY waits for a write", func(t *testing.T) {
			tc, conn := newTrackedFakeConn(t, &recordingHelper{}, headersFrame(3))
			tc.wmu.Lock()
			drained := make(chan (<-chan struct{}), 1)
			go func() { drained <- tc.drain() }()
			assert.Never(t, func() bool { return len(drained) > 0 }, 50*time.Millisecond, time.Millisecond,
				"must wait for the first GOAWAY")

			tt.end(t, tc)
			var written <-chan struct{}
			select {
			case written = <-drained:
			case <-time.After(pingAckTimeout / 2):
				t.Fatal("must end the first phase right away")
			}
			assert.False(t, isClosed(written), "must not be done while the first GOAWAY waits")
			assert.Equal(t, injectNone, tc.idle.inject.Load(), "must not inject a client GOAWAY")

			tc.wmu.Unlock()
			<-written
			assert.Equal(t, tt.wantWrite, conn.written.Bytes())
		})
	}

	t.Run("PING ACK wait starts once the first GOAWAY is written", func(t *testing.T) {
		t.Parallel()
		tc, conn := newTrackedFakeConn(t, &recordingHelper{})
		data := rawFrame(xhttp2.FrameData, 0, 1, []byte("hello"))
		_, err := tc.Write(data[:len(data)-1])
		require.NoError(t, err)

		drained := make(chan time.Time, 1)
		go func() {
			tc.drain()
			drained <- time.Now()
		}()
		require.Eventually(t, func() bool {
			tc.wmu.Lock()
			defer tc.wmu.Unlock()
			return len(tc.pending) > 0
		}, time.Second, time.Millisecond, "must queue the first GOAWAY within a frame")
		<-time.After(pingAckTimeout / 2)

		beforeWritten := time.Now()
		_, err = tc.Write(data[len(data)-1:])
		require.NoError(t, err)
		require.True(t, tc.firstFlushed.Load(), "must write the first GOAWAY at the frame boundary")

		select {
		case drainedAt := <-drained:
			assert.GreaterOrEqual(t, drainedAt.Sub(beforeWritten), pingAckTimeout,
				"the client must have pingAckTimeout to acknowledge the PING once written")
		case <-time.After(2 * pingAckTimeout):
			t.Fatal("drain must return once the PING ACK timed out")
		}
		assert.Equal(t, append(data, firstGoAway()...), conn.written.Bytes())
		assert.Equal(t, injectWanted, tc.idle.inject.Load(), "must request client GOAWAY injection")
	})

	t.Run("blocked advance bounds drain to pingAckTimeout", func(t *testing.T) {
		t.Parallel()
		server, client := net.Pipe()
		tc := newTrackedConn(server, (&recordingHelper{}).TrackConnection).(*TrackedConn)
		t.Cleanup(func() {
			_ = tc.Close()
			_ = client.Close()
		})

		go func() {
			_, _ = client.Write(append([]byte(xhttp2.ClientPreface), settingsFrame()...))
		}()
		_, err := tc.Read(make([]byte, 128))
		require.NoError(t, err)
		require.True(t, tc.tracked.Load())

		settingsRead := make(chan struct{})
		go func() {
			defer close(settingsRead)
			_, _ = io.ReadFull(client, make([]byte, len(settingsFrame())))
		}()
		_, err = tc.Write(settingsFrame())
		require.NoError(t, err)
		<-settingsRead

		// Peer stops reading from client, so advance(goAwayFirst) blocks in conn.Write.
		done := make(chan (<-chan struct{}), 1)
		start := time.Now()
		go func() { done <- tc.drain() }()
		select {
		case written := <-done:
			assert.Less(t, time.Since(start), pingAckTimeout+500*time.Millisecond,
				"drain must not block indefinitely when advance(goAwayFirst) blocks in conn.Write")
			assert.Equal(t, injectWanted, tc.idle.inject.Load())
			assert.True(t, tc.waking.Load())
			assert.False(t, isClosed(written), "the first GOAWAY write must still be blocked")
			require.NoError(t, tc.Close())
			<-written
		case <-time.After(pingAckTimeout + 750*time.Millisecond):
			t.Fatal("drain hung past pingAckTimeout while advance(goAwayFirst) was blocked in conn.Write")
		}
	})

	t.Run("blocked wmu behind stalled Write bounds drain to pingAckTimeout", func(t *testing.T) {
		t.Parallel()
		server, client := net.Pipe()
		tc := newTrackedConn(server, (&recordingHelper{}).TrackConnection).(*TrackedConn)
		t.Cleanup(func() {
			_ = tc.Close()
			_ = client.Close()
		})

		go func() {
			_, _ = client.Write(append([]byte(xhttp2.ClientPreface), settingsFrame()...))
		}()
		_, err := tc.Read(make([]byte, 128))
		require.NoError(t, err)
		require.True(t, tc.tracked.Load())

		settingsRead := make(chan struct{})
		go func() {
			defer close(settingsRead)
			_, _ = io.ReadFull(client, make([]byte, len(settingsFrame())))
		}()
		_, err = tc.Write(settingsFrame())
		require.NoError(t, err)
		<-settingsRead

		// Hold tc.wmu inside a stalled Write to the unread pipe.
		writeStarted := make(chan struct{})
		writeDone := make(chan struct{})
		go func() {
			defer close(writeDone)
			close(writeStarted)
			_, _ = tc.Write(rawFrame(xhttp2.FrameData, 0, 1, []byte("blocked")))
		}()
		<-writeStarted
		require.Eventually(t, func() bool {
			if tc.wmu.TryLock() {
				tc.wmu.Unlock()
				return false
			}
			return true
		}, time.Second, time.Millisecond)

		done := make(chan (<-chan struct{}), 1)
		start := time.Now()
		go func() { done <- tc.drain() }()
		var written <-chan struct{}
		select {
		case written = <-done:
			assert.Less(t, time.Since(start), pingAckTimeout+500*time.Millisecond,
				"drain must not block indefinitely waiting on tc.wmu")
			assert.Equal(t, injectWanted, tc.idle.inject.Load())
			assert.True(t, tc.waking.Load())
		case <-time.After(pingAckTimeout + 750*time.Millisecond):
			t.Fatal("drain hung past pingAckTimeout while waiting on tc.wmu")
		}

		require.NoError(t, tc.Close())
		<-writeDone
		<-written
	})
}
