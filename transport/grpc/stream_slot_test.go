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
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opentracing/opentracing-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/yarpcerrors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// failingInjectTracer is a tracer that cannot inject a span's context into the
// headers of a request.
type failingInjectTracer struct{ opentracing.NoopTracer }

func (failingInjectTracer) Inject(opentracing.SpanContext, interface{}, interface{}) error {
	return errors.New("test: inject failed")
}

// peerOf returns the peer behind an outbound that has one.
func peerOf(t *testing.T, out *Outbound) *grpcPeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, onFinish, err := out.Chooser().Choose(ctx, nil)
	require.NoError(t, err)
	onFinish(nil)
	return p.(*grpcPeer)
}

// streamsHeld is the number of streams the peer's connections are carrying, as
// the pool counts them.
func streamsHeld(p *grpcPeer) (n int32) {
	for _, w := range p.pool.LoadConns() {
		n += w.StreamCount()
	}
	return n
}

// startedSingleOutbound is an outbound to an address nothing listens on, which
// is enough for the calls that fail before they reach the network.
func startedSingleOutbound(t *testing.T, tr *Transport) *Outbound {
	t.Helper()
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	out := tr.NewSingleOutbound("127.0.0.1:1")
	require.NoError(t, out.Start())
	t.Cleanup(func() { assert.NoError(t, out.Stop()) })
	return out
}

func rawStreamRequest() *transport.StreamRequest {
	return &transport.StreamRequest{Meta: &transport.RequestMeta{
		Caller: "caller", Service: "service", Encoding: "raw", Procedure: "stream",
	}}
}

// A call claims a stream on a connection before it is made, and the claim is
// given back when the call is done, whether it succeeded or not: a claim that
// is never given back would keep a connection that is retiring open for good,
// and count against the connection's load.
func TestUnaryCallsGiveBackTheirStreamSlot(t *testing.T) {
	te := testEnvOptions{TransportOptions: []TransportOption{WithDynamicConnectionScaling(false)}}
	te.do(t, func(t *testing.T, e *testEnv) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p := peerOf(t, e.Outbound)

		require.NoError(t, e.SetValueYARPC(ctx, "foo", "bar"))
		_, err := e.GetValueYARPC(ctx, "missing")
		require.Error(t, err)

		assert.Zero(t, streamsHeld(p), "the calls are done")
	})
}

func TestStreamThatCannotInjectItsTraceGivesBackItsStreamSlot(t *testing.T) {
	out := startedSingleOutbound(t, NewTransport(
		WithDynamicConnectionScaling(false),
		Tracer(failingInjectTracer{}),
	))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := out.CallStream(ctx, rawStreamRequest())

	require.Error(t, err)
	assert.Zero(t, streamsHeld(peerOf(t, out)))
}

// grpc-go ends the RPC itself, and so reports it finished, when a stream cannot
// be created because its channel is closed, and the stream's own release must
// not follow it: the slot is given back once.
func TestStreamOnAClosedChannelGivesBackItsStreamSlotOnce(t *testing.T) {
	out := startedSingleOutbound(t, NewTransport(WithDynamicConnectionScaling(false)))
	p := peerOf(t, out)
	conns := p.pool.LoadConns()
	require.Len(t, conns, 1)
	require.NoError(t, conns[0].Conn.Close())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := out.CallStream(ctx, rawStreamRequest())

	require.Error(t, err)
	assert.Zero(t, conns[0].StreamCount())
}

// streamHandlerFunc is a transport.StreamHandler that is a function.
type streamHandlerFunc func(*transport.ServerStream) error

func (f streamHandlerFunc) HandleStream(s *transport.ServerStream) error { return f(s) }

// serveStream serves handler as the stream procedure that rawStreamRequest
// calls, and returns an outbound to it that holds one connection.
func serveStream(t *testing.T, handler transport.StreamHandler) *Outbound {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	serverTransport := NewTransport()
	inbound := serverTransport.NewInbound(listener)
	router := yarpc.NewMapRouter("service")
	router.Register([]transport.Procedure{{
		Name:        "stream",
		Service:     "service",
		Encoding:    raw.Encoding,
		HandlerSpec: transport.NewStreamHandlerSpec(handler),
	}})
	inbound.SetRouter(router)
	require.NoError(t, serverTransport.Start())
	require.NoError(t, inbound.Start())
	t.Cleanup(func() {
		assert.NoError(t, inbound.Stop())
		assert.NoError(t, serverTransport.Stop())
	})

	clientTransport := NewTransport(WithDynamicConnectionScaling(false))
	require.NoError(t, clientTransport.Start())
	t.Cleanup(func() { assert.NoError(t, clientTransport.Stop()) })
	out := clientTransport.NewSingleOutbound(listener.Addr().String())
	require.NoError(t, out.Start())
	t.Cleanup(func() { assert.NoError(t, out.Stop()) })
	return out
}

