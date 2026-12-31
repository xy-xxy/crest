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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"crest/internal/config"
	"crest/internal/fcgitest"
)

// linkServer answers with a page of links to its internal name. It breaks the
// response into pieces inside the name, and compresses it whenever it may.
type linkServer struct {
	*httptest.Server
	encoding atomic.Value // the Accept-Encoding of the last request, "none" without one
	hits     atomic.Int32
}

func newLinkServer(t *testing.T) *linkServer {
	s := &linkServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		enc := "none"
		if v, ok := r.Header["Accept-Encoding"]; ok {
			enc = strings.Join(v, ",")
		}
		s.encoding.Store(enc)
		h := w.Header()
		h.Set("ETag", `"v1"`)
		h.Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		h.Set("Content-Type", "text/html")
		if strings.HasSuffix(r.URL.Path, ".css") {
			h.Set("Content-Type", "text/css")
		}
		if strings.HasSuffix(r.URL.Path, ".json") {
			h.Set("Content-Type", "application/json")
		}
		var out io.Writer = w
		if strings.Contains(enc, "gzip") {
			h.Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			defer gz.Close()
			out = gz
		}
		if strings.HasPrefix(r.URL.Path, "/missing") {
			w.WriteHeader(404)
		}
		for _, part := range strings.SplitAfter(linkPage, "inter") {
			io.WriteString(out, part)
			if out == io.Writer(w) {
				w.(http.Flusher).Flush()
			}
		}
	}))
	t.Cleanup(s.Close)
	return s
}

const linkPage = `<a href="http://api.internal/v1">1</a> <a href="HTTP://API.INTERNAL/v2">2</a> <a href="http://www.internal/">3</a>`

func (s *linkServer) lastEncoding() string { return s.encoding.Load().(string) }

