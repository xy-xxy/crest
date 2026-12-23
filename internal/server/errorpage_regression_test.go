package server

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"crest/internal/handler"
)

// Reading the whole upload forces the proxy to encounter the body limit.
// A backend that answers without reading could hide a chunked overflow.
func TestErrorPageChunkedBodyLimit(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err == nil {
			w.Write(data)
		}
	}))
	defer backend.Close()
	ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    error_log stderr error;
    server {
        listen 8080;
        location /upload { client_max_body_size 5; proxy_pass %s; }
    }
}`, backend.URL))

	for _, data := range []string{"12345", "123456"} {
		t.Run(fmt.Sprintf("bytes=%d", len(data)), func(t *testing.T) {
			req, err := http.NewRequest("POST", ts.URL+"/upload", strings.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > 5 {
				wantBuiltin(t, resp, string(body), http.StatusRequestEntityTooLarge)
			} else if resp.StatusCode != 200 || string(body) != data {
				t.Errorf("at limit: got %d %q, want 200 %q", resp.StatusCode, body, data)
			}
		})
	}
}

// Send the markers one at a time: a forged pass marker could mask a forged
// internal marker on a route where interception is disabled.
func TestProxyInterceptErrorsForgedMarkers(t *testing.T) {
	for _, tc := range []struct {
		setting string
		code    int
		marker  string
	}{
		{"default", 400, handler.InternalErrorHeader},
		{"default", 500, handler.InternalErrorHeader},
		{"off", 400, handler.InternalErrorHeader},
		{"off", 500, handler.InternalErrorHeader},
		{"on", 400, handler.PassErrorHeader},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.setting, tc.code), func(t *testing.T) {
			payload := fmt.Sprintf(`{"upstream":%d}`, tc.code)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(tc.marker, "1")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Backend", "origin")
				w.WriteHeader(tc.code)
				io.WriteString(w, payload)
			}))
			defer backend.Close()
			directive := ""
			if tc.setting != "default" {
				directive = "proxy_intercept_errors " + tc.setting + ";"
			}
			ts := serveConf(t, fmt.Sprintf(`http { access_log off; server {
    listen 8080;
    location / { proxy_pass %s; %s }
} }`, backend.URL, directive))

			resp, body := fetchPlain(t, ts, "GET", "/")
			if tc.setting == "on" {
				wantBuiltin(t, resp, body, tc.code)
				if resp.Header.Get("X-Backend") != "" {
					t.Error("intercepted page leaked the upstream header")
				}
			} else if resp.StatusCode != tc.code || body != payload ||
				resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("X-Backend") != "origin" {
				t.Errorf("changed upstream response: %d %v %.80q", resp.StatusCode, resp.Header, body)
			}
		})
	}
}

func TestProxyInterceptErrorsCache(t *testing.T) {
	for _, setting := range []string{"on", "off"} {
		for _, code := range []int{404, 500} {
			t.Run(fmt.Sprintf("%s/%d", setting, code), func(t *testing.T) {
				var calls atomic.Int32
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := calls.Add(1)
					if r.URL.Path == "/cookie" {
						w.Header().Set("Set-Cookie", "sid=secret")
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(code)
					fmt.Fprintf(w, `{"origin":%d}`, n)
				}))
				defer backend.Close()
				ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    proxy_cache_path %q keys_zone=errors:1m;
    server {
        listen 8080;
        location / {
            proxy_pass %s;
            proxy_cache errors;
            proxy_cache_valid any 1m;
            proxy_intercept_errors %s;
        }
    }
}`, filepath.ToSlash(t.TempDir()), backend.URL, setting))

				// Interception removes X-Cache-Status. Count actual origin calls
				// so two identical built-in pages alone cannot pass this test.
				for _, tc := range []struct {
					path, cache, cookie string
					calls               int32
				}{
					{"/cacheable", "MISS", "", 1},
					{"/cacheable", "HIT", "", 1},
					{"/cookie", "MISS", "sid=secret", 2},
					{"/cookie", "MISS", "sid=secret", 3},
				} {
					resp, body := fetchPlain(t, ts, "GET", tc.path)
					if n := calls.Load(); n != tc.calls {
						t.Errorf("%s %s: origin calls = %d, want %d", tc.path, tc.cache, n, tc.calls)
					}
					if setting == "on" {
						wantBuiltin(t, resp, body, code)
						if len(resp.Header.Values("Set-Cookie")) != 0 || resp.Header.Get("X-Cache-Status") != "" {
							t.Errorf("%s %s: intercepted headers leaked: %v", tc.path, tc.cache, resp.Header)
						}
						continue
					}
					if resp.StatusCode != code || body != fmt.Sprintf(`{"origin":%d}`, tc.calls) ||
						resp.Header.Get("Content-Type") != "application/json" ||
						resp.Header.Get("X-Cache-Status") != tc.cache || resp.Header.Get("Set-Cookie") != tc.cookie {
						t.Errorf("%s %s: got %d %v %.80q", tc.path, tc.cache, resp.StatusCode, resp.Header, body)
					}
				}
			})
		}
	}
}

