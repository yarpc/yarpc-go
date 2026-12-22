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
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"go.uber.org/yarpc/transport/internal/connpool"
	"go.uber.org/yarpc/yarpcerrors"
	"golang.org/x/net/http2"
)

var (
	_ sender = (*http.Client)(nil)
	_ sender = (*transportSender)(nil)
	_ sender = (*h2ConnSender)(nil)
	_ sender = (*h2PeerSender)(nil)
)

type sender interface {
	Do(*http.Request) (*http.Response, error)
}

type transportSender struct {
	// This avoids calling http.Client.Do on the same HTTP request twice.
	*http.Client
}

func (t *transportSender) Do(req *http.Request) (*http.Response, error) {
	return t.Client.Transport.RoundTrip(req)
}

// h2ConnSender routes a request through one specific pooled HTTP/2
// connection. Calling wrapper.Conn.RoundTrip directly (rather than via
// http.Client.Do) means requests never get automatic redirect-following or
// http.Client's extra error wrapping, matching transportSender's semantics
// for the HTTP/1 path above.
type h2ConnSender struct {
	wrapper *connpool.Wrapper[*http2.ClientConn]
	// pool is the pool wrapper belongs to. When set, each request checks
	// whether the pool needs to grow (see connpool.Pool.TryScaleUp), the way
	// the gRPC outbound does after picking a connection. Nil disables that.
	pool *connpool.Pool[*http2.ClientConn]
	// observer tracks wire-level SETTINGS and GOAWAY frames for wrapper.Conn
	// when available (see h2FrameObserver).
	observer *h2FrameObserver
	// streamClaimed means the stream slot was already claimed via
	// Pool.AcquireStream, so Do must not increment it again.
	streamClaimed bool
}

func (s *h2ConnSender) Do(req *http.Request) (*http.Response, error) {
	// The stream is counted as in flight from here until the response body
	// is finished (see streamCountBody) -- not until RoundTrip returns,
	// which is only the response headers. The count drives both scale-up and
	// the scale-down/idle transitions, which close connections once their
	// count reaches zero, so releasing it while the body is still being read
	// would let the pool close a connection under an open stream.
	if !s.streamClaimed {
		s.wrapper.IncStreamCount()
	}
	if s.pool != nil {
		s.pool.TryScaleUp(s.wrapper)
	}

	resp, err := s.wrapper.Conn.RoundTrip(req)
	if err != nil {
		s.wrapper.DecStreamCount()
		s.retireIfUnusable(req, err)
		return resp, err
	}

	resp.Body = &streamCountBody{ReadCloser: resp.Body, release: s.wrapper.DecStreamCount}
	return resp, nil
}

// retireIfUnusable retires the connection if req's failed round trip shows it
// can take no more requests: it is closed, closing (GOAWAY), or out of stream
// IDs. Per-request failures (timeouts, stream resets) do not retire it, since
// that would abort the connection's other in-flight requests.
//
// Requests whose own context ended are skipped: State can block on x/net's
// write mutex well past the caller's deadline, and the watcher detects dead
// connections on its own.
func (s *h2ConnSender) retireIfUnusable(req *http.Request, err error) {
	if req.Context().Err() != nil {
		return
	}
	st := s.wrapper.Conn.State()
	closing := st.Closing || (s.observer != nil && s.observer.gotGoAway())
	// A connection out of stream IDs is neither closed nor closing, so only
	// this error reveals it. With StrictMaxConcurrentStreams, x/net returns it
	// only for a connection that will never take another request.
	if !st.Closed && !closing && err.Error() != h2ErrClientConnUnusable {
		return
	}
	seenSettings := st.MaxConcurrentStreams > 0
	if s.observer != nil {
		seenSettings = s.observer.hasSeenSettings()
	}
	// Retire now rather than waiting for the watcher, so PickConn stops
	// handing it out.
	if s.pool != nil {
		retireClosedH2ConnState(s.pool, s.wrapper, st.Closed, seenSettings)
	} else {
		s.wrapper.Retire()
	}
}

// streamCountBody holds a response's stream count until the stream is
// finished: the body reaching EOF or failing, or being closed, whichever
// comes first. release runs exactly once.
type streamCountBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *streamCountBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.once.Do(b.release)
	}
	return n, err
}

