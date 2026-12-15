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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/peer"
	"go.uber.org/yarpc/transport/internal/connpool"
)

// A connection the pool takes back into service does not change state, so
// nothing but the pool can tell the peer that it can serve again.
func TestNewPeerRecomputesStatusWhenThePoolReactivatesAConnection(t *testing.T) {
	p, err := NewTransport().newPeer(startEmptyServer(t), emptyDialOpts)
	require.NoError(t, err)
	t.Cleanup(func() {
		p.stop()
		p.wait()
	})
	conns := p.pool.LoadConns()
	require.Len(t, conns, 1)
	require.Eventually(t, func() bool { return p.Peer.Status().ConnectionStatus == peer.Available },
		5*time.Second, time.Millisecond)

	// While the connection is draining the peer has nothing to send on, and
	// any other connection's change of state recomputes the status.
	require.True(t, conns[0].TransitionState(connpool.StateActive, connpool.StateDraining))
	p.recomputeConnectionStatus()
	require.Equal(t, peer.Unavailable, p.Peer.Status().ConnectionStatus)

	require.True(t, p.pool.ReactivateIdleConn())

	assert.Equal(t, peer.Available, p.Peer.Status().ConnectionStatus,
		"the reactivated connection is ready, and nothing else would say so")
}
