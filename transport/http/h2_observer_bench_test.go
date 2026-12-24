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
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

// Replay the same bytes and Read boundaries without TCP scheduling noise.
type frameReplayConn struct {
	net.Conn
	r bytes.Reader
}

func (c *frameReplayConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func BenchmarkH2FrameRead(b *testing.B) {
	for _, size := range []int{1024, 16384} {
		var wire bytes.Buffer
		fr := http2.NewFramer(&wire, nil)
		require.NoError(b, fr.WriteSettings())
		require.NoError(b, fr.WriteData(1, false, make([]byte, size)))
		frame := wire.Bytes()[9:]
		for _, fragmented := range []bool{false, true} {
			for _, observe := range []bool{false, true} {
				b.Run(fmt.Sprintf("bytes=%d/fragmented=%t/observer=%t", size, fragmented, observe), func(b *testing.B) {
					c := new(frameReplayConn)
					var reader net.Conn = c
					if observe {
						_, reader = newH2FrameObserver(c)
					}
					buf := make([]byte, len(frame))
					c.r.Reset(wire.Bytes()[:9])
					_, err := io.ReadFull(reader, buf[:9])
					require.NoError(b, err)
					chunks := [][]byte{buf}
					if fragmented {
						// Split the 9-byte header twice and the payload once.
						chunks = [][]byte{buf[:2], buf[2:7], buf[7:512], buf[512:]}
					}
					b.SetBytes(int64(len(frame)))
					b.ReportAllocs()
					for b.Loop() {
						c.r.Reset(frame)
						for _, chunk := range chunks {
							if n, err := reader.Read(chunk); n != len(chunk) || err != nil {
								b.Fatalf("read %d of %d: %v", n, len(chunk), err)
							}
						}
					}
				})
			}
		}
	}
}

// Use the real peer and pool, including dialH2Conn, rather than http2.Transport.
func BenchmarkH2PeerResponse(b *testing.B) {
	for _, size := range []int{0, 1024, 16384, 1 << 20} {
		b.Run(fmt.Sprintf("bytes=%d", size), func(b *testing.B) {
			benchmarkH2PeerTraffic(b, size, false)
		})
	}
}

// Each parallel worker retires a connection with a response body outstanding,
// makes a request on its replacement, then drains the old body and waits for
// cleanup. Explicit retirement works even in a control build without GOAWAY
// observation and isolates pool churn from the retry backoff timer.
func BenchmarkH2PeerReplacement(b *testing.B) {
	benchmarkH2PeerTraffic(b, 1024, true)
}

func benchmarkH2PeerTraffic(b *testing.B, size int, replace bool) {
	payload := make([]byte, size)
	var accepted atomic.Int64
	server := newH2CServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}), func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	})
	defer server.Close()
	tr := NewTransport()
	require.NoError(b, tr.Start())
	defer func() { require.NoError(b, tr.Stop()) }()
	addr := strings.TrimPrefix(server.URL, "http://")
	request := func(p *httpPeer) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := (&h2PeerSender{peer: p}).Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
			resp.Body.Close()
			return nil, fmt.Errorf("unexpected response: %s %s", resp.Proto, resp.Status)
		}
		return resp.Body, nil
	}
	drain := func(body io.ReadCloser) error {
		n, err := io.Copy(io.Discard, body)
		closeErr := body.Close()
		if err != nil || n != int64(size) {
			return fmt.Errorf("read %d of %d: %v", n, size, err)
		}
		return closeErr
	}
	b.ReportAllocs()
	if !replace {
		p := newPeer(addr, tr)
		defer func() {
			p.Release()
			if pool := p.loadH2Pool(); pool != nil {
				pool.Wait()
			}
		}()
		body, err := request(p)
		require.NoError(b, err)
		require.NoError(b, drain(body))
		b.SetBytes(int64(size))
		for b.Loop() {
			body, err := request(p)
			if err != nil {
				b.Fatal(err)
			}
			if err := drain(body); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(accepted.Load()), "conns")
		return
	}
	var workers atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		workers.Add(1)
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		p := newPeer(addr, tr)
		pool, err := p.h2PoolForUse()
		if err != nil {
			b.Error(err)
			return
		}
		defer pool.Wait()
		defer p.Release()
		for pb.Next() {
			w, err := pool.AcquireConn(b.Context())
			if err != nil {
				b.Error(err)
				return
			}
			old, err := request(p)
			if err != nil {
				b.Error(err)
				return
			}
			if w.StreamCount() != 1 || !pool.Retire(w, errH2ConnClosed) {
				old.Close()
				b.Error("expected one active stream on the retiring connection")
				return
			}
			fresh, err := request(p)
			if err == nil {
				err = drain(fresh)
			}
			if oldErr := drain(old); err != nil || oldErr != nil {
				b.Errorf("replacement: %v; retiring: %v", err, oldErr)
				return
			}
			timer.Reset(5 * time.Second)
			select {
			case <-w.StoppedC:
			case <-timer.C:
				b.Error("connection did not retire")
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(workers.Load()), "workers")
	b.ReportMetric(float64(accepted.Load())/float64(b.N), "dials/op")
}
