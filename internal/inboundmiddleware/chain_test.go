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

package inboundmiddleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/middleware"
	"go.uber.org/yarpc/api/transport"
	"go.uber.org/yarpc/api/transport/transporttest"
	"go.uber.org/yarpc/internal/testtime"
)

type countInboundMiddleware struct{ Count int }

func (c *countInboundMiddleware) Handle(
	ctx context.Context, req *transport.Request, resw transport.ResponseWriter, h transport.UnaryHandler) error {
	c.Count++
	return h.Handle(ctx, req, resw)
}

func (c *countInboundMiddleware) HandleOneway(ctx context.Context, req *transport.Request, h transport.OnewayHandler) error {
	c.Count++
	return h.HandleOneway(ctx, req)
}

func (c *countInboundMiddleware) HandleStream(s *transport.ServerStream, h transport.StreamHandler) error {
	c.Count++
	return h.HandleStream(s)
}

var retryUnaryInbound middleware.UnaryInboundFunc = func(
	ctx context.Context, req *transport.Request, resw transport.ResponseWriter, h transport.UnaryHandler) error {
	if err := h.Handle(ctx, req, resw); err != nil {
		return h.Handle(ctx, req, resw)
	}
	return nil
}

func TestUnaryChain(t *testing.T) {
	before := &countInboundMiddleware{}
	after := &countInboundMiddleware{}

	tests := []struct {
		desc string
		mw   middleware.UnaryInbound
		bind func(transport.UnaryHandler, middleware.UnaryInbound) transport.UnaryHandler
	}{
		{"flat chain", UnaryChain(before, retryUnaryInbound, after, nil), middleware.ApplyUnaryInbound},
		{"nested chain", UnaryChain(before, UnaryChain(retryUnaryInbound, nil, after)), middleware.ApplyUnaryInbound},
		{"bound chain", UnaryChain(before, UnaryChain(retryUnaryInbound, nil, after)), BindUnary},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			before.Count, after.Count = 0, 0
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			ctx, cancel := context.WithTimeout(context.Background(), testtime.Second)
			defer cancel()

			req := &transport.Request{
				Caller:    "somecaller",
				Service:   "someservice",
				Encoding:  transport.Encoding("raw"),
				Procedure: "hello",
				Body:      bytes.NewReader([]byte{1, 2, 3}),
			}
			resw := new(transporttest.FakeResponseWriter)
			h := transporttest.NewMockUnaryHandler(mockCtrl)
			h.EXPECT().Handle(ctx, req, resw).After(
				h.EXPECT().Handle(ctx, req, resw).Return(errors.New("great sadness")),
			).Return(nil)

			err := tt.bind(h, tt.mw).Handle(ctx, req, resw)

			assert.NoError(t, err, "expected success")
			assert.Equal(t, 1, before.Count, "expected outer inbound middleware to be called once")
			assert.Equal(t, 2, after.Count, "expected inner inbound middleware to be called twice")
		})
	}
}

type nopUnaryHandler struct{}

func (nopUnaryHandler) Handle(context.Context, *transport.Request, transport.ResponseWriter) error {
	return nil
}

func TestBindUnaryHandlerVisibility(t *testing.T) {
	// A handler may implement both interfaces, as the JSON handler does.
	h := struct {
		nopUnaryHandler
		transport.OnewayHandler
	}{}
	check := middleware.UnaryInboundFunc(func(ctx context.Context, req *transport.Request, w transport.ResponseWriter, next transport.UnaryHandler) error {
		_, visible := next.(transport.OnewayHandler)
		assert.False(t, visible)
		return next.Handle(ctx, req, w)
	})
	bound := BindUnary(h, UnaryChain(middleware.NopUnaryInbound, check))
	require.NoError(t, bound.Handle(context.Background(), &transport.Request{}, nil))
}