func gunzip(t *testing.T, s string) string {
	t.Helper()
	zr, err := gzip.NewReader(strings.NewReader(s))
	if err != nil {
		t.Fatalf("not gzip: %v: %.60q", err, s)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The page as the rules below leave it, for a client that asks for gw.example.
const (
	linksFixed = `<a href="http://gw.example/api/v1">1</a> <a href="http://gw.example/api/v2">2</a> <a href="http://www.internal/">3</a>`
	linksRegex = `<a href="http://gw.example/api/v1">1</a> <a href="HTTP://API.INTERNAL/v2">2</a> <a href="http://gw.example/www/">3</a>`
)

// The backend must send plain text for the replacement, while the client still
// gets the compression it asked for.
func TestSubFilterProxyCompression(t *testing.T) {
	backend := newLinkServer(t)
	host := strings.TrimPrefix(backend.URL, "http://")
	confs := map[string]string{
		"nginx": `http {
			gzip on; gzip_min_length 0;
			sub_filter_once off;
			upstream pool { server {host}; }
			map $http_host $target { default {host}; }
			server {
				listen 8080;
				proxy_buffering {buffering};
				location /fixed/ { proxy_pass {url}; sub_filter 'http://api.internal' '$scheme://$http_host/api'; }
				location /regex/ { proxy_pass http://pool; sub_filter 'http://(?<name>[a-z]+)\.internal' 'http://$http_host/$name' regex; }
				location /dynamic/ { proxy_pass http://$target; subs_filter '(http)://([a-z]+)\.internal' '$1://$http_host/$2' r; }
				location /own/ { proxy_pass {url}; proxy_set_header accept-encoding gzip; sub_filter internal X; }
				location /none/ { proxy_pass {url}; proxy_set_header Accept-Encoding ""; sub_filter 'http://api.internal' '$scheme://$http_host/api'; }
				location /plain/ { proxy_pass {url}; }
			}
		}`,
		"yaml": `http:
  gzip: {enabled: true, min_length: "0"}
  sub_filter_once: false
  upstreams: {pool: {servers: [{address: "{host}"}]}}
  maps: [{source: $http_host, target: $target, cases: {default: "{host}"}}]
  servers:
    - listen: [8080]
      proxy_buffering: {buffering}
      locations:
        - {path: /fixed/, proxy_pass: "{url}", sub_filters: {from: "http://api.internal", to: "$scheme://$http_host/api"}}
        - {path: /regex/, proxy_pass: "http://pool", sub_filters: [{from: 'http://(?<name>[a-z]+)\.internal', to: "http://$http_host/$name", regex: true}]}
        - {path: /dynamic/, proxy_pass: "http://$target", sub_filters: [{from: '(http)://([a-z]+)\.internal', to: "$1://$http_host/$2", match: regex}]}
        - {path: /own/, proxy_pass: "{url}", proxy_set_header: {accept-encoding: gzip}, sub_filters: [{from: internal, to: X}]}
        - {path: /none/, proxy_pass: "{url}", proxy_set_header: {Accept-Encoding: ""}, sub_filters: [{from: "http://api.internal", to: "$scheme://$http_host/api"}]}
        - {path: /plain/, proxy_pass: "{url}"}
`,
	}
	for name, conf := range confs {
		for _, buffering := range []string{"on", "off"} {
			value := buffering
			if name == "yaml" {
				value = fmt.Sprint(buffering == "on")
			}
			t.Run(name+"/buffering="+buffering, func(t *testing.T) {
				inst := buildSub(t, expand(conf, "host", host, "url", backend.URL, "buffering", value))
				for _, c := range []struct{ path, accept, encoding, want string }{
					{"/fixed/", "gzip, deflate, br, zstd", "none", linksFixed},
					{"/fixed/", "", "none", linksFixed},
					{"/regex/", "gzip, br", "none", linksRegex},
					{"/regex/", "", "none", linksRegex},
					{"/dynamic/", "gzip, br", "none", linksRegex},
					{"/none/", "gzip, br", "none", linksFixed},
					{"/own/", "gzip, br", "gzip", linkPage}, // compressed because the configuration says so
					{"/plain/", "gzip, br", "gzip, br", linkPage},
				} {
					var header []string
					if c.accept != "" {
						header = []string{"Accept-Encoding", c.accept}
					}
					w := ask(inst, "gw.example", c.path, header...)
					body, h := w.Body.String(), w.Result().Header
					if got := backend.lastEncoding(); got != c.encoding {
						t.Errorf("%s: backend got Accept-Encoding %q, want %q", c.path, got, c.encoding)
					}
					if (h.Get("Content-Encoding") == "gzip") != (c.accept != "") {
						t.Fatalf("%s for %q: header %v", c.path, c.accept, h)
					}
					if c.accept != "" {
						body = gunzip(t, body)
					}
					if w.Code != 200 || body != c.want {
						t.Errorf("%s for %q: %d %q, want %q", c.path, c.accept, w.Code, body, c.want)
					}
					if replaced := c.want != linkPage; (h.Get("ETag") == "") != replaced || (h.Get("Last-Modified") == "") != replaced {
						t.Errorf("%s: ETag %q, Last-Modified %q", c.path, h.Get("ETag"), h.Get("Last-Modified"))
					}
				}
			})
		}
	}
}

// buildSub builds conf, in nginx syntax or YAML, after checking it like -t.
func buildSub(t *testing.T, conf string) *Instance {
	t.Helper()
	cfg := loadConf(t, conf)
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	inst, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inst.Shutdown(context.Background()) })
	return inst
}

