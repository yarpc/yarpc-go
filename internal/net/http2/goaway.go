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
// This source file contains details for sending HTTP/2 GOAWAY frames correctly.
package http2

import (
	"bytes"
	"encoding/binary"
	"os"
	"time"

	xhttp2 "golang.org/x/net/http2"
)

const (
	frameHeaderLen = 9
	goAwayFrameLen = frameHeaderLen + 8
	maxStreamID    = 1<<31 - 1

	// pingAckTimeout bounds how long the second GOAWAY waits for the client
	// to acknowledge the PING sent with the first one.
	pingAckTimeout = time.Second

	// closeWriteTimeout bounds writing the GOAWAY frames still owed on Close.
	closeWriteTimeout = 100 * time.Millisecond
)

// goAwayState encodes a connection's state during its two-phase graceful shutdown.
type goAwayState int

const (
	goAwayNone   goAwayState = iota // Not in shutdown yet.
	goAwayFirst                     // GOAWAY with last stream ID 2^31-1, then a PING, sent.
	goAwaySecond                    // GOAWAY with the last stream ID read sent; final state.
)

// pingData tells the ACK of the PING sent with the first GOAWAY apart from
// the ACKs of PINGs the HTTP/2 server sends itself.
var pingData = [8]byte{'y', 'a', 'r', 'p', 'c', 'g', 'o', 'a'}

// goAwayFrame encodes a GOAWAY frame with NO_ERROR (RFC 9113 §6.8), with the
// x/net/http2 framer that net/http's HTTP/2 implementation is copied from.
func goAwayFrame(lastStreamID uint32) []byte {
	var buf bytes.Buffer
	_ = xhttp2.NewFramer(&buf, nil).WriteGoAway(lastStreamID, xhttp2.ErrCodeNo, nil)
	return buf.Bytes()
}

// pingFrame encodes the PING frame sent with the first GOAWAY.
func pingFrame() []byte {
	var buf bytes.Buffer
	_ = xhttp2.NewFramer(&buf, nil).WritePing(false, pingData)
	return buf.Bytes()
}

// frameScanner follows HTTP/2 frame boundaries in a byte stream.
// It only keeps frame headers, and the payload of PING frames.
type frameScanner struct {
	buf           [frameHeaderLen + 8]byte
	n             int    // bytes of buf filled
	skip          int    // payload bytes left in the current frame
	inHeaderBlock bool   // a header block started, but its last frame did not
	headerStream  uint32 // odd client stream ID whose header block is in progress, if any
}

// scan calls fn with every frame header completed in p, followed by its
// payload for PING frames, and with the offset in p where the frame started:
// negative if it started in an earlier call.
func (s *frameScanner) scan(p []byte, fn func(start int, frame []byte)) {
	s.scanWith(p, fn, nil, nil)
}

// updateHeaderBlock updates s.inHeaderBlock for a frame header with the given
// type and flags.
func (s *frameScanner) updateHeaderBlock(typ xhttp2.FrameType, flags xhttp2.Flags) {
	switch typ {
	case xhttp2.FrameHeaders, xhttp2.FramePushPromise, xhttp2.FrameContinuation:
		// END_HEADERS is the same flag for all three.
		s.inHeaderBlock = !flags.Has(xhttp2.FlagHeadersEndHeaders)
	}
}

