// Copyright (c) 2026 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons whom the Software is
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
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/transport/internal/connpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

// Helpers for the tests that run a real Outbound against a loopback gRPC
// server.

var loopbackPayload = []byte("0123456789abcdef0123456789abcdef")

const (
	// loopbackServerMaxStreams is the stream limit the server advertises. It
	// matches the default MaxConcurrentStreams the client pool assumes, so one
	// connection really does carry about that much.
	loopbackServerMaxStreams = 100
	loopbackCallTimeout      = 10 * time.Second
)

// loopbackServer is a gRPC server that answers every call with a short payload
// after a delay the test can change while it runs.
type loopbackServer struct {
	addr  string
	delay atomic.Int64 // nanoseconds
}

func startLoopbackServer(tb testing.TB) *loopbackServer {
	tb.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)

	s := &loopbackServer{addr: listener.Addr().String()}
	server := grpc.NewServer(
		grpc.ForceServerCodecV2(customCodec{}),
		grpc.MaxConcurrentStreams(loopbackServerMaxStreams),
		grpc.UnknownServiceHandler(s.handle),
	)
	go func() { _ = server.Serve(listener) }()
	tb.Cleanup(server.Stop)
	return s
}

func (s *loopbackServer) handle(_ any, stream grpc.ServerStream) error {
	var in []byte
	if err := stream.RecvMsg(&in); err != nil {
		return err
	}
	if d := time.Duration(s.delay.Load()); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	return stream.SendMsg(loopbackPayload)
}

// loopbackClient is a started Outbound with a single peer.
type loopbackClient struct {
	tr  *Transport
	out *Outbound
}

func (c *loopbackClient) close() {
	_ = c.out.Stop()
	_ = c.tr.Stop()
}

func (c *loopbackClient) call() error {
	ctx, cancel := context.WithTimeout(context.Background(), loopbackCallTimeout)
	defer cancel()
	res, err := c.out.Call(ctx, &transport.Request{
		Caller:    "test",
		Service:   "test",
		Encoding:  raw.Encoding,
		Procedure: "echo",
		Body:      bytes.NewReader(loopbackPayload),
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return err
}

// pool returns the client's connection pool.
func (c *loopbackClient) pool() *connpool.Pool[*grpc.ClientConn] {
	c.tr.lock.Lock()
	defer c.tr.lock.Unlock()
	for _, p := range c.tr.peers {
		return p.pool
	}
	return nil
}

// readyConns returns how many of the pool's connections are ready.
func (c *loopbackClient) readyConns() int {
	ready := 0
	for _, w := range c.pool().LoadConns() {
		if w.Conn.GetState() == connectivity.Ready {
			ready++
		}
	}
	return ready
}

// waitReady blocks until n of the pool's connections are ready.
func (c *loopbackClient) waitReady(tb testing.TB, n int) {
	tb.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c.readyConns() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	tb.Fatalf("pool did not get %d ready connections", n)
}
