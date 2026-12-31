package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"crest/internal/upstream"
)

// httptest's certificate covers both example.com and the loopback address.
// A pool must still verify the expanded name and use it for SNI, even when
// dialing the selected member by IP.
func TestDynamicProxyTLSIdentity(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprintf(w, "Host=%s SNI=%s", r.Host, r.TLS.ServerName)
	}))
	defer backend.Close()
	addr := backend.Listener.Addr().String()
	for _, mode := range []string{"direct", "pool"} {
		for _, tc := range []struct {
			name, host      string
			verify, trusted bool
			status          int
		}{
			{"trusted", "example.com", true, true, 200},
			{"mismatch", "other.test", true, true, 502},
			{"untrusted", "example.com", true, false, 502},
			{"verify-off", "other.test", false, false, 200},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				pools := map[string]upstream.Pool{}
				if mode == "pool" {
					pools[tc.host] = upstream.NewRoundRobin([]*upstream.Backend{{Addr: addr}})
				}
				opts := ProxyOptions{SSLVerify: tc.verify, Dial: func(ctx context.Context, network, target string) (net.Conn, error) {
					want := tc.host + ":443"
					if mode == "pool" {
						want = addr
					}
					if target != want {
						t.Errorf("dial %q, want %q", target, want)
					}
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				}}
				h, err := NewProxy("https://$1", opts, pools, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer CloseIdleConnections(h)
				// Install only the test roots before the first dial. Leave
				// verification mode and the server name up to the proxy.
				dt := h.(*dynamicProxy).rp.Transport.(*dynamicTransport)
				rt := dt.direct
				if mode == "pool" {
					rt = dt.pools[tc.host].(*retryTransport).base
				}
				tr := rt.(*http.Transport)
				if tr.TLSClientConfig == nil {
					tr.TLSClientConfig = &tls.Config{}
				}
				roots := x509.NewCertPool()
				if tc.trusted {
					roots.AddCert(backend.Certificate())
				}
				tr.TLSClientConfig.RootCAs = roots

				before := hits.Load()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, request(t, "/x", tc.host))
				wantHits := int32(0)
				if tc.status == 200 {
					wantHits = 1
					if got, want := w.Body.String(), "Host="+tc.host+" SNI="+tc.host; got != want {
						t.Errorf("got %q, want %q", got, want)
					}
				}
				if n := hits.Load() - before; w.Code != tc.status || n != wantHits {
					t.Errorf("got %d %q, HTTP requests %d; want %d and %d HTTP requests", w.Code, w.Body.String(), n, tc.status, wantHits)
				}
			})
		}
	}
}