// TestOwnErrorsAreNotCached: with "proxy_cache_valid any", an unreachable
// backend or one client's oversized body must not leave its 502 or 413 in the
// shared cache for everybody else. The backend's own errors are still cached.
func TestOwnErrorsAreNotCached(t *testing.T) {
	for _, buffering := range []string{"on", "off"} {
		for _, intercept := range []string{"on", "off"} {
			t.Run("buffering="+buffering+"/intercept="+intercept, func(t *testing.T) {
				var down atomic.Bool
				var calls atomic.Int32 // requests answered, not those cut off
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.ReadAll(r.Body); err != nil {
						return
					}
					if down.Load() {
						panic(http.ErrAbortHandler) // drops the connection unanswered
					}
					n := calls.Add(1)
					switch r.URL.Path {
					case "/404":
						w.WriteHeader(404)
					case "/500":
						w.WriteHeader(500)
					}
					fmt.Fprintf(w, "origin %d", n)
				}))
				defer backend.Close()
				ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    error_log stderr crit;
    proxy_cache_path %q keys_zone=own:1m;
    server {
        listen 8080;
        client_max_body_size 5;
        location / {
            proxy_pass %s;
            proxy_buffering %s;
            proxy_intercept_errors %s;
            proxy_cache own;
            proxy_cache_valid any 1m;
        }
    }
}`, filepath.ToSlash(t.TempDir()), backend.URL, buffering, intercept))

				// The next request reaches the backend, and only its answer is cached.
				recovered := func(path string) {
					t.Helper()
					want := fmt.Sprintf("origin %d", calls.Load()+1)
					for _, status := range []string{"MISS", "HIT"} {
						resp, body := fetchPlain(t, ts, "GET", path)
						if resp.StatusCode != 200 || body != want || resp.Header.Get("X-Cache-Status") != status {
							t.Errorf("%s: got %d %.80q %q, want 200 %q %s", path, resp.StatusCode, body,
								resp.Header.Get("X-Cache-Status"), want, status)
						}
					}
				}

				down.Store(true)
				resp, body := fetchPlain(t, ts, "GET", "/down")
				wantBuiltin(t, resp, body, 502)
				down.Store(false)
				recovered("/down")

				req, err := http.NewRequest("GET", ts.URL+"/large", strings.NewReader("123456"))
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
				resp, err = ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				wantBuiltin(t, resp, string(b), 413)
				recovered("/large")

				for _, code := range []int{404, 500} {
					before := calls.Load()
					for i := 0; i < 2; i++ {
						resp, body := fetchPlain(t, ts, "GET", fmt.Sprintf("/%d", code))
						if intercept == "on" {
							wantBuiltin(t, resp, body, code)
						} else if want := fmt.Sprintf("origin %d", before+1); resp.StatusCode != code || body != want {
							t.Errorf("backend %d, request %d: got %d %.80q, want %q", code, i+1, resp.StatusCode, body, want)
						}
					}
					if n := calls.Load() - before; n != 1 {
						t.Errorf("backend %d: %d origin calls for two requests, want 1", code, n)
					}
				}
			})
		}
	}
}

func TestErrorPageUnbufferedGzip(t *testing.T) {
	const upstream = `{"error":"bad request"}`
	var encoded strings.Builder
	zw := gzip.NewWriter(&encoded)
	if _, err := io.WriteString(zw, upstream); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			panic(http.ErrAbortHandler) // close before headers so crest generates a 502
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(400)
		w.(http.Flusher).Flush()
		io.WriteString(w, encoded.String())
	}))
	defer backend.Close()
	ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    error_log stderr crit;
    gzip on; gzip_types *; gzip_min_length 0;
    proxy_buffering off;
    server {
        listen 8080;
        root %q;
        location = /ok { return 200 "compressed by crest"; }
        location = /pass { proxy_pass %[2]s; }
        location = /intercept { proxy_pass %[2]s; proxy_intercept_errors on; }
        location = /down { proxy_pass %[2]s; }
    }
}`, filepath.ToSlash(t.TempDir()), backend.URL))

	for _, tc := range []struct {
		path string
		code int
		want string
	}{
		{"/ok", 200, "compressed by crest"},
		{"/pass", 400, upstream},
		{"/intercept", 400, ""},
		{"/down", 502, ""},
		{"/missing", 404, ""},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			resp, body := fetchPlain(t, ts, "GET", tc.path, "Accept-Encoding", "gzip")
			if tc.want == "" {
				// Built-in pages are sent uncompressed even when the discarded
				// response carried a real gzip stream.
				wantBuiltin(t, resp, body, tc.code)
				if !utf8.ValidString(body) || !strings.HasPrefix(body, "<!DOCTYPE html>") ||
					!strings.HasSuffix(strings.TrimSpace(body), "</html>") {
					t.Error("incomplete or invalid UTF-8 HTML document")
				}
				return
			}
			if resp.StatusCode != tc.code || strings.Join(resp.Header.Values("Content-Encoding"), ",") != "gzip" {
				t.Fatalf("got %d %v, want %d with one gzip encoding", resp.StatusCode, resp.Header, tc.code)
			}
			zr, err := gzip.NewReader(strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			defer zr.Close()
			plain, err := io.ReadAll(zr)
			if err != nil || string(plain) != tc.want {
				t.Errorf("after one gzip decode: %.80q, %v, want %q", plain, err, tc.want)
			}
		})
	}
}

