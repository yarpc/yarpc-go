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

package grpc

import (
	"bytes"
	"context"
	"io"
	"io/ioutil"
	"sync"

	"github.com/gogo/status"
	"github.com/opentracing/opentracing-go"
	"go.uber.org/atomic"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/internal/grpcerrorcodes"
	"go.uber.org/yarpc/yarpcerrors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
)

var (
	_ transport.StreamHeadersSender = (*serverStream)(nil)
	_ transport.StreamHeadersReader = (*clientStream)(nil)
)

// BufferProvider is an optional interface that io.ReadCloser implementations
// can implement to provide direct access to a mem.Buffer for zero-copy transmission.
type BufferProvider interface {
	io.ReadCloser
	Buffer() mem.Buffer
}

type serverStream struct {
	ctx    context.Context
	req    *transport.StreamRequest
	stream grpc.ServerStream
}

func newServerStream(ctx context.Context, req *transport.StreamRequest, stream grpc.ServerStream) *serverStream {
	return &serverStream{
		ctx:    ctx,
		req:    req,
		stream: stream,
	}
}

func (ss *serverStream) Context() context.Context {
	return ss.ctx
}

func (ss *serverStream) Request() *transport.StreamRequest {
	return ss.req
}

func (ss *serverStream) SendMessage(_ context.Context, m *transport.StreamMessage) error {
	if bufferProvider, ok := m.Body.(BufferProvider); ok {
		buffer := bufferProvider.Buffer()
		err := ss.stream.SendMsg(buffer)
		_ = m.Body.Close()
		return toYARPCStreamError(err)
	}

	msg, err := ioutil.ReadAll(m.Body)
	_ = m.Body.Close()
	if err != nil {
		return err
	}
	return toYARPCStreamError(ss.stream.SendMsg(msg))
}

func (ss *serverStream) ReceiveMessage(_ context.Context) (*transport.StreamMessage, error) {
	var msg []byte
	if err := ss.stream.RecvMsg(&msg); err != nil {
		return nil, toYARPCStreamError(err)
	}
	return &transport.StreamMessage{
		Body:     newBytesBody(msg),
		BodySize: len(msg),
	}, nil
}

// bytesBody wraps a []byte and exposes direct access to
// the underlying bytes via the Bytes method.
type bytesBody struct {
	data   []byte
	reader *bytes.Reader
}

func newBytesBody(data []byte) *bytesBody {
	return &bytesBody{data: data, reader: bytes.NewReader(data)}
}

func (b *bytesBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *bytesBody) Bytes() []byte              { return b.data }
func (b *bytesBody) Close() error               { return nil }

func (ss *serverStream) SendHeaders(headers transport.Headers) error {
	md := make(metadata.MD, headers.Len())
	for k, v := range headers.Items() {
		md.Set(k, v)
	}
	return ss.stream.SendHeader(md)
}

type clientStream struct {
	ctx     context.Context
	req     *transport.StreamRequest
	stream  grpc.ClientStream
	span    opentracing.Span
	closed  atomic.Bool
	release func(error)

	// closeSent is set once the caller has half-closed the stream, and
	// aheadStarted once the stream has read ahead, which it does once, see
	// readAhead.
	closeSent    atomic.Bool
	aheadStarted atomic.Bool
	mu           sync.Mutex
	ahead        chan recvResult // the read ahead in flight, if any
}

type recvResult struct {
	msg []byte
	err error
}

func newClientStream(ctx context.Context, req *transport.StreamRequest, stream grpc.ClientStream, span opentracing.Span, release func(error)) *clientStream {
	return &clientStream{
		ctx:     ctx,
		req:     req,
		stream:  stream,
		span:    span,
		release: release,
	}
}

func (cs *clientStream) Context() context.Context {
	return cs.ctx
}

func (cs *clientStream) Request() *transport.StreamRequest {
	return cs.req
}

