package server

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"

	"crest/internal/handler"
)

// fetchHinted is fetchPlain for a GET that also collects the 1xx responses.
func fetchHinted(t *testing.T, ts *httptest.Server, path string, header ...string) (resp *http.Response, body string, hints []http.Header) {
	t.Helper()
	req, err := http.NewRequest("GET", ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	req = req.WithContext(httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
			if code != http.StatusEarlyHints {
				t.Errorf("%s: informational status %d, want 103", path, code)
			}
			hints = append(hints, http.Header(h))
			return nil
		},
	}))
	tr := &http.Transport{DisableCompression: true}
	defer tr.CloseIdleConnections()
	resp, err = tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: reading body: %v", path, err)
	}
	return resp, string(b), hints
}

// TestEarlyHints sends 103 responses through every wrapper that acts on the
// status: none may take one for the final response, and the client gets both.
func TestEarlyHints(t *testing.T) {
	const page = "<html><body>maintenance</body></html>"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.Header().Set(handler.InternalErrorHeader, "1")
		w.Header().Set(handler.PassErrorHeader, "1")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("Link", "</app.js>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/ok":
			io.WriteString(w, "hello")
		case "/fail":
			w.WriteHeader(503)
			io.WriteString(w, "upstream error")
		case "/page":
			io.WriteString(w, page)
		}
	}))
	defer backend.Close()

	for _, buffering := range []string{"on", "off"} {
		t.Run("buffering="+buffering, func(t *testing.T) {
			ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    error_log stderr crit;
    gzip on; gzip_types *; gzip_min_length 0;
    proxy_buffering %s;
    server {
        listen 8080;
        error_page 503 /page;
        location / {
            proxy_pass %[2]s;
            add_header X-Plain yes;
            add_header X-Always yes always;
            expires 1h;
        }
        location = /fail { proxy_pass %[2]s; proxy_intercept_errors on; }
    }
}`, buffering, backend.URL))

			checkHints := func(path string, hints []http.Header, want int) {
				t.Helper()
				if len(hints) != want {
					t.Errorf("%s: got %d informational responses, want %d", path, len(hints), want)
				}
				for i, h := range hints {
					if link := []string{"</style.css>; rel=preload", "</app.js>; rel=preload"}[i%2]; h.Get("Link") != link {
						t.Errorf("%s: hint %d has Link %q, want %q", path, i, h.Get("Link"), link)
					}
					for _, k := range []string{handler.InternalErrorHeader, handler.PassErrorHeader, "X-Always", "Expires", "Content-Encoding"} {
						if h.Get(k) != "" {
							t.Errorf("%s: hint %d carries %s: %v", path, i, k, h)
						}
					}
				}
			}

			resp, body, hints := fetchHinted(t, ts, "/ok", "Accept-Encoding", "gzip")
			checkHints("/ok", hints, 2)
			if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
				t.Fatalf("/ok: got %d %v, want a gzipped 200", resp.StatusCode, resp.Header)
			}
			zr, err := gzip.NewReader(strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if plain, err := io.ReadAll(zr); err != nil || string(plain) != "hello" {
				t.Errorf("/ok: body %q, %v", plain, err)
			}
			for _, k := range []string{"X-Plain", "X-Always", "Expires", "Cache-Control", "Server"} {
				if len(resp.Header.Values(k)) != 1 {
					t.Errorf("/ok: %s = %q, want it exactly once", k, resp.Header.Values(k))
				}
			}
			if resp.Header.Get("Link") != "" {
				t.Errorf("/ok: the hint's Link stayed in the final response: %q", resp.Header.Values("Link"))
			}

			// The error page is proxied too and sends hints of its own.
			resp, body, hints = fetchHinted(t, ts, "/fail")
			checkHints("/fail", hints, 4)
			if resp.StatusCode != 503 || body != page || resp.Header.Get("Content-Type") != "text/html" {
				t.Errorf("/fail: got %d %v %q, want 503 with the error page", resp.StatusCode, resp.Header, body)
			}
		})
	}
}

// TestProxyBodyLimitKeepsBackend: an oversized upload is the client's fault,
// so it must not take the backend out of rotation.
func TestProxyBodyLimitKeepsBackend(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, err := io.ReadAll(r.Body); err == nil {
			w.Write(data)
		}
	}))
	defer backend.Close()
	addr := strings.TrimPrefix(backend.URL, "http://")
	ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    error_log stderr crit;
    upstream app { server %s; }
    server {
        listen 8080;
        client_max_body_size 5;
        error_page 413 /too-large;
        location / { proxy_pass http://app; }
        location = /too-large { return 200 "too large"; }
    }
}`, addr))

	post := func(size int) (int, string) {
		t.Helper()
		req, err := http.NewRequest("POST", ts.URL+"/", io.LimitReader(neverEnding('x'), int64(size)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := ts.Client().Do(req) // unknown length, so sent chunked
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}
	for i := 0; i < 3; i++ {
		if code, body := post(6 + i*1000); code != 413 || body != "too large" {
			t.Fatalf("oversized upload %d: got %d %.80q, want 413 with its error_page", i, code, body)
		}
	}
	if code, body := post(5); code != 200 || body != "xxxxx" {
		t.Errorf("after the oversized uploads: got %d %.80q, want 200", code, body)
	}
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

// TestProxyMarkerTrailersUnannounced: a backend need not list its trailers up
// front, and those only show up once the body has been read.
func TestProxyMarkerTrailersUnannounced(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"+
					"5\r\nhello\r\n0\r\n%s: 1\r\n%s: 1\r\nX-Checksum: known\r\n\r\n",
					handler.InternalErrorHeader, strings.ToLower(handler.PassErrorHeader))
			}()
		}
	}()
	for _, buffering := range []string{"on", "off"} {
		ts := serveConf(t, fmt.Sprintf(`http { access_log off; server {
    listen 8080;
    location / { proxy_pass http://%s; proxy_buffering %s; }
} }`, ln.Addr(), buffering))
		resp, body := fetchPlain(t, ts, "GET", "/")
		if resp.StatusCode != 200 || body != "hello" {
			t.Errorf("buffering %s: got %d %q", buffering, resp.StatusCode, body)
		}
		if len(resp.Trailer) != 1 || resp.Trailer.Get("X-Checksum") != "known" {
			t.Errorf("buffering %s: trailers = %v, want only X-Checksum", buffering, resp.Trailer)
		}
	}
}