func loadConf(t *testing.T, conf string) *config.Config {
	t.Helper()
	name := "crest.conf"
	if strings.HasPrefix(conf, "http:") {
		name = "crest.yml"
	}
	cfg, err := config.LoadBytes(filepath.Join(t.TempDir(), name), []byte(conf))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSubFilterScopes(t *testing.T) {
	backend := newLinkServer(t)
	confs := []string{`http {
		sub_filter http://api.internal A;
		sub_filter_types text/css;
		server {
			listen 8080; server_name one;
			location / { proxy_pass {url}; }
			location /all/ { proxy_pass {url}; sub_filter_once off; sub_filter_types *; sub_filter_last_modified on; }
			location /own/ { proxy_pass {url}; sub_filter www B; }
		}
		server {
			listen 8080; server_name two;
			subs_filter .internal C;
			sub_filter_once off;
			location / { proxy_pass {url}; }
			location /own/ { proxy_pass {url}; sub_filter .internal D; location /own/once { proxy_pass {url}; sub_filter_once on; } }
		}
	}`, `http:
  sub_filters: [{from: "http://api.internal", to: A}]
  sub_filter_types: [text/css]
  servers:
    - listen: [8080]
      server_name: [one]
      locations:
        - {path: /, proxy_pass: "{url}"}
        - {path: /all/, proxy_pass: "{url}", sub_filter_once: false, sub_filter_types: ["*"], sub_filter_last_modified: true}
        - {path: /own/, proxy_pass: "{url}", sub_filters: [{from: www, to: B}]}
    - listen: [8080]
      server_name: [two]
      sub_filters: [{from: .internal, to: C, match: exact, once: false}]
      sub_filter_once: false
      locations:
        - {path: /, proxy_pass: "{url}"}
        - {path: /own/, proxy_pass: "{url}", sub_filters: [{from: .internal, to: D}]}
        - {path: /own/once, proxy_pass: "{url}", sub_filters: [{from: .internal, to: D}], sub_filter_once: true}
`}
	once := strings.Replace(linkPage, "http://api.internal", "A", 1)
	for _, conf := range confs {
		inst := buildSub(t, expand(conf, "url", backend.URL))
		for _, c := range []struct {
			host, path, want string
			lastModified     bool
		}{
			{"one", "/", once, false},
			{"one", "/a.css", once, false},
			{"one", "/a.json", linkPage, true},
			{"one", "/missing", once, false}, // the backend's own error page
			{"one", "/all/a.json", strings.Replace(once, "HTTP://API.INTERNAL", "A", 1), true},
			{"one", "/own/", strings.Replace(linkPage, "www", "B", 1), false},
			{"two", "/", strings.ReplaceAll(linkPage, ".internal", "C"), false},
			{"two", "/own/", strings.ReplaceAll(strings.ReplaceAll(linkPage, ".internal", "D"), ".INTERNAL", "D"), false},
			{"two", "/own/once", strings.Replace(linkPage, ".internal", "D", 1), false},
		} {
			w := ask(inst, c.host, c.path)
			if got := w.Body.String(); got != c.want {
				t.Errorf("%.5s: %s%s: %q, want %q", conf, c.host, c.path, got, c.want)
			}
			if lm := w.Header().Get("Last-Modified") != ""; lm != c.lastModified {
				t.Errorf("%.5s: %s%s: Last-Modified %q", conf, c.host, c.path, w.Header().Get("Last-Modified"))
			}
		}
	}
}

// Captures of server_name, location and rewrite are available to fixed text; a
// map is evaluated while the proxy is still at work, which -race watches.
func TestSubFilterVariables(t *testing.T) {
	backend := newLinkServer(t)
	inst := buildSub(t, expand(`http {
		map $tenant $brand { default "none"; ~^(ac)me$ "Brand-$1"; }
		server {
			listen 8080;
			server_name ~^(?<tenant>[^.]+)\.example$;
			sub_filter_once off;
			location ~ ^/(\w+)/ { proxy_pass {url}; sub_filter 'http://api.internal' '$tenant:$1:$brand:$uri'; }
			location / { proxy_pass {url}; sub_filter '//(\w+)\.internal' '$1+$tenant+$2+$brand' regex_i; }
		}
	}`, "url", backend.URL))
	if got, want := ask(inst, "acme.example", "/shop/x").Body.String(), "acme:shop:Brand-ac:/shop/x"; strings.Count(got, want) != 2 {
		t.Errorf("fixed text: %q, want %q in it twice", got, want)
	}
	if got, want := ask(inst, "acme.example", "/").Body.String(), "http:API+acme++Brand-ac/v2"; !strings.Contains(strings.Replace(got, "HTTP", "http", 1), want) {
		t.Errorf("regex: %q, want %q in it", got, want)
	}
}

// Text of an event stream arrives as soon as it is sent.
func TestSubFilterProxyStreaming(t *testing.T) {
	more := make(chan bool)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range []string{"data: inter", "nal\n\n", "data: internal\n\n"} {
			io.WriteString(w, part)
			w.(http.Flusher).Flush()
			<-more
		}
	}))
	defer backend.Close()
	defer close(more)
	for _, buffering := range []string{"on", "off"} {
		ts := serveConf(t, expand(`http { server { listen 8080; location / {
			proxy_pass {url}; proxy_buffering {buffering};
			sub_filter internal public; sub_filter_types text/event-stream; sub_filter_once off;
		} } }`, "url", backend.URL, "buffering", buffering))
		resp, err := ts.Client().Get(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"data: ", "public\n\n", "data: public\n\n"} {
			got := make([]byte, len(want))
			timer := time.AfterFunc(10*time.Second, func() { resp.Body.Close() })
			_, err := io.ReadFull(resp.Body, got)
			timer.Stop()
			if err != nil || string(got) != want {
				t.Fatalf("buffering %s: got %q, %v, want %q", buffering, got, err, want)
			}
			more <- true
		}
		resp.Body.Close()
	}
}