// scanWith behaves like scan and, if onHeaderBlock is non-nil, calls it with
// the odd client stream ID of each HEADERS block once its entire payload and
// any CONTINUATION frames through END_HEADERS have been scanned. If onBoundary
// is non-nil, it is called at every frame boundary (offset in p) and scanning
// stops immediately when it returns true.
func (s *frameScanner) scanWith(
	p []byte,
	fn func(start int, frame []byte),
	onHeaderBlock func(streamID uint32),
	onBoundary func(off int) bool,
) {
	if len(p) == 0 {
		return
	}
	if onBoundary != nil && s.atBoundary() && onBoundary(0) {
		return
	}
	for off := 0; off < len(p); {
		if s.skip > 0 {
			k := min(s.skip, len(p)-off)
			s.skip -= k
			off += k
			if s.skip == 0 {
				if s.headerStream != 0 && !s.inHeaderBlock {
					id := s.headerStream
					s.headerStream = 0
					onHeaderBlock(id)
				}
				if onBoundary != nil && s.atBoundary() && onBoundary(off) {
					return
				}
			}
			continue
		}
		want := frameHeaderLen
		if s.n >= frameHeaderLen {
			want = len(s.buf)
		}
		k := copy(s.buf[s.n:want], p[off:])
		s.n += k
		off += k
		if s.n < frameHeaderLen {
			return
		}
		length := int(s.buf[0])<<16 | int(s.buf[1])<<8 | int(s.buf[2])
		typ := xhttp2.FrameType(s.buf[3])
		if typ == xhttp2.FramePing && length == len(pingData) && s.n < len(s.buf) {
			continue
		}
		if onHeaderBlock != nil {
			streamID := binary.BigEndian.Uint32(s.buf[5:]) & maxStreamID
			if s.inHeaderBlock {
				if typ != xhttp2.FrameContinuation || streamID != s.headerStream {
					s.headerStream = 0
				}
			} else if typ == xhttp2.FrameHeaders && streamID%2 == 1 {
				s.headerStream = streamID
			}
		}
		s.updateHeaderBlock(typ, xhttp2.Flags(s.buf[4]))
		fn(off-s.n, s.buf[:s.n])
		s.skip = length - (s.n - frameHeaderLen)
		s.n = 0
		if s.skip == 0 {
			if s.headerStream != 0 && !s.inHeaderBlock {
				id := s.headerStream
				s.headerStream = 0
				onHeaderBlock(id)
			}
			if onBoundary != nil && s.atBoundary() && onBoundary(off) {
				return
			}
		}
	}
}

// atBoundary reports whether the scanner is at a frame boundary, i.e., not
// in the middle of a frame, nor of a header block: its frames MUST be
// contiguous, with no frame of another type or stream between them
// (RFC 9113 §4.3).
func (s *frameScanner) atBoundary() bool {
	return s.n == 0 && s.skip == 0 && !s.inHeaderBlock
}

// headerBlockRead advances the last stream ID once a client HEADERS block
// (HEADERS payload and any CONTINUATION frames through END_HEADERS) has been
// read completely, unless the idle-close GOAWAY was already injected.
func (tc *TrackedConn) headerBlockRead(id uint32) {
	if !tc.injected {
		tc.idMu.Lock()
		tc.lastStreamID = max(id, tc.lastStreamID)
		tc.idMu.Unlock()
	}
}

// frameRead handles a client HTTP/2 frame header (and payload for PING) read
// at start in what Read read.
// It notes the client's SETTINGS and the PING ACK, which the next Read
// signals: the reader may read ahead, as a [bufio.Reader] does, so the HTTP/2
// server may not have processed the frames read with the ACK yet. The reader
// only reads again once it consumed them, and the HTTP/2 server reads a frame
// only once it processed the previous one: by then, it has seen every stream
// the client opened before the ACK.
// While shutting down or closing once idle, it notes where the PING ACK ends,
// for Read to inject a client GOAWAY there so the HTTP/2 server stops
// accepting new streams and writes the authoritative second GOAWAY itself.
func (tc *TrackedConn) frameRead(start int, frame []byte) {
	switch xhttp2.FrameType(frame[3]) {
	case xhttp2.FrameSettings:
		tc.sawSettings = true
	case xhttp2.FramePing:
		if (tc.shuttingDown.Load() || tc.idle.closing.Load()) &&
			xhttp2.Flags(frame[4]).Has(xhttp2.FlagPingAck) &&
			len(frame) == frameHeaderLen+len(pingData) && [8]byte(frame[frameHeaderLen:]) == pingData {
			tc.ackRead = true
			if !tc.injected {
				tc.injectAt = start + len(frame)
				tc.markInjected()
			}
		}
	}
}

