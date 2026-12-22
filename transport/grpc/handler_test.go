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
	"io"
	"net"
	"testing"
	"time"

	"github.com/opentracing/opentracing-go/ext"
	"github.com/opentracing/opentracing-go/mocktracer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/encoding/raw"
	"go.uber.org/yarpc/yarpcerrors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestInvalidStreamContext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tran := NewTransport()
	i := tran.NewInbound(listener)

	h := handler{i: i}

	_, _, err = h.getBasicTransportRequest(context.Background(), "serv/proc")

	require.Contains(t, err.Error(), "cannot get metadata from ctx:")
	require.Contains(t, err.Error(), "code:internal")
}

func TestInvalidStreamMethod(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tran := NewTransport()
	i := tran.NewInbound(listener)

	h := handler{i: i}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.MD{})

	_, _, err = h.getBasicTransportRequest(ctx, "invalidMethod!")

	require.Contains(t, err.Error(), errInvalidGRPCMethod.Error())
}

func TestInvalidStreamRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tran := NewTransport()
	i := tran.NewInbound(listener)

	h := handler{i: i}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.MD{})

	_, _, err = h.getBasicTransportRequest(ctx, "service/proc")

	require.Contains(t, err.Error(), "code:invalid-argument")
	require.Contains(t, err.Error(), "missing service name, caller name, encoding")
}

func TestInvalidStreamEmptyHeader(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tran := NewTransport()
	i := tran.NewInbound(listener)

	h := handler{i: i}
	md := metadata.MD{
		CallerHeader:   []string{},
		ServiceHeader:  []string{"test"},
		EncodingHeader: []string{"raw"},
	}
	ctx := metadata.NewIncomingContext(context.Background(), md)

	_, _, err = h.getBasicTransportRequest(ctx, "service/proc")

	require.Contains(t, err.Error(), "code:invalid-argument")
	require.Contains(t, err.Error(), "missing caller name")
}

func TestInvalidStreamMultipleHeaders(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	tran := NewTransport()
	i := tran.NewInbound(listener)

	h := handler{i: i}
	md := metadata.MD{
		CallerHeader: []string{"caller1", "caller2"},
	}
	ctx := metadata.NewIncomingContext(context.Background(), md)

	_, _, err = h.getBasicTransportRequest(ctx, "service/proc")

	require.Contains(t, err.Error(), "code:invalid-argument")
	require.Contains(t, err.Error(), "header has more than one value: rpc-caller:[caller1 caller2]")
}

func TestHandlerExtractsParentSpanFromMetadata(t *testing.T) {
	tracer := mocktracer.New()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tran := NewTransport(Tracer(tracer))

	server := yarpc.NewDispatcher(yarpc.Config{
		Name:     "server",
		Inbounds: yarpc.Inbounds{tran.NewInbound(listener)},
	})
	server.Register(raw.Procedure("echo", func(_ context.Context, body []byte) ([]byte, error) {
		return body, nil
	}))
	server.Register([]transport.Procedure{{
		Name:        "stream",
		HandlerSpec: transport.NewStreamHandlerSpec(nopStreamHandler{}),
		Encoding:    raw.Encoding,
	}})
	require.NoError(t, server.Start())
	defer server.Stop()

	outbound := tran.NewSingleOutbound(listener.Addr().String())
	client := yarpc.NewDispatcher(yarpc.Config{
		Name:      "client",
		Outbounds: yarpc.Outbounds{"server": {Unary: outbound, Stream: outbound}},
	})
	require.NoError(t, client.Start())
	defer client.Stop()

	tests := []struct {
		name string
		call func(context.Context) error
	}{
		{
			name: "unary",
			call: func(ctx context.Context) error {
				_, err := raw.New(client.ClientConfig("server")).Call(ctx, "echo", []byte("hello"))
				return err
			},
		},
		{
			name: "stream",
			call: func(ctx context.Context) error {
				stream, err := outbound.CallStream(ctx, &transport.StreamRequest{
					Meta: &transport.RequestMeta{
						Caller:    "client",
						Service:   "server",
						Procedure: "stream",
						Encoding:  raw.Encoding,
					},
				})
				if err != nil {
					return err
				}
				if _, err = stream.ReceiveMessage(ctx); err != io.EOF {
					return err
				}
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracer.Reset()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, tt.call(ctx))

			var clientSpan, serverSpan *mocktracer.MockSpan
			for _, span := range tracer.FinishedSpans() {
				switch span.Tag(string(ext.SpanKind)) {
				case ext.SpanKindRPCClientEnum:
					clientSpan = span
				case ext.SpanKindRPCServerEnum:
					serverSpan = span
				}
			}
			require.NotNil(t, clientSpan, "client span")
			require.NotNil(t, serverSpan, "server span")
			assert.Equal(t, clientSpan.SpanContext.TraceID, serverSpan.SpanContext.TraceID)
			assert.Equal(t, clientSpan.SpanContext.SpanID, serverSpan.ParentID)
		})
	}
}

type nopStreamHandler struct{}

func (nopStreamHandler) HandleStream(*transport.ServerStream) error { return nil }

func TestToGRPCError(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		assert.Nil(t, toGRPCError(nil))
	})

	t.Run("gRPC status", func(t *testing.T) {
		grpcSt := status.New(codes.InvalidArgument, "foo").Err()
		assert.Equal(t, grpcSt, toGRPCError(grpcSt), "expected same error given")
	})

	t.Run("yarpcerror", func(t *testing.T) {
		msg := "foo"
		yErr := yarpcerrors.FailedPreconditionErrorf("%s", msg)

		grpcSt, ok := status.FromError(toGRPCError(yErr))
		require.True(t, ok, "expected gRPC error")

		assert.Equal(t, codes.FailedPrecondition, grpcSt.Code(), "code")
		assert.Equal(t, msg, grpcSt.Message(), "message mismatch")
	})
}