func TestSubFilterStatic(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "index.html"), "<title>Old</title>")
	mustWrite(t, filepath.Join(dir, "a.txt"), "Old text")
	mustWrite(t, filepath.Join(dir, "pre.html"), "Old, not compressed")
	mustWrite(t, filepath.Join(dir, "pre.html.gz"), "precompressed Old")
	for _, conf := range []string{
		`http { server { listen 8080; root "{dir}"; gzip_static on; sub_filter old New; } }`, // no location at all
		`http { server { listen 8080; location / { root "{dir}"; gzip_static on; sub_filter '(?i)old' New regex; } } }`,
		"http:\n  servers:\n    - {listen: [8080], root: \"{dir}\", gzip_static: true, sub_filters: {from: old, to: New}}\n",
	} {
		ts := serveConf(t, expand(conf, "dir", dir))
		resp := wantBody(t, ts, "GET", "/", 200, "<title>New</title>")
		head := wantBody(t, ts, "HEAD", "/", 200, "")
		for _, h := range []http.Header{resp.Header, head.Header} {
			if h.Get("Accept-Ranges") != "" || h.Get("Last-Modified") != "" || h.Get("Etag") != "" {
				t.Errorf("header of the original left: %v", h)
			}
		}
		if n := head.Header.Get("Content-Length"); n != "" {
			t.Errorf("HEAD: Content-Length %q is the length of the original", n)
		}
		resp = wantBody(t, ts, "GET", "/a.txt", 200, "Old text")
		if resp.Header.Get("Content-Length") != "8" || resp.Header.Get("Last-Modified") == "" {
			t.Errorf("header of another type changed: %v", resp.Header)
		}
		// a Range must not get around the replacement
		resp = wantBody(t, ts, "GET", "/index.html", 200, "<title>New</title>", "Range", "bytes=0-9")
		if resp.Header.Get("Content-Range") != "" || resp.Header.Get("Accept-Ranges") != "" {
			t.Errorf("header of a part: %v", resp.Header)
		}
		resp = wantBody(t, ts, "GET", "/pre.html", 200, "precompressed Old", "Accept-Encoding", "gzip")
		if resp.Header.Get("Content-Encoding") != "gzip" || resp.Header.Get("Content-Length") != "17" {
			t.Errorf("header of a precompressed file changed: %v", resp.Header)
		}
	}
}