// boundaryRead is called by frameScanner.scanWith at every frame boundary
// inside p. It stops scanning when clientGoAway should be injected at off:
// either right after the PING ACK that frameRead just saw, or at the first
// frame boundary once injectWanted is set and the client's SETTINGS was read.
func (tc *TrackedConn) boundaryRead(off int) bool {
	if tc.injectAt >= 0 {
		return true
	}
	if tc.idle.inject.Load() == injectWanted && tc.sawSettings {
		tc.injectAt = off
		tc.markInjected()
		return true
	}
	return false
}

// writePassthruLocked writes p (already scanned by Write's fast loop) to
// tc.conn. On a short write error, it rewinds the write scanner to the saved
// pre-span state and advances it over only the bytes actually written so
// frame boundaries remain exact for retries and Close-time GOAWAYs.
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) writePassthruLocked(
	p []byte,
	savedSkip int,
	savedInHeaderBlock bool,
	savedPrefaceSent bool,
) (int, error) {
	m, err := tc.conn.Write(p)
	if err == nil {
		return m, nil
	}
	if m < len(p) {
		tc.rewindWriteScannerLocked(p[:m], savedSkip, savedInHeaderBlock, savedPrefaceSent)
	}
	return m, err
}

// rewindWriteScannerLocked resets Write's frame scanner to a saved pre-span
// state and advances it over written, capturing any trailing partial header
// in tc.wbuf with tc.wsent == tc.wn.
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) rewindWriteScannerLocked(
	written []byte,
	savedSkip int,
	savedInHeaderBlock bool,
	savedPrefaceSent bool,
) {
	tc.wscan.skip = savedSkip
	tc.wscan.inHeaderBlock = savedInHeaderBlock
	tc.prefaceSent = savedPrefaceSent
	tc.wn = 0
	tc.wsent = 0
	for off := 0; off < len(written); {
		if tc.wscan.skip > 0 {
			k := min(tc.wscan.skip, len(written)-off)
			tc.wscan.skip -= k
			off += k
			continue
		}
		if len(written)-off < frameHeaderLen {
			tc.wn = copy(tc.wbuf[:], written[off:])
			tc.wsent = tc.wn
			return
		}
		hdr := written[off : off+frameHeaderLen]
		length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		typ := xhttp2.FrameType(hdr[3])
		tc.wscan.updateHeaderBlock(typ, xhttp2.Flags(hdr[4]))
		tc.prefaceSent = true
		off += frameHeaderLen
		tc.wscan.skip = length
	}
}