func (cs *clientStream) SendMessage(_ context.Context, m *transport.StreamMessage) error {
	if cs.closed.Load() { // If the stream is closed, we should not be sending messages on it.
		return io.EOF
	}

	if bufferProvider, ok := m.Body.(BufferProvider); ok {
		buffer := bufferProvider.Buffer()
		err := cs.stream.SendMsg(buffer)
		_ = m.Body.Close()
		if err != nil {
			return toYARPCStreamError(cs.closeWithErr(err))
		}
		return nil
	}

	msg, err := ioutil.ReadAll(m.Body)
	_ = m.Body.Close()
	if err != nil {
		return toYARPCStreamError(err)
	}
	if err := cs.stream.SendMsg(msg); err != nil {
		return toYARPCStreamError(cs.closeWithErr(err))
	}
	return nil
}

func (cs *clientStream) ReceiveMessage(context.Context) (*transport.StreamMessage, error) {
	// TODO use buffers for performance reasons.
	r := cs.recv()
	if r.err != nil {
		return nil, toYARPCStreamError(cs.closeWithErr(r.err))
	}
	if cs.closeSent.Load() && !cs.aheadStarted.Swap(true) {
		cs.readAhead()
	}
	return &transport.StreamMessage{Body: newBytesBody(r.msg)}, nil
}

// recv returns the result of the read ahead if there is one, and reads from the
// stream otherwise.
func (cs *clientStream) recv() (r recvResult) {
	cs.mu.Lock()
	ahead := cs.ahead
	cs.ahead = nil
	cs.mu.Unlock()
	if ahead != nil {
		return <-ahead
	}
	r.err = cs.stream.RecvMsg(&r.msg)
	return r
}

// readAhead reads the next message in the background, for the next
// ReceiveMessage to return. It does so once, after the first message that
// ReceiveMessage returns once the stream is half-closed.
//
// The stream's slot on its connection is given back when grpc-go finishes the
// RPC (see Outbound.stream). Unless its context ends, grpc-go does that only
// when a read returns an error, which is io.EOF once the server has ended the
// call. A caller that has half-closed the stream and reads only one response,
// as the generated client of a client-streaming call does, never reads on to
// it, and would hold the slot until its context ends. A caller that reads more
// finds the end of the stream itself, and would pay for a read ahead of each of
// its messages with a goroutine and a hand-off to it.
//
// At most one read is in flight, as grpc-go requires: the read ahead is started
// only after the previous read has returned, and the next ReceiveMessage waits
// for it. None is started after an error, which ends the stream: later calls
// to ReceiveMessage read from the stream themselves, and get the error again.
func (cs *clientStream) readAhead() {
	ahead := make(chan recvResult, 1)
	cs.mu.Lock()
	cs.ahead = ahead
	cs.mu.Unlock()
	go func() {
		var r recvResult
		r.err = cs.stream.RecvMsg(&r.msg)
		ahead <- r
	}()
}

func (cs *clientStream) Close(context.Context) error {
	_ = cs.closeWithErr(nil)
	cs.closeSent.Store(true)
	return cs.stream.CloseSend()
}

func (cs *clientStream) Headers() (transport.Headers, error) {
	md, err := cs.stream.Header()
	if err != nil {
		return transport.NewHeaders(), err
	}
	headers := transport.NewHeadersWithCapacity(len(md))
	for k, vs := range md {
		if len(vs) > 0 {
			headers = headers.With(k, vs[0])
		}
	}
	return headers, nil
}

func (cs *clientStream) closeWithErr(err error) error {
	if !cs.closed.Swap(true) {
		err = transport.UpdateSpanWithErr(cs.span, err)
		cs.span.Finish()
		cs.release(err)
	}
	return err
}

func toYARPCStreamError(err error) error {
	if err == nil {
		return nil
	}
	if err == io.EOF {
		return err
	}
	if yarpcerrors.IsStatus(err) {
		return err
	}
	status, ok := status.FromError(err)
	// if not a yarpc error or grpc error, just return a wrapped error
	if !ok {
		return yarpcerrors.FromError(err)
	}
	code, ok := grpcerrorcodes.GRPCCodeToYARPCCode[status.Code()]
	if !ok {
		code = yarpcerrors.CodeUnknown
	}
	yarpcerr := yarpcerrors.Newf(code, "%s", status.Message())
	details, err := marshalError(status)
	if err != nil {
		return yarpcerrors.FromError(err)
	}
	if details != nil {
		yarpcerr = yarpcerr.WithDetails(details)
	}
	return yarpcerr
}