func streamMessage(body string) *transport.StreamMessage {
	return &transport.StreamMessage{Body: io.NopCloser(strings.NewReader(body))}
}

// receiveBody receives a message, and fails the test if none arrives within
// five seconds, which a receive that is stuck would not do by itself.
func receiveBody(ctx context.Context, t *testing.T, s *transport.ClientStream) string {
	t.Helper()
	type result struct {
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		msg, err := s.ReceiveMessage(ctx)
		if err != nil {
			done <- result{err: err}
			return
		}
		body, err := io.ReadAll(msg.Body)
		done <- result{body: string(body), err: err}
	}()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		return r.body
	case <-time.After(5 * time.Second):
		require.FailNow(t, "ReceiveMessage did not return")
		return ""
	}
}

// A call to a client-streaming procedure ends the way the generated client ends
// it: the stream is half-closed, its one response is read, and nothing more.
// grpc-go finishes an RPC, and so reports it finished, only when a read returns
// an error such as io.EOF, so the stream reads on by itself. The slot is given
// back when the server ends the call, not when the caller's context ends.
func TestClientStreamingCallGivesBackItsStreamSlotOnceItsResponseIsRead(t *testing.T) {
	out := serveStream(t, streamHandlerFunc(func(s *transport.ServerStream) error {
		for {
			_, err := s.ReceiveMessage(s.Context())
			if err == io.EOF {
				return s.SendMessage(s.Context(), streamMessage("done"))
			}
			if err != nil {
				return err
			}
		}
	}))
	p := peerOf(t, out)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, err := out.CallStream(ctx, rawStreamRequest())
	require.NoError(t, err)
	require.NoError(t, stream.SendMessage(ctx, streamMessage("a")))
	require.NoError(t, stream.SendMessage(ctx, streamMessage("b")))
	require.EqualValues(t, 1, streamsHeld(p), "the call is open")
	require.NoError(t, stream.Close(ctx))

	assert.Equal(t, "done", receiveBody(ctx, t, stream))

	assert.Eventually(t, func() bool { return streamsHeld(p) == 0 }, 5*time.Second, 10*time.Millisecond,
		"the server has ended the call and the caller has not given up on it")
	assert.NoError(t, ctx.Err())
}