// finishServerGoAwayLocked reconciles a server GOAWAY frame whose first
// goAwayFrameLen bytes are buffered in tc.wbuf, writes or drops it, and
// returns the bytes from the current Write call accounted for (at most
// goAwayFrameLen-prev).
//
// A GOAWAY frame of the server's own takes the place of the second GOAWAY,
// whether shutting down or not: the server may start its own shutdown first.
// Once a second GOAWAY is already on the wire, a graceful server GOAWAY with
// no lower lastStreamID is dropped (including any debug data), a lower one
// passes through and lowers sentLastStreamID, and an error GOAWAY passes
// through with its lastStreamID clamped so it never rises (RFC 9113 §6.8). If
// our own second GOAWAY is still queued in pending, it is replaced by the
// server's authoritative GOAWAY while preserving any queued first GOAWAY and
// PING ahead of it.
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) finishServerGoAwayLocked(prev int) (int, error) {
	length := int(tc.wbuf[0])<<16 | int(tc.wbuf[1])<<8 | int(tc.wbuf[2])
	serverLast := binary.BigEndian.Uint32(tc.wbuf[frameHeaderLen:]) & maxStreamID
	errCode := xhttp2.ErrCode(binary.BigEndian.Uint32(tc.wbuf[frameHeaderLen+4:]))
	debugLen := length - 8
	curBytes := goAwayFrameLen - prev

	if !tc.wgoAwayReady {
		if tc.pendingSecond {
			tc.pending = tc.pending[:len(tc.pending)-goAwayFrameLen]
			tc.pendingSecond = false
			tc.goAway = goAwayFirst
		}
		if tc.goAway < goAwaySecond {
			tc.pending = append(tc.pending, tc.goAwayFramesLocked(goAwayFirst)...)
			if err := tc.flushLocked(); err != nil {
				tc.wn = prev
				tc.wgoAway = prev > 0
				return 0, err
			}
		} else if errCode == xhttp2.ErrCodeNo && serverLast >= tc.sentLastStreamID {
			tc.wn = 0
			tc.wsent = 0
			tc.wgoAway = false
			tc.prefaceSent = true
			tc.wscan.skip = debugLen
			tc.wdrop = debugLen
			return curBytes, nil
		}
	}

	out := tc.wbuf[tc.wsent:goAwayFrameLen]
	if tc.goAway >= goAwaySecond && errCode != xhttp2.ErrCodeNo && serverLast > tc.sentLastStreamID {
		frame := tc.wbuf
		binary.BigEndian.PutUint32(frame[frameHeaderLen:], tc.sentLastStreamID)
		out = frame[tc.wsent:goAwayFrameLen]
	}

	m, err := tc.conn.Write(out)
	sent := tc.wsent + m
	if sent > 0 && !tc.wgoAwayReady {
		if tc.goAway < goAwaySecond {
			tc.goAway = goAwaySecond
			tc.sentLastStreamID = serverLast
		} else if serverLast < tc.sentLastStreamID {
			tc.sentLastStreamID = serverLast
		}
		tc.wgoAwayReady = true
	}
	if sent < goAwayFrameLen {
		if sent < prev {
			tc.wn = prev
			tc.wsent = sent
			tc.wgoAway = true
			return 0, err
		}
		tc.wn = sent
		tc.wsent = sent
		tc.wgoAway = sent > 0
		return sent - prev, err
	}
	tc.wn = 0
	tc.wsent = 0
	tc.wgoAway = false
	tc.wgoAwayReady = false
	tc.prefaceSent = true
	tc.wscan.skip = debugLen
	return curBytes, err
}

// drain runs the first phase of the two-phase graceful shutdown of
// RFC 9113 §6.8: a GOAWAY with last stream ID 2^31-1 and a PING, then, once
// the client acknowledges the PING or pingAckTimeout elapses, asks the reader
// to inject a client GOAWAY so the HTTP/2 server stops admitting new streams
// and writes the authoritative second GOAWAY itself.
func (tc *TrackedConn) drain() {
	pingTimer := time.NewTimer(pingAckTimeout)
	defer pingTimer.Stop()

	advDone := make(chan error, 1)
	go func() {
		advDone <- tc.advance(goAwayFirst)
	}()

	select {
	case err := <-advDone:
		if err != nil {
			return
		}
		select {
		case <-tc.pingAcked:
		case <-tc.idle.injected:
			return
		case <-tc.closed:
			return
		case <-pingTimer.C:
		}
	case <-pingTimer.C:
	}
	if tc.idle.inject.CompareAndSwap(injectNone, injectWanted) {
		tc.wakeReader()
	}
}

// advance writes the GOAWAY frames that move tc's shutdown to target.
func (tc *TrackedConn) advance(target goAwayState) error {
	tc.wmu.Lock()
	defer tc.wmu.Unlock()
	return tc.writeLocked(tc.goAwayFramesLocked(target))
}

// writeOwedFrames writes the GOAWAY frames tc still owes, so that both are
// sent before it closes. It does not wait on a write in progress, and reports
// whether it acquired the write lock.
func (tc *TrackedConn) writeOwedFrames() bool {
	if !tc.wmu.TryLock() {
		return false
	}
	defer tc.wmu.Unlock()
	if tc.goAway < goAwaySecond || len(tc.pending) > 0 {
		_ = tc.conn.SetWriteDeadline(time.Now().Add(closeWriteTimeout))
		tc.pending = append(tc.pending, tc.goAwayFramesLocked(goAwaySecond)...)
		if tc.wireAtBoundaryLocked() || tc.wpartialPending {
			_ = tc.flushLocked()
		}
	}
	return true
}

