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
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

func TestH2ConnDeathsNilRegistryIsInert(t *testing.T) {
	var d *h2ConnDeaths

	assert.Nil(t, d.watch(nil), "a transport built without a registry never hears of a death")
	assert.NotPanics(t, func() {
		d.forget(nil)
		d.MarkDead(nil)
	})
	cc, err := d.GetClientConn(nil, "")
	assert.Nil(t, cc)
	assert.ErrorIs(t, err, http2.ErrNoCachedConn)
}

func TestTransportExposesItsH2ConnDeaths(t *testing.T) {
	assert.NotNil(t, NewTransport().h2ConnDeaths(), "the h2Transport reports to a registry")
	assert.Nil(t, (&Transport{}).h2ConnDeaths(), "a transport without an h2Transport has none")
}

func TestH2ConnDeathsNeverHandsOutAConnection(t *testing.T) {
	cc, err := (&h2ConnDeaths{}).GetClientConn(nil, "example.com:80")

	assert.Nil(t, cc)
	assert.ErrorIs(t, err, http2.ErrNoCachedConn, "x/net must dial rather than reuse: the peers' pools own the connections")
}

// dialRaw dials a connection to s through tr, as a peer's pool does.
func dialRaw(t *testing.T, tr *Transport, s *rawH2Server) *h2ClientConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cc, err := tr.dialH2Conn(ctx, s.addr())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func startedTransport(t *testing.T, opts ...TransportOption) *Transport {
	t.Helper()
	tr := NewTransport(opts...)
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	return tr
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// The watchers rely on golang.org/x/net/http2 telling its ConnPool when a
// connection dies. These tests pin that for the two ways a connection can die
// that nothing else would report in time, so that a version of x/net that
// stops doing it is noticed here.
func TestH2ConnDeathsReportsGoAway(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	cc := dialRaw(t, tr, s)
	deaths := tr.h2ConnDeaths()
	dead := deaths.watch(cc)
	t.Cleanup(func() { deaths.forget(cc) })
	require.False(t, isClosed(dead), "a connection that is working is not dead")

	// A GOAWAY while idle: the connection takes no new requests.
	require.NoError(t, s.conn(t, 0).goAway(0))

	select {
	case <-dead:
	case <-time.After(5 * time.Second):
		t.Fatal("the GOAWAY was not reported")
	}
	// x/net reports the GOAWAY, and only then records it in the connection's
	// state.
	require.Eventually(t, func() bool { return cc.State().Closing }, 5*time.Second, time.Millisecond)
}

func TestH2ConnDeathsReportsABrokenConnection(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	cc := dialRaw(t, tr, s)
	deaths := tr.h2ConnDeaths()
	dead := deaths.watch(cc)
	t.Cleanup(func() { deaths.forget(cc) })
	require.False(t, isClosed(dead))

	s.conn(t, 0).close()

	select {
	case <-dead:
	case <-time.After(5 * time.Second):
		t.Fatal("the broken connection was not reported")
	}
}

// A connection that died before it was watched is dead as soon as it is.
func TestH2ConnDeathsWatchOfAConnectionThatIsAlreadyClosed(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	cc := dialRaw(t, tr, s)
	require.NoError(t, cc.Close())
	require.True(t, cc.State().Closed)

	dead := tr.h2ConnDeaths().watch(cc)

	assert.True(t, isClosed(dead))
}

func TestH2ConnDeathsWatchOfAConnectionThatIsAlreadyGoingAway(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	cc := dialRaw(t, tr, s)
	require.NoError(t, s.conn(t, 0).goAway(0))
	require.Eventually(t, func() bool { return cc.State().Closing }, 5*time.Second, time.Millisecond)

	dead := tr.h2ConnDeaths().watch(cc)

	assert.True(t, isClosed(dead))
}

func TestH2ConnDeathsMarkDead(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	deaths := tr.h2ConnDeaths()
	cc := dialRaw(t, tr, s)

	t.Run("a connection nobody watches is ignored", func(t *testing.T) {
		assert.NotPanics(t, func() { deaths.MarkDead(cc.ClientConn) })
	})

	t.Run("it is reported once, however often it is marked", func(t *testing.T) {
		dead := deaths.watch(cc)
		require.False(t, isClosed(dead))

		assert.NotPanics(t, func() {
			deaths.MarkDead(cc.ClientConn)
			deaths.MarkDead(cc.ClientConn)
		})

		assert.True(t, isClosed(dead))
		_, tracked := deaths.conns.Load(cc.ClientConn)
		assert.False(t, tracked, "a connection that is dead is not tracked any more")
	})
}

func TestH2ConnDeathsForgetStopsTracking(t *testing.T) {
	s := newRawH2Server(t)
	tr := startedTransport(t)
	deaths := tr.h2ConnDeaths()
	cc := dialRaw(t, tr, s)
	dead := deaths.watch(cc)

	deaths.forget(cc)
	deaths.MarkDead(cc.ClientConn)

	_, tracked := deaths.conns.Load(cc.ClientConn)
	assert.False(t, tracked)
	assert.False(t, isClosed(dead), "a connection that is no longer watched is not reported")
}

func TestH2FrameObserverSettingsAndGoAway(t *testing.T) {
	t.Run("GOAWAY bytes in DATA are not a connection event", func(t *testing.T) {
		var wire, payload bytes.Buffer
		require.NoError(t, http2.NewFramer(&payload, nil).WriteGoAway(1, http2.ErrCodeNo, nil))
		fr := http2.NewFramer(&wire, nil)
		require.NoError(t, fr.WriteSettings())
		require.NoError(t, fr.WriteData(1, false, payload.Bytes()))
		obs, _ := newH2FrameObserver(nil)
		obs.observe(wire.Bytes())
		require.True(t, obs.hasSeenSettings())
		require.False(t, obs.gotGoAway())
		obs.observe(payload.Bytes())
		require.True(t, obs.gotGoAway())
	})

	t.Run("settings with payload then goaway across fragmented reads", func(t *testing.T) {
		var wire bytes.Buffer
		fr := http2.NewFramer(&wire, nil)
		require.NoError(t, fr.WriteSettings(http2.Setting{ID: http2.SettingMaxConcurrentStreams, Val: 100}))
		require.NoError(t, fr.WritePing(false, [8]byte{1, 2, 3, 4, 5, 6, 7, 8}))
		require.NoError(t, fr.WriteGoAway(1, http2.ErrCodeNo, []byte("bye")))

		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
		obs, wrapped := newH2FrameObserver(c1)
		var goAwayCalls atomic.Int32
		obs.setOnGoAway(func() { goAwayCalls.Add(1) })

		go func() {
			// Drip 2 bytes at a time to exercise header and payload boundaries.
			raw := wire.Bytes()
			for i := 0; i < len(raw); i += 2 {
				end := i + 2
				if end > len(raw) {
					end = len(raw)
				}
				_, _ = c2.Write(raw[i:end])
			}
			_ = c2.Close()
		}()

		got, err := io.ReadAll(wrapped)
		require.NoError(t, err)
		assert.Equal(t, wire.Bytes(), got)
		assert.True(t, obs.hasSeenSettings())
		assert.True(t, obs.gotGoAway())
		assert.Equal(t, int32(1), goAwayCalls.Load())
	})

	t.Run("empty settings marks seenSettings immediately", func(t *testing.T) {
		var wire bytes.Buffer
		fr := http2.NewFramer(&wire, nil)
		require.NoError(t, fr.WriteSettings())
		require.NoError(t, fr.WriteGoAway(0, http2.ErrCodeNo, nil))

		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
		obs, wrapped := newH2FrameObserver(c1)
		go func() {
			_, _ = c2.Write(wire.Bytes())
			_ = c2.Close()
		}()

		_, err := io.ReadAll(wrapped)
		require.NoError(t, err)
		assert.True(t, obs.hasSeenSettings())
		assert.True(t, obs.gotGoAway())
		// Registering after GOAWAY fires immediately.
		called := false
		obs.setOnGoAway(func() { called = true })
		assert.True(t, called)
	})

	t.Run("non-HTTP/2 peer never sets seenSettings or goAway", func(t *testing.T) {
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
		obs, wrapped := newH2FrameObserver(c1)
		go func() {
			_, _ = c2.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			_ = c2.Close()
		}()

		_, err := io.ReadAll(wrapped)
		require.NoError(t, err)
		assert.False(t, obs.hasSeenSettings())
		assert.False(t, obs.gotGoAway())
	})

	t.Run("TLS connection preserves ConnectionState", func(t *testing.T) {
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
		tlsConn := tls.Client(c1, &tls.Config{ServerName: "example.com", InsecureSkipVerify: true})
		_, wrapped := newH2FrameObserver(tlsConn)
		cs, ok := wrapped.(connectionStater)
		require.True(t, ok, "TLS conn wrapper must forward ConnectionState")
		assert.Equal(t, tlsConn.ConnectionState().ServerName, cs.ConnectionState().ServerName)
		assert.Equal(t, tlsConn.ConnectionState().HandshakeComplete, cs.ConnectionState().HandshakeComplete)
	})
}