// Reading ahead must not give the slot back early: a half-closed call that the
// server is still answering holds it, whatever has been read so far, and the
// messages arrive in order.
func TestServerStreamingCallKeepsItsStreamSlotUntilTheServerEndsIt(t *testing.T) {
	proceed := make(chan struct{})
	out := serveStream(t, streamHandlerFunc(func(s *transport.ServerStream) error {
		if _, err := s.ReceiveMessage(s.Context()); err != nil {
			return err
		}
		if err := s.SendMessage(s.Context(), streamMessage("1")); err != nil {
			return err
		}
		select {
		case <-proceed:
		case <-s.Context().Done():
			return s.Context().Err()
		}
		for _, body := range []string{"2", "3"} {
			if err := s.SendMessage(s.Context(), streamMessage(body)); err != nil {
				return err
			}
		}
		return nil
	}))
	p := peerOf(t, out)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, err := out.CallStream(ctx, rawStreamRequest())
	require.NoError(t, err)
	require.NoError(t, stream.SendMessage(ctx, streamMessage("request")))
	require.NoError(t, stream.Close(ctx))
	assert.Equal(t, "1", receiveBody(ctx, t, stream))

	require.Never(t, func() bool { return streamsHeld(p) != 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"the server is still answering")

	close(proceed)
	assert.Equal(t, "2", receiveBody(ctx, t, stream))
	assert.Equal(t, "3", receiveBody(ctx, t, stream))
	_, err = stream.ReceiveMessage(ctx)
	assert.ErrorIs(t, err, io.EOF)
	assert.Eventually(t, func() bool { return streamsHeld(p) == 0 }, 5*time.Second, 10*time.Millisecond,
		"the server has ended the call")
}

// A read ahead is part of the RPC: when the caller's context ends the RPC, the
// slot is given back, and the read ahead ends too (the package's goleak check
// fails the run if it does not). The caller that comes back for the next
// message is told how the call ended.
func TestStreamCancelledWhileItIsReadAheadGivesBackItsStreamSlot(t *testing.T) {
	out := serveStream(t, streamHandlerFunc(func(s *transport.ServerStream) error {
		if _, err := s.ReceiveMessage(s.Context()); err != nil {
			return err
		}
		if err := s.SendMessage(s.Context(), streamMessage("1")); err != nil {
			return err
		}
		<-s.Context().Done()
		return s.Context().Err()
	}))
	p := peerOf(t, out)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, err := out.CallStream(ctx, rawStreamRequest())
	require.NoError(t, err)
	require.NoError(t, stream.SendMessage(ctx, streamMessage("request")))
	require.NoError(t, stream.Close(ctx))
	assert.Equal(t, "1", receiveBody(ctx, t, stream))
	require.EqualValues(t, 1, streamsHeld(p))

	cancel()

	assert.Eventually(t, func() bool { return streamsHeld(p) == 0 }, 5*time.Second, 10*time.Millisecond)
	_, err = stream.ReceiveMessage(context.Background())
	assert.True(t, yarpcerrors.IsCancelled(err), "got %v", err)
}

// recvScript scripts the reads of a grpc.ClientStream: the nth read waits for
// gates[n] to be closed, if there is one, and returns results[n], or io.EOF
// when there are no more. It counts the reads, and those in flight at once.
type recvScript struct {
	results []recvResult
	gates   map[int]chan struct{}

	mu          sync.Mutex
	reads       int
	inFlight    int
	maxInFlight int
}

func messages(bodies ...string) []recvResult {
	results := make([]recvResult, len(bodies))
	for i, body := range bodies {
		results[i] = recvResult{msg: []byte(body)}
	}
	return results
}

func (s *recvScript) recvMsg(m any) error {
	s.mu.Lock()
	n := s.reads
	s.reads++
	s.inFlight++
	s.maxInFlight = max(s.maxInFlight, s.inFlight)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()

	if gate := s.gates[n]; gate != nil {
		<-gate
	}
	if n >= len(s.results) {
		return io.EOF
	}
	*(m.(*[]byte)) = s.results[n].msg
	return s.results[n].err
}

func (s *recvScript) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func (s *recvScript) mostInFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxInFlight
}

func scriptedClientStream(s *recvScript) *clientStream {
	cs, _ := newTestClientStream(&mockGRPCClientStream{recvMsgFunc: s.recvMsg})
	return cs
}

type received struct {
	body string
	err  error
}

// receiveAsync receives a message from cs in the background, and returns the
// channel its outcome is sent on.
func receiveAsync(cs *clientStream) <-chan received {
	c := make(chan received, 1)
	go func() {
		msg, err := cs.ReceiveMessage(context.Background())
		if err != nil {
			c <- received{err: err}
			return
		}
		body, err := io.ReadAll(msg.Body)
		c <- received{body: string(body), err: err}
	}()
	return c
}

func outcome(t *testing.T, c <-chan received) received {
	t.Helper()
	select {
	case r := <-c:
		return r
	case <-time.After(5 * time.Second):
		require.FailNow(t, "ReceiveMessage did not return")
		return received{}
	}
}

func receiveFrom(t *testing.T, cs *clientStream) received {
	t.Helper()
	return outcome(t, receiveAsync(cs))
}

// A bidirectional call may take its time answering, or never answer, and what
// it is not asked for must not be read from it: nothing is read ahead until the
// caller has half-closed the stream.
func TestClientStreamDoesNotReadAheadBeforeItIsHalfClosed(t *testing.T) {
	script := &recvScript{results: messages("a", "b")}
	cs := scriptedClientStream(script)

	assert.Equal(t, "a", receiveFrom(t, cs).body)
	assert.Never(t, func() bool { return script.count() > 1 }, 100*time.Millisecond, 5*time.Millisecond,
		"the stream is open for sending")

	require.NoError(t, cs.Close(context.Background()))
	assert.Equal(t, "b", receiveFrom(t, cs).body)
	assert.Eventually(t, func() bool { return script.count() == 3 }, 5*time.Second, 5*time.Millisecond,
		"the stream is half-closed")
}