// The cache keeps the original, so one entry serves requests with other replacements.
func TestSubFilterCache(t *testing.T) {
	backend := newLinkServer(t)
	php := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string {
		return fcgitest.OK("Content-Type: text/html", linkPage)
	})
	for name, pass := range map[string]string{
		"proxy":   "proxy_cache zone; proxy_cache_valid 1m; proxy_pass " + backend.URL,
		"fastcgi": "fastcgi_cache zone; fastcgi_cache_valid 1m; fastcgi_pass " + php.Addr,
	} {
		for _, rule := range []string{
			"sub_filter 'http://api.internal' '$http_x_site/api'",
			`sub_filter 'http://(api)[.]internal' '$http_x_site/$1' regex_i`,
		} {
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				inst := buildSub(t, expand(`http {
					proxy_cache_path "{dir}" keys_zone=zone:1m;
					gzip on; gzip_min_length 0; sub_filter_once off;
					server { listen 8080; location / { {rule}; {pass}; } }
				}`, "dir", dir, "rule", rule, "pass", pass))
				for i, site := range []string{"http://one", "http://two", "http://one"} {
					w := ask(inst, "", "/", "X-Site", site, "Accept-Encoding", "gzip")
					status := "HIT"
					if i == 0 {
						status = "MISS"
					}
					if got := w.Header().Get("X-Cache-Status"); got != status {
						t.Errorf("request %d: cache status %q, want %q", i, got, status)
					}
					want := strings.ReplaceAll(strings.ReplaceAll(linkPage, "http://api.internal", site+"/api"), "HTTP://API.INTERNAL", site+"/api")
					if strings.Contains(rule, "$1") {
						want = strings.Replace(want, "/api/v2", "/API/v2", 1)
					}
					if got := gunzip(t, w.Body.String()); got != want {
						t.Errorf("request %d: %q, want %q", i, got, want)
					}
				}
				entries, _ := filepath.Glob(filepath.Join(dir, "entry-*"))
				if len(entries) != 1 {
					t.Fatalf("cache files %q", entries)
				}
				if b, _ := os.ReadFile(entries[0]); string(b) != linkPage {
					t.Errorf("cached %q", b)
				}
			})
		}
	}
}

// Neither a file, a backend nor PHP learns of a Range, whatever else the client sends
// with it. The access log still does.
func TestSubFilterHidesRange(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.html"), "Old text")
	seen := func(names string) string { return "Old text" + names }
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, seen(r.Header.Get("Range")+r.Header.Get("If-Range")))
	}))
	defer backend.Close()
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		return fcgitest.OK("Content-Type: text/html", seen(r.Params["HTTP_RANGE"]+r.Params["HTTP_IF_RANGE"]))
	})
	logFile := filepath.Join(dir, "access.log")
	ts := serveConf(t, expand(`http { log_format range "$http_range"; access_log "{log}" range;
		server { listen 8080; root "{dir}"; sub_filter old New;
			location /proxy { proxy_pass {url}; proxy_set_header Range $http_range; }
			location /php { fastcgi_pass {php}; }
		} }`, "log", logFile, "dir", dir, "url", backend.URL, "php", php.Addr))
	for _, path := range []string{"/a.html", "/proxy", "/php"} {
		for _, extra := range [][]string{
			nil, {"If-Range", `"x"`}, {"Connection", "Upgrade", "Upgrade", "websocket"},
		} {
			wantBody(t, ts, "GET", path, 200, "New text", append([]string{"Range", "bytes=0-3"}, extra...)...)
		}
	}
	if b, _ := os.ReadFile(logFile); strings.Count(string(b), "bytes=0-3\n") != 9 {
		t.Errorf("access log:\n%s", b)
	}
}

func TestSubFilterFastCGI(t *testing.T) {
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		enc, ok := r.Params["HTTP_ACCEPT_ENCODING"]
		return fcgitest.OK("Content-Type: text/html", fmt.Sprintf("Old page, encoding %q %v", enc, ok))
	})
	for _, conf := range []string{`http { server { listen 8080;
		location / { fastcgi_pass {php}; sub_filter old New; }
		location /own/ { fastcgi_pass {php}; sub_filter old New; fastcgi_param HTTP_ACCEPT_ENCODING br; }
		location /plain/ { fastcgi_pass {php}; }
	} }`, `http:
  servers:
    - listen: [8080]
      locations:
        - {path: /, fastcgi_pass: "{php}", sub_filters: [{from: old, to: New}]}
        - {path: /own/, fastcgi_pass: "{php}", sub_filters: [{from: old, to: New}], fastcgi_params: {HTTP_ACCEPT_ENCODING: br}}
        - {path: /plain/, fastcgi_pass: "{php}"}
`} {
		ts := serveConf(t, expand(conf, "php", php.Addr))
		wantBody(t, ts, "GET", "/a.php", 200, `New page, encoding "" false`, "Accept-Encoding", "gzip")
		wantBody(t, ts, "GET", "/own/a.php", 200, `New page, encoding "br" true`, "Accept-Encoding", "gzip")
		wantBody(t, ts, "GET", "/plain/a.php", 200, `Old page, encoding "gzip" true`, "Accept-Encoding", "gzip")
	}
}