func TestErrorPageAccounting(t *testing.T) {
	const page = "<html><body>maintenance</body></html>"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			body, err := io.ReadAll(r.Body)
			if err != nil || len(body) != 0 || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
				t.Errorf("error page got original upload: length=%d transfer=%v body=%q err=%v",
					r.ContentLength, r.TransferEncoding, body, err)
			}
			w.Header().Set("X-Page-Request", r.Method+" "+r.RequestURI)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Length", strconv.Itoa(len(page)))
			io.WriteString(w, page)
		case "/unavailable":
			w.WriteHeader(503)
		case "/failed":
			w.WriteHeader(500)
		case "/hints", "/buffered-hints":
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(400)
			io.WriteString(w, "bad request")
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	for _, tc := range []struct {
		method, path string
		code         int
		pageRequest  string
	}{
		{"GET", "/missing", 404, ""},
		{"HEAD", "/missing", 404, ""},
		{"POST", "/denied?original=1", 403, "GET /page"},
		{"POST", "/unavailable?original=1", 503, "GET /page"},
		{"HEAD", "/unavailable", 503, "HEAD /page"},
		{"GET", "/failed", 500, ""},
		{"HEAD", "/failed", 500, ""},
		{"GET", "/hints", 400, ""},
		{"GET", "/buffered-hints", 400, ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "access.log")
			inst := buildInstance(t, fmt.Sprintf(`http {
    log_format result '$status $request';
    access_log %q result;
    error_log stderr crit;
    server {
        listen 8080;
        root %q;
        proxy_intercept_errors on;
        error_page 403 503 /page;
        error_page 500 /absent.html;
        location = /denied { return 403; }
        location = /page { proxy_pass %[3]s; }
        location = /unavailable { proxy_pass %[3]s; }
        location = /failed { proxy_pass %[3]s; }
        location = /hints { proxy_pass %[3]s; proxy_buffering off; }
        location = /buffered-hints { proxy_pass %[3]s; }
    }
}`, filepath.ToSlash(logPath), filepath.ToSlash(dir), backend.URL))
			defer inst.Shutdown(context.Background())
			// Wait for ServeHTTP to finish logging even if the client received
			// the entire response in an earlier flush.
			resp, body := func() (*http.Response, string) {
				ts := httptest.NewServer(inst.Addrs[0])
				defer ts.Close()
				return fetchPlain(t, ts, tc.method, tc.path)
			}()

			if got := resp.Header.Get("Server"); got != "crest/"+Version {
				t.Errorf("final Server header = %q, want crest/%s", got, Version)
			}
			want := RenderErrorPage(tc.code, "crest/"+Version)
			if tc.pageRequest != "" {
				want = page
			}
			if got := resp.Header.Get("X-Page-Request"); got != tc.pageRequest {
				t.Errorf("error page request = %q, want %q", got, tc.pageRequest)
			}
			if tc.method == "HEAD" {
				if resp.ContentLength != int64(len(want)) || resp.ContentLength <= 0 {
					t.Errorf("HEAD Content-Length = %d, want %d", resp.ContentLength, len(want))
				}
				want = ""
			}
			if resp.StatusCode != tc.code || body != want || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" {
				t.Errorf("got %d %v %.80q, want %d and %d bytes of HTML", resp.StatusCode, resp.Header, body, tc.code, len(want))
			}

			var c4, c5 int64
			if tc.code < 500 {
				c4 = 1
			} else {
				c5 = 1
			}
			if s := inst.Stats(); s.Total != 1 || s.C2xx != 0 || s.C3xx != 0 || s.C4xx != c4 || s.C5xx != c5 {
				t.Errorf("stats = %+v, want a single %d response", s, tc.code)
			}
			log, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if line := fmt.Sprintf("%d %s %s HTTP/1.1\n", tc.code, tc.method, tc.path); string(log) != line {
				t.Errorf("access_log = %q, want %q", log, line)
			}
		})
	}
}