// goAwayFramesLocked moves tc's shutdown to target, and returns the frames
// that takes, so that each GOAWAY is written at most once, and in order.
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) goAwayFramesLocked(target goAwayState) []byte {
	var frames []byte
	for ; tc.goAway < target; tc.goAway++ {
		switch tc.goAway {
		case goAwayNone:
			frames = append(frames, goAwayFrame(maxStreamID)...)
			frames = append(frames, pingFrame()...)
		case goAwayFirst:
			tc.idMu.Lock()
			lastStreamID := tc.lastStreamID
			tc.idMu.Unlock()
			tc.sentLastStreamID = lastStreamID
			tc.pendingSecond = true
			frames = append(frames, goAwayFrame(lastStreamID)...)
		}
	}
	return frames
}

// wireAtBoundaryLocked reports whether the underlying connection is between
// two frames outside a header block once the server started its connection
// preface, even if a buffered frame prefix has not started writing yet.
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) wireAtBoundaryLocked() bool {
	return tc.prefaceSent && tc.wsent == 0 && !tc.wpartialPending && tc.wscan.atBoundary()
}

// atBoundaryLocked reports whether frames can be written now: between two
// frames outside a header block, with no partial header, GOAWAY, or pending
// frame buffered, once the server started its connection preface, as its
// SETTINGS frame MUST come first (RFC 9113 §3.4).
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) atBoundaryLocked() bool {
	return tc.wn == 0 && tc.wireAtBoundaryLocked()
}

// writeLocked writes frames now if between two frames (or continuing a
// partially written pending frame), or at the next frame boundary otherwise.
func (tc *TrackedConn) writeLocked(frames []byte) error {
	tc.pending = append(tc.pending, frames...)
	if !tc.atBoundaryLocked() && !tc.wpartialPending {
		return nil
	}
	return tc.flushLocked()
}

// flushLocked writes any pending frames to the underlying connection.
// Note: only thread-safe if tc.wmu is held.
func (tc *TrackedConn) flushLocked() error {
	if len(tc.pending) == 0 {
		return nil
	}
	m, err := tc.conn.Write(tc.pending)
	if m >= len(tc.pending) {
		tc.pending = nil
		tc.pendingSecond = false
		tc.wpartialPending = false
		if tc.goAway >= goAwayFirst {
			tc.markFirstFlushed()
		}
		return err
	}
	if m > 0 {
		tc.pending = tc.pending[m:]
		tc.pendingSecond = false
		tc.wpartialPending = true
	} else if !tc.wpartialPending && !os.IsTimeout(err) {
		tc.pending = nil
		tc.pendingSecond = false
	}
	return err
}

// markFirstFlushed records that the first GOAWAY + PING has been written to
// the underlying connection and wakes any closeIdle waiting on it.
func (tc *TrackedConn) markFirstFlushed() {
	if tc.firstFlushed.Swap(true) {
		return
	}
	tc.lmu.Lock()
	if tc.firstFlushWait != nil {
		close(tc.firstFlushWait)
		tc.firstFlushWait = nil
	}
	tc.lmu.Unlock()
}

// awaitFirstGoAwayFlushed waits until the first GOAWAY + PING has been
// flushed to the underlying connection or tc has closed.
func (tc *TrackedConn) awaitFirstGoAwayFlushed() {
	tc.lmu.Lock()
	if tc.firstFlushed.Load() {
		tc.lmu.Unlock()
		return
	}
	ch := tc.firstFlushWait
	if ch == nil {
		ch = make(chan struct{})
		tc.firstFlushWait = ch
	}
	tc.lmu.Unlock()
	select {
	case <-ch:
	case <-tc.closed:
	}
}