// The read ahead is for the caller that reads one response and stops. A caller
// that reads on finds the end of the stream itself, and is not made to wait for
// a goroutine to hand it each of its messages, so the stream reads ahead once.
func TestClientStreamReadsAheadOnce(t *testing.T) {
	script := &recvScript{results: messages("a", "b", "c")}
	cs := scriptedClientStream(script)
	require.NoError(t, cs.Close(context.Background()))

	assert.Equal(t, "a", receiveFrom(t, cs).body)
	assert.Eventually(t, func() bool { return script.count() == 2 }, 5*time.Second, 5*time.Millisecond,
		"b is read ahead")
	assert.Never(t, func() bool { return script.count() > 2 }, 100*time.Millisecond, 5*time.Millisecond,
		"and nothing beyond it")

	assert.Equal(t, "b", receiveFrom(t, cs).body)
	assert.Never(t, func() bool { return script.count() > 2 }, 100*time.Millisecond, 5*time.Millisecond,
		"b is not followed by another read ahead")

	assert.Equal(t, "c", receiveFrom(t, cs).body)
	assert.ErrorIs(t, receiveFrom(t, cs).err, io.EOF)
	assert.ErrorIs(t, receiveFrom(t, cs).err, io.EOF, "an ended stream says so again")
	assert.Equal(t, 5, script.count(), "every read after the first two was the caller's")
}

// grpc-go does not allow a stream to be read from two goroutines at once, so a
// receive that finds a read ahead in flight waits for it.
func TestClientStreamHasOneReadInFlightAtATime(t *testing.T) {
	release := make(chan struct{})
	script := &recvScript{
		results: messages("a", "b"),
		gates:   map[int]chan struct{}{1: release},
	}
	cs := scriptedClientStream(script)
	require.NoError(t, cs.Close(context.Background()))

	assert.Equal(t, "a", receiveFrom(t, cs).body)
	require.Eventually(t, func() bool { return script.count() == 2 }, 5*time.Second, 5*time.Millisecond,
		"the read ahead is waiting for its message")

	next := receiveAsync(cs)
	assert.Never(t, func() bool { return script.count() > 2 }, 100*time.Millisecond, 5*time.Millisecond,
		"the receive waits for the read ahead, it does not read as well")
	select {
	case r := <-next:
		require.FailNow(t, "the receive returned before the read ahead did", "%v", r)
	default:
	}

	close(release)
	assert.Equal(t, "b", outcome(t, next).body)
	assert.Equal(t, 1, script.mostInFlight())
}

// The stream may be half-closed by one goroutine while another is receiving.
func TestClientStreamHalfClosedWhileReceivingReadsAhead(t *testing.T) {
	release := make(chan struct{})
	script := &recvScript{
		results: messages("a", "b"),
		gates:   map[int]chan struct{}{0: release},
	}
	cs := scriptedClientStream(script)

	first := receiveAsync(cs)
	require.Eventually(t, func() bool { return script.count() == 1 }, 5*time.Second, 5*time.Millisecond,
		"the receive is waiting for its message")
	require.NoError(t, cs.Close(context.Background()))
	close(release)

	assert.Equal(t, "a", outcome(t, first).body)
	assert.Eventually(t, func() bool { return script.count() == 2 }, 5*time.Second, 5*time.Millisecond,
		"b is read ahead")
	assert.Equal(t, "b", receiveFrom(t, cs).body)
	assert.Equal(t, 1, script.mostInFlight())
}

func TestClientStreamReturnsTheErrorOfAReadAhead(t *testing.T) {
	script := &recvScript{results: []recvResult{
		{msg: []byte("a")},
		{err: status.Error(codes.Aborted, "server aborted")},
	}}
	cs := scriptedClientStream(script)
	require.NoError(t, cs.Close(context.Background()))

	assert.Equal(t, "a", receiveFrom(t, cs).body)
	err := receiveFrom(t, cs).err
	require.Error(t, err)
	assert.True(t, yarpcerrors.IsAborted(err), "got %v", err)
	assert.Never(t, func() bool { return script.count() > 2 }, 100*time.Millisecond, 5*time.Millisecond,
		"nothing is read ahead of an error")
}

// A stream whose first message after the half-close is an error has ended, and
// is not read from again.
func TestClientStreamDoesNotReadAheadOfAnError(t *testing.T) {
	script := &recvScript{results: []recvResult{{err: status.Error(codes.Aborted, "server aborted")}}}
	cs := scriptedClientStream(script)
	require.NoError(t, cs.Close(context.Background()))

	err := receiveFrom(t, cs).err
	require.Error(t, err)
	assert.True(t, yarpcerrors.IsAborted(err), "got %v", err)
	assert.Never(t, func() bool { return script.count() > 1 }, 100*time.Millisecond, 5*time.Millisecond,
		"nothing is read ahead of an error")
}