func (b *streamCountBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

// maxH2RetryAttempts bounds replay attempts for a request that failed for a
// reason net/http2's own *http2.Transport would have retried internally on
// a fresh connection (see (*http2.Transport).roundTripViaPool). It mirrors
// that function's own retry limit.
const maxH2RetryAttempts = 6

// h2PeerSender routes a request through httpPeer's HTTP/2 connection pool,
// picking a connection (or waiting, within the request's context, for the
// pool to dial one) via h2StreamSenderContext and replaying the
// request on a different connection when it fails for a reason
// *http2.Transport would itself have retried transparently -- a GOAWAY, an
// otherwise-unusable connection, or a refused stream. Talking to a specific
// *http2.ClientConn directly (h2ConnSender), instead of routing every
// request through *http2.Transport's own pool, otherwise loses that
// built-in replay entirely, since (*http2.ClientConn).RoundTrip never
// retries on its own.
type h2PeerSender struct {
	peer *httpPeer

	// retryBackoff returns how long to wait before replaying a request for
	// the given retry number (1 for the second retry, and so on). Nil uses
	// h2RetryBackoff; tests override it to avoid real sleeps.
	retryBackoff func(retry int) time.Duration
}

func (s *h2PeerSender) Do(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		connSender, err := s.peer.h2StreamSenderContext(req.Context())
		if err != nil {
			switch {
			case req.Context().Err() != nil && errors.Is(err, req.Context().Err()):
				// The request's own deadline or cancellation while waiting
				// for a connection; returned as-is, like a round-trip one.
				// Checked against the request's context because a backoff
				// dial error can also wrap context.DeadlineExceeded, and that
				// means the peer is unavailable.
				return nil, err
			case errors.Is(err, errH2TransportStopping):
				return nil, yarpcerrors.Newf(yarpcerrors.CodeFailedPrecondition,
					"HTTP/2 transport is stopping for peer %q: %w", s.peer.addr, err)
			case errors.Is(err, errH2PeerReleased):
				return nil, yarpcerrors.Newf(yarpcerrors.CodeUnavailable,
					"HTTP/2 peer %q was released: %w", s.peer.addr, err)
			default:
				return nil, yarpcerrors.Newf(yarpcerrors.CodeUnavailable,
					"no HTTP/2 connection available for peer %q: %v", s.peer.addr, err)
			}
		}

		resp, err := connSender.Do(req)
		if err == nil || attempt >= maxH2RetryAttempts {
			return resp, err
		}

		nextReq, retryable := nextH2Request(req, err)
		if !retryable {
			return resp, err
		}
		req = nextReq

		// Like net/http2: replay the first retry immediately, then back off
		// exponentially so a peer that keeps refusing or closing connections
		// is not hammered. The wait ends early if the request's context does.
		if attempt > 0 {
			backoff := s.retryBackoff
			if backoff == nil {
				backoff = h2RetryBackoff
			}
			if err := sleepContext(req.Context(), backoff(attempt)); err != nil {
				return nil, err
			}
		}
	}
}

// h2RetryBackoff is the wait before the given retry (1-based, from the
// second retry on): 1s, 2s, 4s, ... plus up to 10% jitter, the schedule
// net/http2 uses for its own transparent retries.
func h2RetryBackoff(retry int) time.Duration {
	backoff := float64(uint(1) << (uint(retry) - 1))
	backoff += backoff * (0.1 * rand.Float64())
	return time.Duration(backoff * float64(time.Second))
}

// sleepContext waits for d, or until ctx is done, whichever comes first, and
// returns ctx's error in the latter case.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// nextH2Request reports whether err is a reason *http2.Transport would
// itself retry a request on a new connection, and if so, returns the
// request to replay: err's retryability and the request-rebuilding logic
// here mirror golang.org/x/net/http2's own (unexported) canRetryError and
// shouldRetryRequest.
func nextH2Request(req *http.Request, err error) (*http.Request, bool) {
	if !isRetryableH2Error(err) {
		return nil, false
	}

	if req.Body == nil || req.Body == http.NoBody {
		return req, true
	}
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, false
		}
		newReq := new(http.Request)
		*newReq = *req
		newReq.Body = body
		return newReq, true
	}
	// A connection reported unusable before any part of the request was
	// written is safe to replay unmodified, same as net/http2's own
	// errClientConnUnusable special case.
	if err.Error() == h2ErrClientConnUnusable {
		return req, true
	}
	return nil, false
}

// h2ErrClientConnUnusable and h2ErrClientConnGotGoAway mirror the unexported
// sentinel error strings golang.org/x/net/http2 uses for conditions its own
// Transport retries transparently. They're matched by message because the
// package does not export them, but the message is the stable text a caller
// of (*http2.ClientConn).RoundTrip observes for these conditions.
const (
	h2ErrClientConnUnusable  = "http2: client conn not usable"
	h2ErrClientConnGotGoAway = "http2: Transport received Server's graceful shutdown GOAWAY"
)

func isRetryableH2Error(err error) bool {
	if se, ok := err.(http2.StreamError); ok {
		return se.Code == http2.ErrCodeRefusedStream
	}
	switch err.Error() {
	case h2ErrClientConnUnusable, h2ErrClientConnGotGoAway:
		return true
	}
	return false
}