// A late marker must be filtered too, without losing ordinary trailers.
func TestProxyInterceptErrorsMarkerTrailers(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range []string{handler.InternalErrorHeader, handler.PassErrorHeader, "X-Checksum"} {
			w.Header().Add("Trailer", name)
		}
		w.WriteHeader(500)
		io.WriteString(w, "upstream error")
		w.Header().Set(handler.InternalErrorHeader, "1")
		w.Header().Set(handler.PassErrorHeader, "1")
		w.Header().Set("X-Checksum", "known")
	}))
	defer backend.Close()
	ts := serveConf(t, fmt.Sprintf(`http { access_log off; server {
    listen 8080;
    location / { proxy_pass %s; }
} }`, backend.URL))
	resp, body := fetchPlain(t, ts, "GET", "/")
	if resp.StatusCode != 500 || body != "upstream error" || resp.Trailer.Get("X-Checksum") != "known" {
		t.Errorf("upstream response changed: %d %.80q trailers=%v", resp.StatusCode, body, resp.Trailer)
	}
	for _, marker := range []string{handler.InternalErrorHeader, handler.PassErrorHeader} {
		if _, ok := resp.Trailer[marker]; ok {
			t.Errorf("internal marker in response trailers: %s = %q", marker, resp.Trailer.Values(marker))
		}
	}
}

// TestErrorPageStreams: a proxied error page reaches the client as it is
// produced, with the original status, instead of once it is complete.
func TestErrorPageStreams(t *testing.T) {
	for _, buffering := range []string{"on", "off"} {
		t.Run("buffering="+buffering, func(t *testing.T) {
			release := make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "first")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
				io.WriteString(w, " second")
			}))
			defer backend.Close()
			ts := serveConf(t, fmt.Sprintf(`http { access_log off; server {
    listen 8080;
    error_page 503 /page;
    location / { return 503; }
    location = /page { proxy_pass %s; proxy_buffering %s; }
} }`, backend.URL, buffering))

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("nothing arrived while the page was still being written: %v", err)
			}
			defer resp.Body.Close()
			first := make([]byte, len("first"))
			if _, err := io.ReadFull(resp.Body, first); err != nil || resp.StatusCode != 503 || string(first) != "first" {
				t.Fatalf("got %d %q, %v; want 503 and the first part", resp.StatusCode, first, err)
			}
			close(release)
			if rest, err := io.ReadAll(resp.Body); err != nil || string(rest) != " second" {
				t.Errorf("rest of the page = %q, %v", rest, err)
			}
		})
	}
}

// TestStatusOverrideWriterFlush: flushing sends the header, so a flush before
// the first write must not let an implicit 200 out.
func TestStatusOverrideWriterFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &statusOverrideWriter{ResponseWriter: rec, code: http.StatusServiceUnavailable}
	w.Flush()
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "page")
	if rec.Code != http.StatusServiceUnavailable || !rec.Flushed || rec.Body.String() != "page" {
		t.Errorf("got %d flushed=%v %q, want a flushed 503", rec.Code, rec.Flushed, rec.Body)
	}
}
