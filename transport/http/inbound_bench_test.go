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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc"
	yarpctls "go.uber.org/yarpc/api/transport/tls"
	"golang.org/x/net/http2"
)

type benchTLSCreds struct {
	cert tls.Certificate
	pool *x509.CertPool
}

func newBenchTLSCreds(b *testing.B) benchTLSCreds {
	b.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(b, err)

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(b, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(b, err)

	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return benchTLSCreds{
		cert: tls.Certificate{
			Certificate: [][]byte{der},
			Leaf:        leaf,
			PrivateKey:  key,
		},
		pool: pool,
	}
}

func (c benchTLSCreds) serverConfig(nextProtos ...string) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{c.cert},
		NextProtos:   append([]string(nil), nextProtos...),
	}
}

func (c benchTLSCreds) clientConfig(nextProtos ...string) *tls.Config {
	return &tls.Config{
		ServerName: "127.0.0.1",
		RootCAs:    c.pool,
		NextProtos: append([]string(nil), nextProtos...),
	}
}

type inboundBenchMode struct {
	name      string
	scheme    string
	wantProto int
	opts      func(creds benchTLSCreds) []InboundOption
	transport func(creds benchTLSCreds) http.RoundTripper
}

func inboundBenchModes() []inboundBenchMode {
	return []inboundBenchMode{
		{
			name:      "h2c",
			scheme:    "http",
			wantProto: 2,
			opts:      func(benchTLSCreds) []InboundOption { return nil },
			transport: func(benchTLSCreds) http.RoundTripper {
				return &http2.Transport{
					AllowHTTP: true,
					DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, network, addr)
					},
				}
			},
		},
		{
			name:      "h2c_idle",
			scheme:    "http",
			wantProto: 2,
			opts: func(benchTLSCreds) []InboundOption {
				return []InboundOption{IdleTimeout(time.Minute)}
			},
			transport: func(benchTLSCreds) http.RoundTripper {
				return &http2.Transport{
					AllowHTTP: true,
					DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, network, addr)
					},
				}
			},
		},
		{
			name:      "tls_alpn",
			scheme:    "https",
			wantProto: 2,
			opts: func(creds benchTLSCreds) []InboundOption {
				return []InboundOption{
					InboundTLSConfiguration(creds.serverConfig("http/1.1", "h2")),
					InboundTLSMode(yarpctls.Enforced),
				}
			},
			transport: func(creds benchTLSCreds) http.RoundTripper {
				return &http2.Transport{TLSClientConfig: creds.clientConfig("h2")}
			},
		},
		{
			name:      "tls_prior_knowledge",
			scheme:    "http",
			wantProto: 2,
			opts: func(creds benchTLSCreds) []InboundOption {
				return []InboundOption{
					InboundTLSConfiguration(creds.serverConfig("http/1.1")),
					InboundTLSMode(yarpctls.Enforced),
				}
			},
			transport: func(creds benchTLSCreds) http.RoundTripper {
				return &http2.Transport{
					AllowHTTP: true,
					DialTLSContext: func(_ context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
						return tls.Dial(network, addr, creds.clientConfig())
					},
				}
			},
		},
		{
			name:      "http1",
			scheme:    "http",
			wantProto: 1,
			opts:      func(benchTLSCreds) []InboundOption { return nil },
			transport: func(benchTLSCreds) http.RoundTripper {
				return &http.Transport{
					MaxIdleConns:        128,
					MaxIdleConnsPerHost: 128,
				}
			},
		},
	}
}

func startBenchInbound(b *testing.B, payload []byte, extraOpts []InboundOption) (string, func()) {
	b.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			b.Error(err)
			return
		}
		if _, err := w.Write(payload); err != nil {
			b.Error(err)
		}
	})

	opts := append([]InboundOption{Mux("/yarpc", mux)}, extraOpts...)
	tr := NewTransport()
	inbound := tr.NewInbound("127.0.0.1:0", opts...)
	dispatcher := yarpc.NewDispatcher(yarpc.Config{
		Name:     "benchsvc",
		Inbounds: yarpc.Inbounds{inbound},
	})
	require.NoError(b, dispatcher.Start())
	return inbound.Addr().String(), func() { _ = dispatcher.Stop() }
}

// BenchmarkInboundRoundTrip measures steady-state warm-connection request
// throughput through a real YARPC HTTP Inbound across cleartext HTTP/2,
// cleartext HTTP/2 with idle close enabled, TLS ALPN HTTP/2, TLS
// prior-knowledge HTTP/2 without ALPN, and HTTP/1.1.
func BenchmarkInboundRoundTrip(b *testing.B) {
	creds := newBenchTLSCreds(b)
	payload := bytes.Repeat([]byte("x"), 1024)

	for _, mode := range inboundBenchModes() {
		b.Run(mode.name, func(b *testing.B) {
			addr, stop := startBenchInbound(b, payload, mode.opts(creds))
			b.Cleanup(stop)

			client := &http.Client{
				Timeout:   10 * time.Second,
				Transport: mode.transport(creds),
			}
			b.Cleanup(client.CloseIdleConnections)

			url := mode.scheme + "://" + addr + "/echo"
			call := func() error {
				res, err := client.Post(url, "application/octet-stream", bytes.NewReader(payload))
				if err != nil {
					return err
				}
				n, readErr := io.Copy(io.Discard, res.Body)
				closeErr := res.Body.Close()
				if readErr != nil {
					return readErr
				}
				if closeErr != nil {
					return closeErr
				}
				if n != int64(len(payload)) || res.StatusCode != http.StatusOK || res.ProtoMajor != mode.wantProto {
					return fmt.Errorf("unexpected response: bytes=%d status=%d proto=%s", n, res.StatusCode, res.Proto)
				}
				return nil
			}

			// Warm up one connection per worker so steady-state timing excludes
			// initial dials (especially for HTTP/1.1 keep-alive pools).
			workers := runtime.GOMAXPROCS(0)
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func() {
					defer wg.Done()
					if err := call(); err != nil {
						b.Error(err)
					}
				}()
			}
			wg.Wait()
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if err := call(); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkInboundNewConn measures per-connection setup cost (dial, TLS/HTTP2
// preface handshake, first request, and close) through a real YARPC HTTP
// Inbound across each supported protocol mode.
func BenchmarkInboundNewConn(b *testing.B) {
	creds := newBenchTLSCreds(b)
	payload := bytes.Repeat([]byte("x"), 1024)

	for _, mode := range inboundBenchModes() {
		b.Run(mode.name, func(b *testing.B) {
			addr, stop := startBenchInbound(b, payload, mode.opts(creds))
			b.Cleanup(stop)

			url := mode.scheme + "://" + addr + "/echo"
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rt := mode.transport(creds)
				client := &http.Client{
					Timeout:   10 * time.Second,
					Transport: rt,
				}
				res, err := client.Post(url, "application/octet-stream", bytes.NewReader(payload))
				if err != nil {
					client.CloseIdleConnections()
					b.Fatal(err)
				}
				n, readErr := io.Copy(io.Discard, res.Body)
				closeErr := res.Body.Close()
				client.CloseIdleConnections()
				if readErr != nil {
					b.Fatal(readErr)
				}
				if closeErr != nil {
					b.Fatal(closeErr)
				}
				if n != int64(len(payload)) || res.StatusCode != http.StatusOK || res.ProtoMajor != mode.wantProto {
					b.Fatalf("unexpected response: bytes=%d status=%d proto=%s", n, res.StatusCode, res.Proto)
				}
			}
		})
	}
}
