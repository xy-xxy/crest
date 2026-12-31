package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"crest/internal/fcgitest"
)

// A client can ask for a range without ever seeing the response headers of
// the full resource. Exercise both file serving and a range-aware origin.
func TestSubFilterRangeRequest(t *testing.T) {
	const original = "OLD private content"
	const replaced = "public content"
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "file.html"), original)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("X-Origin-Range", r.Header.Get("Range"))
		http.ServeContent(w, r, "file.html", time.Time{}, strings.NewReader(original))
	}))
	defer backend.Close()
	ts := serveConf(t, expand(`http { access_log off; server { listen 8080;
		root "{root}";
		location / { sub_filter 'OLD private' public; }
		location /proxy/ { proxy_pass {url}; subs_filter 'OLD (private)' public r; }
	} }`, "root", root, "url", backend.URL))
	for _, path := range []string{"/file.html", "/proxy/file.html"} {
		t.Run(path[1:], func(t *testing.T) {
			full := wantBody(t, ts, "GET", path, 200, replaced)
			if full.Header.Get("Accept-Ranges") != "" {
				t.Errorf("full response advertises ranges: %v", full.Header)
			}
			resp, got := fetchPlain(t, ts, "GET", path, "Range", "bytes=0-10")
			h := resp.Header
			if resp.StatusCode != 200 || got != replaced || h.Get("Content-Range") != "" || h.Get("Accept-Ranges") != "" {
				t.Errorf("Range: got %d %q, Content-Range %q, Accept-Ranges %q, origin saw %q; want 200 %q without range headers",
					resp.StatusCode, got, h.Get("Content-Range"), h.Get("Accept-Ranges"), h.Get("X-Origin-Range"), replaced)
			}
		})
	}
}

// A cacheable partial response must never answer a later full GET.
func TestSubFilterRangeThenFullGET(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Cache-Control", "public, max-age=60")
		http.ServeContent(w, r, "a.html", time.Time{}, strings.NewReader("OLD private content"))
	}))
	defer backend.Close()
	ts := serveConf(t, expand(`http { access_log off; proxy_cache_path "{dir}" keys_zone=z:1m;
		server { listen 8080; location / {
			proxy_cache z; proxy_pass {url}; sub_filter 'OLD private' public;
		} }
	}`, "dir", t.TempDir(), "url", backend.URL))
	first, _ := fetchPlain(t, ts, "GET", "/a.html", "Range", "bytes=0-10")
	resp, got := fetchPlain(t, ts, "GET", "/a.html")
	if resp.StatusCode != 200 || got != "public content" || resp.Header.Get("Content-Range") != "" {
		t.Errorf("after Range %d %s, ordinary GET got %d %s %q, Content-Range %q; want 200 %q",
			first.StatusCode, first.Header.Get("X-Cache-Status"), resp.StatusCode, resp.Header.Get("X-Cache-Status"),
			got, resp.Header.Get("Content-Range"), "public content")
	}
}

// Exercise real HTTP framing on both sides. Distinct markers at the ends
// detect a response made up of a replaced prefix and an unchanged suffix.
func TestSubFilterRegexWireLimits(t *testing.T) {
	const limit = 10 << 20
	for _, tc := range []struct {
		name                           string
		size                           int
		chunked, secondRegex, replaced bool
	}{
		{"known", limit + 33, false, false, false},
		{"chunked", limit + 33, true, false, false},
		{"intermediate-growth", limit - 1, false, true, false},
		{"final-growth", limit - 1, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const start, end = "OLD-START:", ":OLD-END"
			body := start + strings.Repeat("x", tc.size-len(start)-len(end)) + end
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.Header().Set("ETag", `"source"`)
				if tc.chunked {
					w.(http.Flusher).Flush()
					io.WriteString(w, body[:limit-1])
					w.(http.Flusher).Flush()
					io.WriteString(w, body[limit-1:])
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				io.WriteString(w, body)
			}))
			defer backend.Close()
			extra := ""
			if tc.secondRegex {
				extra = "subs_filter 'LONGER' short r;"
			}
			ts := serveConf(t, expand(`http { access_log off; error_log stderr crit;
				server { listen 8080; location / {
					proxy_pass {url}; proxy_buffering off;
					subs_filter '(OLD)' 'LONGER-$1' r; {extra}
				} }
			}`, "url", backend.URL, "extra", extra))
			resp, got := fetchPlain(t, ts, "GET", "/page")
			want, etag := body, `"source"`
			if tc.replaced {
				want, etag = strings.ReplaceAll(body, "OLD", "LONGER-OLD"), ""
			}
			cl := resp.Header.Get("Content-Length")
			if resp.StatusCode != 200 || got != want || resp.Header.Get("ETag") != etag {
				t.Errorf("got %d, %d bytes, ETag %q; want 200, exact body of %d bytes, ETag %q",
					resp.StatusCode, len(got), resp.Header.Get("ETag"), len(want), etag)
			}
			if !tc.chunked && !tc.replaced {
				if cl != strconv.Itoa(len(want)) || resp.ContentLength != int64(len(got)) || len(resp.TransferEncoding) != 0 {
					t.Errorf("fallback: length %q, encoding %v, received %d", cl, resp.TransferEncoding, len(got))
				}
			} else if cl != "" || resp.ContentLength != -1 || strings.Join(resp.TransferEncoding, ",") != "chunked" {
				t.Errorf("stream: length %q, encoding %v, received %d", cl, resp.TransferEncoding, len(got))
			}
			t.Logf("source=%d received=%d Content-Length=%q transfer=%v", len(body), len(got), cl, resp.TransferEncoding)
		})
	}
}

