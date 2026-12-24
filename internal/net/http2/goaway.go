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
	"encoding/binary"
	"net"
	"os"
	"time"
)

const (
	// RFC 9113 HTTP/2 connection preface, frame types, flags, and error codes.
	clientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

	frameTypeHeaders      byte = 0x1
	frameTypeSettings     byte = 0x4
	frameTypePushPromise  byte = 0x5
	frameTypePing         byte = 0x6
	frameTypeGoAway       byte = 0x7
	frameTypeContinuation byte = 0x9

	flagHeadersEndHeaders byte = 0x4
	flagPingAck           byte = 0x1

	errCodeNo uint32 = 0x0

	frameHeaderLen = 9
	goAwayFrameLen = frameHeaderLen + 8
	maxStreamID    = 1<<31 - 1

	// pingAckTimeout bounds how long the second GOAWAY waits for the client
	// to acknowledge the PING sent with the first one, once written, and how
	// long shutting down waits for them to be written, before the HTTP/2
	// server takes over either way.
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

// goAwayFrame encodes a GOAWAY frame with NO_ERROR (RFC 9113 §6.8).
func goAwayFrame(lastStreamID uint32) []byte {
	frame := make([]byte, goAwayFrameLen)
	frame[2] = 8 // payload length
	frame[3] = frameTypeGoAway
	binary.BigEndian.PutUint32(frame[frameHeaderLen:], lastStreamID&maxStreamID)
	binary.BigEndian.PutUint32(frame[frameHeaderLen+4:], errCodeNo)
	return frame
}

// pingFrame encodes the PING frame sent with the first GOAWAY (RFC 9113 §6.7).
func pingFrame() []byte {
	frame := make([]byte, frameHeaderLen+len(pingData))
	frame[2] = byte(len(pingData)) // payload length
	frame[3] = frameTypePing
	copy(frame[frameHeaderLen:], pingData[:])
	return frame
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
func (s *frameScanner) updateHeaderBlock(typ, flags byte) {
	switch typ {
	case frameTypeHeaders, frameTypePushPromise, frameTypeContinuation:
		// END_HEADERS is the same flag for all three.
		s.inHeaderBlock = flags&flagHeadersEndHeaders == 0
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
		typ := s.buf[3]
		if typ == frameTypePing && length == len(pingData) && s.n < len(s.buf) {
			continue
		}
		if onHeaderBlock != nil {
			streamID := binary.BigEndian.Uint32(s.buf[5:]) & maxStreamID
			if s.inHeaderBlock {
				if typ != frameTypeContinuation || streamID != s.headerStream {
					s.headerStream = 0
				}
			} else if typ == frameTypeHeaders && streamID%2 == 1 {
				s.headerStream = streamID
			}
		}
		s.updateHeaderBlock(typ, s.buf[4])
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
// in what Read read.
// It notes the client's SETTINGS and the PING ACK, which the next Read
// signals: the reader may read ahead, as a [bufio.Reader] does, so the HTTP/2
// server may not have processed the frames read with the ACK yet. The reader
// only reads again once it consumed them, and the HTTP/2 server reads a frame
// only once it processed the previous one: by then, it has seen every stream
// the client opened before the ACK.
// While shutting down or closing once idle, it notes the PING ACK, for Read
// to inject a client GOAWAY at the last frame boundary of what it read, so
// the HTTP/2 server stops accepting new streams and writes the authoritative
// second GOAWAY itself: see boundaryRead.
func (tc *TrackedConn) frameRead(_ int, frame []byte) {
	switch frame[3] {
	case frameTypeSettings:
		tc.sawSettings = true
	case frameTypePing:
		if (tc.shuttingDown.Load() || tc.idle.closing.Load()) &&
			frame[4]&flagPingAck != 0 &&
			len(frame) == frameHeaderLen+len(pingData) && [8]byte(frame[frameHeaderLen:]) == pingData {
			tc.ackRead = true
			if !tc.injected {
				tc.ackSeen = true
			}
		}
	}
}

// boundaryRead is called by frameScanner.scanWith at every frame boundary
// inside p, for Read to inject clientGoAway at the one it notes in injectAt.
// Once frameRead saw the PING ACK, that is the last one in p, so that the
// HTTP/2 server also serves the streams that the client opened as it sent
// the ACK, such as one whose stream ID it took before it read the first
// GOAWAY, but whose HEADERS it wrote after the ACK: what Read read is all
// there, and waiting for more would delay the HTTP/2 server's own shutdown.
// Such HEADERS read later are left out of the second GOAWAY: the stream was
// not processed, so the client can retry it safely (RFC 9113 §6.8).
// Otherwise, it is the first one once injectWanted is set and the client's
// SETTINGS was read, at which it stops scanning.
func (tc *TrackedConn) boundaryRead(off int) bool {
	if tc.ackSeen {
		tc.injectAt = off
		return false
	}
	if tc.idle.inject.Load() == injectWanted && tc.sawSettings {
		tc.injectAt = off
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
		typ := hdr[3]
		tc.wscan.updateHeaderBlock(typ, hdr[4])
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
	errCode := binary.BigEndian.Uint32(tc.wbuf[frameHeaderLen+4:])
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
		} else if errCode == errCodeNo && serverLast >= tc.sentLastStreamID {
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
	if tc.goAway >= goAwaySecond && errCode != errCodeNo && serverLast > tc.sentLastStreamID {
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

// closedChan is a closed channel, for waits that are already over.
var closedChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// drain runs the first phase of the two-phase graceful shutdown of
// RFC 9113 §6.8: a GOAWAY with last stream ID 2^31-1 and a PING, then, once
// the client acknowledges the PING or pingAckTimeout elapses after they were
// written, asks the reader to inject a client GOAWAY so the HTTP/2 server
// stops admitting new streams and writes the authoritative second GOAWAY
// itself. It also waits at most pingAckTimeout for them to be written, then
// asks the reader to inject the client GOAWAY right away, and leaves a write
// still stalled to Close: drain returns within twice pingAckTimeout.
//
// The first phase is over once the reader injected a client GOAWAY, as
// closing once idle does, or once tc is closed; and right away if the HTTP/2
// server already wrote a GOAWAY of its own, which took the place of the
// second one.
//
// A goroutine writes the first GOAWAY and PING, which a stalled write may
// keep running after drain returns. The returned channel is closed once that
// goroutine is done: once tc is closed, the caller must wait for it, so that
// nothing writes to the connection after it is closed.
func (tc *TrackedConn) drain() <-chan struct{} {
	if isSignaled(tc.idle.injected) || tc.isClosed() {
		return closedChan
	}

	written := make(chan struct{})
	var over bool
	go func() {
		defer close(written)
		var err error
		over, err = tc.advanceFirst()
		// A write that timed out keeps the frames left pending, to write at
		// the next frame boundary: only other errors break the connection.
		if over = over || (err != nil && !os.IsTimeout(err)); !over {
			tc.awaitFirstGoAwayFlushed()
		}
	}()

	timer := time.NewTimer(pingAckTimeout)
	defer func() { timer.Stop() }()
	wrote := (<-chan struct{})(written)
	for {
		select {
		case <-wrote:
			if over {
				return written
			}
			// The client has pingAckTimeout to acknowledge the PING from now.
			wrote = nil
			timer.Stop()
			timer = time.NewTimer(pingAckTimeout)
		case <-tc.pingAcked:
			tc.requestInjection()
			return written
		case <-tc.idle.injected:
			return written
		case <-tc.closed:
			return written
		case <-timer.C:
			tc.requestInjection()
			return written
		}
	}
}

// advanceFirst writes the first GOAWAY and PING, or queues them for the next
// frame boundary, unless tc is closed. It reports whether the first phase is
// over already: the HTTP/2 server wrote a GOAWAY of its own, which took the
// place of the second one.
func (tc *TrackedConn) advanceFirst() (over bool, err error) {
	tc.wmu.Lock()
	defer tc.wmu.Unlock()
	if tc.isClosed() {
		return false, net.ErrClosed
	}
	if tc.goAway >= goAwaySecond {
		return true, nil
	}
	return false, tc.writeLocked(tc.goAwayFramesLocked(goAwayFirst))
}

// advance writes the GOAWAY frames that move tc's shutdown to target, unless
// tc is closed.
func (tc *TrackedConn) advance(target goAwayState) error {
	tc.wmu.Lock()
	defer tc.wmu.Unlock()
	if tc.isClosed() {
		return net.ErrClosed
	}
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
		// Not a timeout: the connection is broken, so the frames are not
		// retried. What the HTTP/2 server writes later can only fail too, so
		// nothing is reordered, and the wait of a shutdown or an idle close
		// stays bounded by their timeouts.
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