func TestBindUnaryConcurrentReuse(t *testing.T) {
	denied := errors.New("denied")
	gate := middleware.UnaryInboundFunc(func(ctx context.Context, req *transport.Request, w transport.ResponseWriter, next transport.UnaryHandler) error {
		if req.Caller == "blocked" {
			return denied
		}
		return next.Handle(ctx, req, w)
	})
	bound := BindUnary(nopUnaryHandler{}, UnaryChain(middleware.NopUnaryInbound, gate))
	for _, caller := range []string{"allowed", "blocked"} {
		t.Run(caller, func(t *testing.T) {
			t.Parallel()
			err := bound.Handle(context.Background(), &transport.Request{Caller: caller}, nil)
			if caller == "blocked" {
				assert.ErrorIs(t, err, denied)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func BenchmarkBindUnary(b *testing.B) {
	for _, n := range []int{0, 1, 4, 8} {
		layers := make([]middleware.UnaryInbound, n)
		for i := range layers {
			layers[i] = middleware.NopUnaryInbound
		}
		chain := UnaryChain(layers...)
		for _, tc := range []struct {
			name string
			h    transport.UnaryHandler
		}{
			{"dynamic", middleware.ApplyUnaryInbound(nopUnaryHandler{}, chain)},
			{"bound", BindUnary(nopUnaryHandler{}, chain)},
		} {
			b.Run(fmt.Sprintf("%d/%s", n, tc.name), func(b *testing.B) {
				ctx, req := context.Background(), &transport.Request{}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if err := tc.h.Handle(ctx, req, nil); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

var retryOnewayInbound middleware.OnewayInboundFunc = func(
	ctx context.Context, req *transport.Request, h transport.OnewayHandler) error {
	if err := h.HandleOneway(ctx, req); err != nil {
		return h.HandleOneway(ctx, req)
	}
	return nil
}

func TestOnewayChain(t *testing.T) {
	before := &countInboundMiddleware{}
	after := &countInboundMiddleware{}

	tests := []struct {
		desc string
		mw   middleware.OnewayInbound
	}{
		{"flat chain", OnewayChain(before, retryOnewayInbound, after, nil)},
		{"nested chain", OnewayChain(before, OnewayChain(retryOnewayInbound, nil, after))},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			before.Count, after.Count = 0, 0
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			ctx, cancel := context.WithTimeout(context.Background(), testtime.Second)
			defer cancel()

			req := &transport.Request{
				Caller:    "somecaller",
				Service:   "someservice",
				Encoding:  transport.Encoding("raw"),
				Procedure: "hello",
				Body:      bytes.NewReader([]byte{1, 2, 3}),
			}
			h := transporttest.NewMockOnewayHandler(mockCtrl)
			h.EXPECT().HandleOneway(ctx, req).After(
				h.EXPECT().HandleOneway(ctx, req).Return(errors.New("great sadness")),
			).Return(nil)

			err := middleware.ApplyOnewayInbound(h, tt.mw).HandleOneway(ctx, req)

			assert.NoError(t, err, "expected success")
			assert.Equal(t, 1, before.Count, "expected outer inbound middleware to be called once")
			assert.Equal(t, 2, after.Count, "expected inner inbound middleware to be called twice")
		})
	}
}

var retryStreamInbound middleware.StreamInboundFunc = func(
	s *transport.ServerStream, h transport.StreamHandler) error {
	if err := h.HandleStream(s); err != nil {
		return h.HandleStream(s)
	}
	return nil
}

func TestStreamChain(t *testing.T) {
	before := &countInboundMiddleware{}
	after := &countInboundMiddleware{}

	tests := []struct {
		desc string
		mw   middleware.StreamInbound
	}{
		{"flat chain", StreamChain(before, retryStreamInbound, after, nil)},
		{"nested chain", StreamChain(before, StreamChain(retryStreamInbound, nil, after))},
		{"single chain", StreamChain(StreamChain(before), retryStreamInbound, StreamChain(after), StreamChain())},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			before.Count, after.Count = 0, 0
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			s, err := transport.NewServerStream(transporttest.NewMockStream(mockCtrl))
			require.NoError(t, err)

			h := transporttest.NewMockStreamHandler(mockCtrl)
			h.EXPECT().HandleStream(s).After(
				h.EXPECT().HandleStream(s).Return(errors.New("great sadness")),
			).Return(nil)

			err = middleware.ApplyStreamInbound(h, tt.mw).HandleStream(s)

			assert.NoError(t, err, "expected success")
			assert.Equal(t, 1, before.Count, "expected outer inbound middleware to be called once")
			assert.Equal(t, 2, after.Count, "expected inner inbound middleware to be called twice")
		})
	}
}