func TestSubFilterRouteCaptures(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, "%s %s BEFORE code=red code=blue AFTER", r.Host, r.RequestURI)
	}))
	defer backend.Close()
	for syntax, conf := range map[string]string{
		"nginx": `http { access_log off; server { listen 8080;
			location ~ ^/s([1-8])/(.*)$ {
				proxy_pass http://node$1.example.com/$2;
				sub_filter BEFORE 'route=$1/$2';
				sub_filter 'code=([a-z]+)' 'match=$1:$2:$host' regex;
				sub_filter AFTER 'route=$1/$2';
				sub_filter_once off;
			}
		} }`,
		"yaml": `http:
  access_log: {off: true}
  servers:
    - listen: [8080]
      locations:
        - path: '^/s([1-8])/(.*)$'
          match: regex
          proxy_pass: 'http://node$1.example.com/$2'
          sub_filter_once: false
          sub_filters:
            - {from: BEFORE, to: 'route=$1/$2'}
            - {from: 'code=([a-z]+)', to: 'match=$1:$2:$host', regex: true}
            - {from: AFTER, to: 'route=$1/$2'}
`,
	} {
		t.Run(syntax, func(t *testing.T) {
			inst := buildWithDNS(t, conf, &fakeDNS{to: backend.Listener.Addr().String()})
			for _, tc := range []struct{ host, path, want string }{
				{"alpha.test:80", "/s3/item", "node3.example.com /item route=3/item match=red::alpha.test match=blue::alpha.test route=3/item"},
				{"beta.test", "/s8/x/y", "node8.example.com /x/y route=8/x/y match=red::beta.test match=blue::beta.test route=8/x/y"},
			} {
				w := ask(inst, tc.host, tc.path)
				if w.Code != 200 || w.Body.String() != tc.want {
					t.Errorf("%s: got %d %q, want 200 %q", tc.path, w.Code, w.Body, tc.want)
				}
			}
		})
	}
}

// Each Host has cache entries of its own, so that the sites of one server never get
// each other's pages. What a hit is replaced with still comes from the request at
// hand: X-Trace is in no cache key.
func TestSubFilterHostCacheGzip(t *testing.T) {
	const body = "<p>ORIGIN</p>"
	var proxyHits, phpHits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if _, ok := r.Header["Accept-Encoding"]; ok {
			t.Errorf("origin received Accept-Encoding: %q", r.Header.Values("Accept-Encoding"))
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, body)
	}))
	defer backend.Close()
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		phpHits.Add(1)
		if enc, ok := r.Params["HTTP_ACCEPT_ENCODING"]; ok {
			t.Errorf("FastCGI received HTTP_ACCEPT_ENCODING=%q", enc)
		}
		return fcgitest.OK("Content-Type: text/html", body)
	})
	for _, tc := range []struct {
		name, pass string
		hits       *atomic.Int32
	}{
		{"proxy", "proxy_cache z; proxy_cache_valid 1m; proxy_pass " + backend.URL, &proxyHits},
		{"fastcgi", "fastcgi_cache z; fastcgi_cache_valid 1m; fastcgi_pass " + php.Addr, &phpHits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := serveConf(t, expand(`http { access_log off; proxy_cache_path "{dir}" keys_zone=z:1m;
				gzip on; gzip_min_length 0;
				server { listen 8080; location / {
					{pass}; sub_filter ORIGIN '$host:$http_x_trace';
				} }
			}`, "dir", t.TempDir(), "pass", tc.pass))
			for i, c := range []struct{ host, status string }{
				{"one.test", "MISS"}, {"two.test", "MISS"}, {"two.test", "HIT"}, {"one.test", "HIT"},
			} {
				host, trace := c.host, fmt.Sprintf("trace-%d", i+1)
				req, err := http.NewRequest("GET", ts.URL+"/index.php", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Host = host
				req.Header.Set("Accept-Encoding", "gzip, br")
				req.Header.Set("X-Trace", trace)
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" {
					t.Fatalf("%s: %d %v", host, resp.StatusCode, resp.Header)
				}
				if got, want := gunzip(t, string(data)), "<p>"+host+":"+trace+"</p>"; got != want {
					t.Errorf("%s: got %q, want %q", host, got, want)
				}
				if got := resp.Header.Get("X-Cache-Status"); got != c.status {
					t.Errorf("request %d Host %s: cache %q, want %q", i+1, host, got, c.status)
				}
			}
			if n := tc.hits.Load(); n != 2 {
				t.Errorf("origin served %d requests, want one for each Host", n)
			}
		})
	}
}

func TestSubFilterIntercept500(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "oops.html"), "<h1>local OLD</h1>")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(500)
		io.WriteString(w, "<h1>origin OLD</h1>")
	}))
	defer backend.Close()
	ts := serveConf(t, expand(`http { access_log off; error_log stderr crit;
		server { listen 8080; root "{dir}"; error_page 500 /oops.html;
			location /oops.html { sub_filter OLD site; }
			location /intercept { proxy_intercept_errors on; proxy_pass {url}; sub_filter OLD wrong; }
			location /pass { proxy_intercept_errors off; proxy_pass {url}; subs_filter '(OLD)' public r; }
			location /dead { proxy_pass http://{dead}; sub_filter '<svg' broken; sub_filter_once off; }
		}
	}`, "dir", root, "url", backend.URL, "dead", freeAddr(t)))
	wantBody(t, ts, "GET", "/intercept", 500, "<h1>local site</h1>")
	wantBody(t, ts, "GET", "/pass", 500, "<h1>origin public</h1>")
	resp, page := fetchPlain(t, ts, "GET", "/dead")
	wantBuiltin(t, resp, page, 502)
	checkErrorPageIcons(t, 502, page)
}