// Built-in error pages are crest's own and stay as they are; the site's error_page
// is a page like any other.
func TestSubFilterErrorPages(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "oops.html"), "<h1>crest failed</h1>")
	backend := newLinkServer(t)
	for _, rule := range []string{`sub_filter crest X`, `sub_filter '(?s).+' X regex`} {
		conf := expand(`http {
			{rule}; sub_filter_once off; sub_filter_types *; gzip on; gzip_min_length 0;
			server {
				listen 8080; root "{dir}";
				error_page 503 /oops.html;
				location /down { proxy_pass http://{dead}; }
				location /php { fastcgi_pass {dead}; }
				location /missing { proxy_pass {url}; proxy_intercept_errors on; }
				location /denied { deny all; }
				location /busy { return 503; }
				location /text { return 404 "crest text"; }
			}
		}`, "rule", rule, "dir", dir, "dead", freeAddr(t), "url", backend.URL)
		ts := serveConf(t, conf)
		for path, code := range map[string]int{"/down": 502, "/php": 502, "/missing": 404, "/denied": 403, "/no-file": 404} {
			resp, body := fetchPlain(t, ts, "GET", path, "Accept-Encoding", "gzip")
			wantBuiltin(t, resp, body, code)
			if resp, _ := fetchPlain(t, ts, "HEAD", path); resp.StatusCode != code || resp.Header.Get("Content-Length") == "" {
				t.Errorf("HEAD %s: %d %v", path, resp.StatusCode, resp.Header)
			}
		}
		page, text := "<h1>X failed</h1>", "X text"
		if strings.Contains(rule, "regex") {
			page, text = "X", "X"
		}
		wantBody(t, ts, "GET", "/busy", 503, page)
		wantBody(t, ts, "GET", "/text", 404, text)
	}
}

func TestSubFilterWebSocket(t *testing.T) {
	be := wsBackend(t)
	for _, rule := range []string{"sub_filter WSDATA X", "sub_filter WSDATA X regex"} {
		status, rest := wsHandshake(t, buildInstance(t, expand(`http { {rule}; sub_filter_types *; gzip on; server { listen 0;
			location / { proxy_pass http://{be}; proxy_set_header Upgrade $http_upgrade; proxy_set_header Connection upgrade; } } }`,
			"rule", rule, "be", be)))
		if !strings.Contains(status, "101") || !strings.Contains(rest, "WSDATA") {
			t.Errorf("%s: %q, then %q", rule, status, rest)
		}
	}
}

// An invalid expression is an error wherever it is written, even if no location
// uses it.
func TestSubFilterValidateRegex(t *testing.T) {
	for _, conf := range []string{
		`http { sub_filter '(' x regex; server { sub_filter a b; location / { return 204; } } }`,
		`http { server { sub_filter '(' x regex_i; location / { sub_filter a b; return 204; } } }`,
		`http { server { location / { subs_filter '(' x r; return 204; } } }`,
		`http { server { location / { subs_filter '(?<=a)b' x r; } } }`,
		"http:\n  sub_filters: {from: '(', to: x, regex: true}\n  servers:\n    - {listen: [80], sub_filters: {from: a, to: b}}\n",
		"http:\n  servers:\n    - listen: [80]\n      locations:\n        - {path: /, sub_filters: [{from: '(', to: x, match: regex_i}]}\n",
	} {
		if err := Validate(loadConf(t, conf)); err == nil || !strings.Contains(err.Error(), "sub_filter (line ") || !strings.Contains(err.Error(), "invalid regex") {
			t.Errorf("%s: %v", conf, err)
		}
	}
}
