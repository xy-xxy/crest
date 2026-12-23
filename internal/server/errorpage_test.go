package server

import (
	"compress/gzip"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"crest/internal/handler"
)

// fetchPlain sends one request and returns the response with its body read. The
// client neither follows redirects nor undoes gzip, so tests see what was sent.
func fetchPlain(t *testing.T, ts *httptest.Server, method, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Body, req.ContentLength = io.NopCloser(strings.NewReader("0123456789")), 10
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	tr := &http.Transport{DisableCompression: true}
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: reading body: %v", method, path, err)
	}
	for _, h := range []string{handler.InternalErrorHeader, handler.PassErrorHeader} {
		if v := resp.Header.Get(h); v != "" {
			t.Errorf("%s %s: internal marker %s leaked: %q", method, path, h, v)
		}
	}
	return resp, string(body)
}

// serveConf runs a config (nginx syntax, or YAML when it starts with "http:").
func serveConf(t *testing.T, conf string) *httptest.Server {
	t.Helper()
	var inst *Instance
	if strings.HasPrefix(conf, "http:") {
		inst = buildFromYAML(t, conf)
	} else {
		inst = buildInstance(t, conf)
	}
	ts := httptest.NewServer(inst.Addrs[0])
	t.Cleanup(func() {
		ts.Close()
		inst.Shutdown(context.Background())
	})
	return ts
}

func wantBuiltin(t *testing.T, resp *http.Response, body string, code int) {
	t.Helper()
	if resp.StatusCode != code || body != RenderErrorPage(code, resp.Header.Get("Server")) {
		t.Errorf("got %d %.80q, want the built-in %d page", resp.StatusCode, body, code)
	}
	if ct := resp.Header.Values("Content-Type"); len(ct) != 1 || ct[0] != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length = %q, body has %d bytes", cl, len(body))
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		t.Errorf("Content-Encoding = %q on an uncompressed page", ce)
	}
}

// checkErrorPageIcons checks the page's three drawings: the brand mark, the
// status badge in the colour of its class, and the mark beside the hint.
func checkErrorPageIcons(t *testing.T, code int, page string) {
	t.Helper()
	parts := strings.Split(page, "<svg")
	if len(parts) != 4 {
		t.Fatalf("%d: page has %d SVGs, want 3", code, len(parts)-1)
	}
	for i, part := range parts[1:] {
		svg, _, closed := strings.Cut(part, "</svg>")
		if !closed {
			t.Errorf("%d: SVG %d is not closed", code, i)
		}
		var v struct {
			ViewBox string     `xml:"viewBox,attr"`
			Hidden  string     `xml:"aria-hidden,attr"`
			Shapes  []struct{} `xml:",any"`
		}
		if err := xml.Unmarshal([]byte("<svg"+svg+"</svg>"), &v); err != nil {
			t.Errorf("%d: SVG %d is malformed: %v", code, i, err)
		}
		if v.ViewBox != "0 0 24 24" || v.Hidden != "true" || len(v.Shapes) == 0 {
			t.Errorf("%d: SVG %d = %+v", code, i, v)
		}
	}
	tone, other := "warn", "danger"
	if code >= 500 {
		tone, other = other, tone
	}
	if !strings.Contains(page, `<span class="badge `+tone+`"><svg`) || strings.Contains(page, `class="badge `+other) {
		t.Errorf("%d: the badge is not styled %q", code, tone)
	}
	if icon := errorTextFor(code).icon; icon == "" || !strings.Contains(parts[2], ">"+icon+"</svg></span>") {
		t.Errorf("%d: the badge lacks the status icon %q", code, icon)
	}
}

func TestRenderErrorPage(t *testing.T) {
	seen := map[string]int{}
	icons := map[string]int{}
	sharesIcon := map[int]int{414: 400, 501: 500}
	for _, code := range []int{400, 401, 403, 404, 405, 408, 413, 414, 429, 500, 501, 502, 503, 504} {
		page := RenderErrorPage(code, "crest")
		text, ok := errorTexts[code]
		if !ok || text.title == "" || text.hint == "" {
			t.Errorf("%d has no text of its own", code)
		}
		if prev := seen[text.title]; prev != 0 {
			t.Errorf("%d and %d share the title %q", prev, code, text.title)
		}
		seen[text.title] = code
		if prev := icons[text.icon]; prev != sharesIcon[code] {
			t.Errorf("%d has the icon of %d, want that of %d (0: its own)", code, prev, sharesIcon[code])
		}
		if icons[text.icon] == 0 {
			icons[text.icon] = code
		}
		checkErrorPageIcons(t, code, page)
		for _, want := range []string{
			fmt.Sprintf("<title>%d %s</title>", code, http.StatusText(code)),
			fmt.Sprintf(`<p class="code">%d</p>`, code), text.title, text.hint,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("%d: page lacks %q", code, want)
			}
		}
		if len(page) < 1200 || len(page) > 4500 {
			t.Errorf("%d: page is %d bytes", code, len(page))
		}
		// the only URL allowed is the SVG namespace: no external request
		if rest := strings.ReplaceAll(page, "http://www.w3.org/2000/svg", ""); strings.Contains(rest, "//") {
			t.Errorf("%d: page refers to an external URL", code)
		}
		// nor a relative one; the only link is the inline favicon
		if strings.Count(page, "href=") != 1 || strings.Contains(page, "src=") || strings.Contains(page, "url(") {
			t.Errorf("%d: page loads another resource", code)
		}
	}
	for code, want := range map[int]string{
		418: "请求未能完成", 499: "请求未能完成", 505: "服务器无法完成请求", 599: "服务器无法完成请求",
	} {
		page := RenderErrorPage(code, "crest")
		if !strings.Contains(page, want) {
			t.Errorf("%d: page lacks the fallback text %q", code, want)
		}
		checkErrorPageIcons(t, code, page)
	}
	if page := RenderErrorPage(499, "crest"); !strings.Contains(page, "<title>499 Error</title>") {
		t.Error("a code without a standard phrase must read Error")
	}
	if page := RenderErrorPage(404, `a<b>"c"`); strings.Contains(page, "<b>") {
		t.Error("the server header is not escaped")
	}
}

func TestBuiltinErrorPageServerTokens(t *testing.T) {
	defer func(v string) { Version = v }(Version)
	Version = "9.8.7"
	for _, tc := range []struct{ http, server, want string }{
		{"", "", "crest/" + Version},
		{"server_tokens off;", "", "crest"},
		{"server_tokens off;", "server_tokens on;", "crest/" + Version},
		{"", "server_tokens off;", "crest"},
	} {
		ts := serveConf(t, fmt.Sprintf(`http { access_log off; error_log stderr crit; %s
    server { listen 8080; %s location / { return 404; } } }`, tc.http, tc.server))
		resp, body := fetchPlain(t, ts, "GET", "/")
		wantBuiltin(t, resp, body, 404)
		if !strings.Contains(body, "<footer>"+tc.want+"</footer>") {
			t.Errorf("%q %q: page is not signed %q", tc.http, tc.server, tc.want)
		}
		if tc.want == "crest" && strings.Contains(body, Version) {
			t.Error("server_tokens off leaks the version")
		}
	}
}

// TestBuiltinErrorPageNoVHost covers a request no server block takes.
func TestBuiltinErrorPageNoVHost(t *testing.T) {
	inst := buildInstance(t, `http { access_log off; server_tokens off; server { listen 8080; } }`)
	defer inst.Shutdown(context.Background())
	a := inst.Addrs[0]
	a.plainGroup, a.sslGroup = nil, nil
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/", nil))
	if w.Code != 404 || w.Body.String() != RenderErrorPage(404, "crest") {
		t.Errorf("got %d %.80q", w.Code, w.Body.String())
	}
}

// ownErrorsConf has one path per way crest raises an error itself. Most sit in
// front of a healthy backend: the request matches a proxy location, yet the
// error is not the upstream's.
func ownErrorsConf(t *testing.T, serverLines string) string {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "backend")
	}))
	t.Cleanup(backend.Close)
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "custom.html"), "<h1>custom page</h1>")
	mustWrite(t, filepath.Join(dir, "a.txt"), "AAA")
	mustWrite(t, filepath.Join(dir, "htpasswd"), "admin:$apr1$saltsalt$AVDPWMuMvN31vdabhs8HK1\n")
	if err := os.Mkdir(filepath.Join(dir, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer("{B}", backend.URL, "{D}", filepath.ToSlash(dir), "{S}", serverLines).Replace(`
http {
    access_log off;
    error_log stderr crit;
    limit_req_zone $uri zone=req:1m rate=1r/m;
    server {
        listen 8080;
        root "{D}";
        {S}
        location = /custom.html { }
        location /deny/ { deny all; proxy_pass {B}; }
        location /auth/ { auth_basic "Zone"; auth_basic_user_file "{D}/htpasswd"; proxy_pass {B}; }
        location /referer/ { valid_referers example.com; proxy_pass {B}; }
        location /body/ { client_max_body_size 5; proxy_pass {B}; }
        location /limit/ { limit_req zone=req; proxy_pass {B}; }
        location /down/ { proxy_pass http://127.0.0.1:1; }
        location /return400 { return 400; }
        location /return503 { return 503; }
        location /try/ { try_files /nonexistent =404; }
        location /named/ { try_files /nonexistent @nowhere; }
    }
}`)
}

type ownError struct {
	method, path string
	code         int
	header       []string // request header
	keep, value  string   // response header that belongs to the error
}

var ownErrors = []ownError{
	{method: "GET", path: "/deny/x", code: 403},
	{method: "GET", path: "/auth/x", code: 401, keep: "Www-Authenticate", value: `Basic realm="Zone"`},
	{method: "GET", path: "/referer/x", code: 403},
	{method: "POST", path: "/body/x", code: 413},
	{method: "GET", path: "/limit/x", code: 503},
	{method: "GET", path: "/down/x", code: 502},
	{method: "GET", path: "/return400", code: 400},
	{method: "GET", path: "/return503", code: 503},
	{method: "GET", path: "/try/x", code: 404},
	{method: "GET", path: "/named/x", code: 500},
	{method: "GET", path: "/missing", code: 404},
	{method: "GET", path: "/dir/", code: 403},
	{method: "POST", path: "/a.txt", code: 405, keep: "Allow", value: "GET, HEAD"},
	{method: "GET", path: "/a.txt", code: 416, header: []string{"Range", "bytes=99-"}, keep: "Content-Range", value: "bytes */3"},
}

func TestOwnErrorsUseBuiltinPage(t *testing.T) {
	// The strictest setting for each: interception off must not matter, and
	// gzip must not label the uncompressed page.
	for _, lines := range []string{"", "proxy_intercept_errors off; gzip on; gzip_types *; gzip_min_length 0;"} {
		ts := serveConf(t, ownErrorsConf(t, lines))
		fetchPlain(t, ts, "GET", "/limit/x") // takes the only token
		for _, tc := range ownErrors {
			t.Run(fmt.Sprintf("gzip=%t%s_%d", lines != "", tc.path, tc.code), func(t *testing.T) {
				header := append([]string{"Accept-Encoding", "gzip"}, tc.header...)
				resp, body := fetchPlain(t, ts, tc.method, tc.path, header...)
				wantBuiltin(t, resp, body, tc.code)
				for _, k := range []string{"X-Content-Type-Options", "Last-Modified", "Accept-Ranges", "Vary"} {
					if v := resp.Header.Get(k); v != "" {
						t.Errorf("header of the replaced body left behind: %s: %s", k, v)
					}
				}
				if tc.keep != "" && resp.Header.Get(tc.keep) != tc.value {
					t.Errorf("%s = %q, want %q", tc.keep, resp.Header.Get(tc.keep), tc.value)
				}
			})
		}
	}
}

func TestOwnErrorsUseConfiguredPage(t *testing.T) {
	ts := serveConf(t, ownErrorsConf(t, "error_page 400 401 403 404 405 413 416 500 502 503 /custom.html;"))
	fetchPlain(t, ts, "GET", "/limit/x")
	for _, tc := range ownErrors {
		t.Run(tc.path, func(t *testing.T) {
			header := tc.header
			if header == nil {
				// about the original URI; it must not turn the page into an
				// empty response
				header = []string{"If-Modified-Since", "Fri, 01 Jan 2100 00:00:00 GMT"}
			}
			resp, body := fetchPlain(t, ts, tc.method, tc.path, header...)
			if resp.StatusCode != tc.code || body != "<h1>custom page</h1>" {
				t.Errorf("got %d %.80q, want %d and the custom page", resp.StatusCode, body, tc.code)
			}
			if tc.code == 401 && resp.Header.Get("Www-Authenticate") != tc.value {
				t.Error("401 lost its challenge")
			}
		})
	}
}

func TestBuiltinErrorPageHead(t *testing.T) {
	ts := serveConf(t, ownErrorsConf(t, ""))
	for _, path := range []string{"/missing", "/deny/x", "/down/x", "/return400"} {
		get, body := fetchPlain(t, ts, "GET", path)
		head, headBody := fetchPlain(t, ts, "HEAD", path)
		if head.StatusCode != get.StatusCode || headBody != "" {
			t.Errorf("%s: HEAD gave %d with %d body bytes", path, head.StatusCode, len(headBody))
		}
		if cl := head.Header.Get("Content-Length"); cl != strconv.Itoa(len(body)) {
			t.Errorf("%s: HEAD Content-Length = %q, GET body has %d bytes", path, cl, len(body))
		}
		if ct := head.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("%s: HEAD Content-Type = %q", path, ct)
		}
	}
	// net/http drops a HEAD body on its own; make sure none is written at all
	w := httptest.NewRecorder()
	writeErrorPage(w, httptest.NewRequest("HEAD", "/", nil), 404, "crest")
	if w.Body.Len() != 0 {
		t.Errorf("HEAD wrote %d body bytes", w.Body.Len())
	}
}

// TestBuiltinErrorPageKeepsAddHeader: "always" headers survive, including one
// that http.Error happens to set too.
func TestBuiltinErrorPageKeepsAddHeader(t *testing.T) {
	ts := serveConf(t, ownErrorsConf(t, `
        add_header X-Frame-Options DENY always;
        add_header X-Content-Type-Options nosniff always;
        add_header Cache-Control no-store always;
        add_header X-Only-Success yes;`))
	for path, code := range map[string]int{"/missing": 404, "/down/x": 502, "/return400": 400} {
		resp, body := fetchPlain(t, ts, "GET", path)
		wantBuiltin(t, resp, body, code)
		for k, want := range map[string]string{"X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-store"} {
			if got := resp.Header.Values(k); len(got) != 1 || got[0] != want {
				t.Errorf("%s: %s = %q, want one %q", path, k, got, want)
			}
		}
		if resp.Header.Get("X-Only-Success") != "" {
			t.Errorf("%s: add_header without always applied to an error", path)
		}
	}
}

func TestReturnTextIsNeverReplaced(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "custom.html"), "custom page")
	for _, format := range []string{"nginx", "yaml"} {
		for _, custom := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/error_page=%t", format, custom), func(t *testing.T) {
				var conf string
				if format == "nginx" {
					page := ""
					if custom {
						page = "error_page 400 403 500 /custom.html;"
					}
					conf = fmt.Sprintf(`http { access_log off; error_log stderr crit; proxy_intercept_errors on;
    server { listen 8080; root %q; %s
        location = /text { return 403 "manual rule"; }
        location = /empty { return 500 $arg_missing; }
        location = /bare { return 400; }
        location = /none { return 204; }
    } }`, filepath.ToSlash(dir), page)
				} else {
					page := ""
					if custom {
						page = "\n      error_pages: [{codes: [400, 403, 500], uri: /custom.html}]"
					}
					conf = fmt.Sprintf(`http:
  access_log: {off: true}
  proxy_intercept_errors: true
  servers:
    - listen: [8080]
      root: %q%s
      locations:
        - {path: /text, match: exact, return: {code: 403, body: manual rule}}
        - {path: /empty, match: exact, return: {code: 500, body: $arg_missing}}
        - {path: /bare, match: exact, return: {code: 400}}
        - {path: /none, match: exact, return: {code: 204}}
`, filepath.ToSlash(dir), page)
				}
				ts := serveConf(t, conf)
				for _, tc := range []struct {
					path, body string
					code       int
				}{{"/text", "manual rule", 403}, {"/empty", "", 500}} {
					resp, body := fetchPlain(t, ts, "GET", tc.path)
					if resp.StatusCode != tc.code || body != tc.body || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
						t.Errorf("%s: got %d %q (%s)", tc.path, resp.StatusCode, body, resp.Header.Get("Content-Type"))
					}
				}
				resp, body := fetchPlain(t, ts, "GET", "/bare")
				if custom {
					if resp.StatusCode != 400 || body != "custom page" {
						t.Errorf("/bare: got %d %.80q, want the custom page", resp.StatusCode, body)
					}
				} else {
					wantBuiltin(t, resp, body, 400)
				}
				if resp, body := fetchPlain(t, ts, "GET", "/none"); resp.StatusCode != 204 || body != "" {
					t.Errorf("/none: got %d %q", resp.StatusCode, body)
				}
			})
		}
	}
}

// errorBackend answers /<code> with that status, as a JSON API would.
func errorBackend(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil {
			code = 200
		}
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("X-Backend", "secret")
		h.Set("ETag", `"v1"`)
		h.Set("Last-Modified", "Mon, 02 Jan 2023 00:00:00 GMT")
		h.Set("Expires", "Mon, 02 Jan 2100 00:00:00 GMT")
		h.Set("Cache-Control", "max-age=60")
		h.Set("X-Content-Type-Options", "nosniff")
		// forged markers must neither trigger nor prevent interception
		h.Set(handler.InternalErrorHeader, "1")
		h.Set(handler.PassErrorHeader, "1")
		if code == 401 {
			h.Set("WWW-Authenticate", `Bearer realm="api"`)
		}
		if r.URL.Query().Get("cookie") != "" {
			h.Set("Set-Cookie", "sid=secret")
		}
		if r.URL.Query().Get("trailer") != "" {
			h.Set("Trailer", "X-Late")
			defer h.Set("X-Late", "secret")
		}
		w.WriteHeader(code)
		if r.URL.Query().Get("abort") != "" {
			w.Write([]byte(`{"err`))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		fmt.Fprintf(w, `{"error":%d}`, code)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestProxyInterceptErrorsInheritance(t *testing.T) {
	backend := errorBackend(t)
	settings := []string{"unset", "on", "off"}
	for _, format := range []string{"nginx", "yaml"} {
		for _, global := range settings {
			for _, site := range settings {
				for _, loc := range settings {
					want := false
					for _, v := range []string{global, site, loc} {
						if v != "unset" {
							want = v == "on"
						}
					}
					t.Run(fmt.Sprintf("%s/http=%s/server=%s/location=%s", format, global, site, loc), func(t *testing.T) {
						line := func(v, indent string) string {
							switch {
							case v == "unset":
								return ""
							case format == "nginx":
								return "proxy_intercept_errors " + v + ";"
							}
							return fmt.Sprintf("%sproxy_intercept_errors: %t\n", indent, v == "on")
						}
						conf := fmt.Sprintf(`http { access_log off; error_log stderr crit; %s
    server { listen 8080; %s location / { proxy_pass %s; %s } } }`,
							line(global, ""), line(site, ""), backend.URL, line(loc, ""))
						if format == "yaml" {
							conf = fmt.Sprintf("http:\n  access_log: {off: true}\n%s  servers:\n    - listen: [8080]\n%s      locations:\n        - path: /\n          proxy_pass: %s\n%s",
								line(global, "  "), line(site, "      "), backend.URL, line(loc, "          "))
						}
						ts := serveConf(t, conf)
						resp, body := fetchPlain(t, ts, "GET", "/400")
						if want {
							wantBuiltin(t, resp, body, 400)
						} else if resp.StatusCode != 400 || body != `{"error":400}` {
							t.Errorf("upstream response changed: %d %.80q", resp.StatusCode, body)
						}
					})
				}
			}
		}
	}
}

// interceptConf proxies through every layer that could disturb the response.
func interceptConf(t *testing.T, backend, setting string) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "custom.html"), "custom page")
	return strings.NewReplacer("{B}", backend, "{D}", filepath.ToSlash(dir), "{C}", filepath.ToSlash(t.TempDir()), "{I}", setting).Replace(`
http {
    access_log off;
    error_log stderr crit;
    gzip on; gzip_types *; gzip_min_length 0;
    proxy_cache_path "{C}" keys_zone=c:1m;
    server {
        listen 8080;
        root "{D}";
        error_page 503 /custom.html;
        proxy_intercept_errors {I};
        add_header X-Always yes always;
        location = /custom.html { }
        location /plain/ { proxy_pass {B}/; }
        location /unbuffered/ { proxy_pass {B}/; proxy_buffering off; }
        location /cached/ { proxy_pass {B}/; proxy_cache c; proxy_cache_valid any 1m; }
        location /named/ { rewrite ^/named(/.*)$ $1 break; try_files /nonexistent @backend; }
        location @backend { proxy_pass {B}; }
    }
}`)
}

func TestUpstreamErrorsPassThroughByDefault(t *testing.T) {
	backend := errorBackend(t)
	ts := serveConf(t, interceptConf(t, backend.URL, "off"))
	for _, prefix := range []string{"/plain", "/unbuffered", "/cached", "/cached", "/named"} {
		for _, code := range []int{400, 401, 404, 422, 500, 503} {
			direct, wantBody := fetchDirect(t, backend, fmt.Sprintf("/%d", code))
			resp, body := fetchPlain(t, ts, "GET", fmt.Sprintf("%s/%d", prefix, code))
			if resp.StatusCode != code || body != wantBody {
				t.Errorf("%s/%d: got %d %.80q, want %q", prefix, code, resp.StatusCode, body, wantBody)
			}
			for k, want := range direct.Header {
				if k == "Date" || k == handler.InternalErrorHeader || k == handler.PassErrorHeader {
					continue
				}
				if got := resp.Header.Values(k); strings.Join(got, ",") != strings.Join(want, ",") {
					t.Errorf("%s/%d: %s = %q, upstream sent %q", prefix, code, k, got, want)
				}
			}
			if resp.Header.Get("X-Always") != "yes" {
				t.Errorf("%s/%d: add_header always missing", prefix, code)
			}
		}
	}
	// still compressed for a client that asks for it
	resp, body := fetchPlain(t, ts, "GET", "/plain/400", "Accept-Encoding", "gzip")
	zr, err := gzip.NewReader(strings.NewReader(body))
	if err != nil || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip: %v, %v", err, resp.Header)
	}
	if plain, err := io.ReadAll(zr); err != nil || string(plain) != `{"error":400}` {
		t.Errorf("gzip body: %q, %v", plain, err)
	}
}

// fetchDirect asks a backend directly; its forged markers are expected there.
func fetchDirect(t *testing.T, ts *httptest.Server, path string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestUpstreamErrorsIntercepted(t *testing.T) {
	ts := serveConf(t, interceptConf(t, errorBackend(t).URL, "on"))
	for _, prefix := range []string{"/plain", "/unbuffered", "/cached", "/cached", "/named"} {
		for _, code := range []int{400, 401, 404, 422, 500, 503} {
			for _, query := range []string{"", "?cookie=1", "?trailer=1", "?abort=1"} {
				if query == "?abort=1" && prefix == "/cached" {
					// While the cache records a response nothing has been
					// passed on yet, so a broken upstream ends the connection
					continue
				}
				path := fmt.Sprintf("%s/%d%s", prefix, code, query)
				resp, body := fetchPlain(t, ts, "GET", path, "Accept-Encoding", "gzip")
				if code == 503 { // has an error_page
					if resp.Header.Get("Content-Encoding") == "gzip" {
						zr, err := gzip.NewReader(strings.NewReader(body))
						if err != nil {
							t.Fatalf("%s: %v", path, err)
						}
						plain, _ := io.ReadAll(zr)
						body = string(plain)
					}
					if resp.StatusCode != 503 || body != "custom page" {
						t.Errorf("%s: got %d %.80q, want the custom page", path, resp.StatusCode, body)
					}
				} else {
					wantBuiltin(t, resp, body, code)
					for _, k := range []string{"Etag", "Last-Modified"} {
						if v := resp.Header.Get(k); v != "" {
							t.Errorf("%s: upstream header leaked: %s: %s", path, k, v)
						}
					}
				}
				for _, k := range []string{"X-Backend", "Set-Cookie", "Expires", "Cache-Control", "X-Content-Type-Options", "X-Cache-Status", "Trailer", "X-Late"} {
					if v := resp.Header.Get(k); v != "" {
						t.Errorf("%s: upstream header leaked: %s: %s", path, k, v)
					}
				}
				if len(resp.Trailer) != 0 {
					t.Errorf("%s: upstream trailer leaked: %v", path, resp.Trailer)
				}
				if got := resp.Header.Values("X-Always"); len(got) != 1 {
					t.Errorf("%s: add_header always = %q, want it once", path, got)
				}
				challenge := resp.Header.Get("Www-Authenticate")
				if (code == 401) != (challenge != "") {
					t.Errorf("%s: WWW-Authenticate = %q", path, challenge)
				}
			}
		}
		// successes and redirects are not errors
		for _, code := range []int{200, 302} {
			resp, body := fetchPlain(t, ts, "GET", fmt.Sprintf("%s/%d", prefix, code))
			if resp.StatusCode != code || body != fmt.Sprintf(`{"error":%d}`, code) || resp.Header.Get("X-Backend") == "" {
				t.Errorf("%s/%d changed: %d %.80q", prefix, code, resp.StatusCode, body)
			}
		}
	}
	if resp, body := fetchPlain(t, ts, "HEAD", "/plain/500"); resp.StatusCode != 500 || body != "" ||
		resp.Header.Get("Content-Length") != strconv.Itoa(len(RenderErrorPage(500, resp.Header.Get("Server")))) {
		t.Errorf("HEAD: %d, %d body bytes, headers %v", resp.StatusCode, len(body), resp.Header)
	}
	if resp, body := fetchPlain(t, ts, "POST", "/plain/503"); resp.StatusCode != 503 || body != "custom page" {
		t.Errorf("POST: got %d %.80q, want the custom page", resp.StatusCode, body)
	}
}

// TestErrorPageFallsBackToBuiltin: an error_page that cannot be served leaves
// the original error's built-in page, and never tries another error_page.
func TestErrorPageFallsBackToBuiltin(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.txt"), "AAA")
	ts := serveConf(t, fmt.Sprintf(`http {
    access_log off;
    error_log stderr crit;
    server {
        listen 8080;
        root %q;
        error_page 400 404 405 /missing.html;
        error_page 403 /loop403;
        error_page 500 @nowhere;
        error_page 502 /auth502;
        error_page 503 /text503;
        location = /bad { return 400; }
        location = /loop403 { return 403; }
        location = /boom { return 500; }
        location = /down { proxy_pass http://127.0.0.1:1; add_header X-Always yes always; }
        location = /auth502 { deny all; }
        location = /busy { return 503; }
        location = /text503 { return 200 "maintenance"; }
    }
}`, filepath.ToSlash(dir)))
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/bad", 400}, {"GET", "/none", 404}, {"GET", "/missing.html", 404}, {"POST", "/a.txt", 405},
		{"GET", "/loop403", 403}, {"GET", "/boom", 500}, {"GET", "/down", 502},
	} {
		resp, body := fetchPlain(t, ts, tc.method, tc.path)
		wantBuiltin(t, resp, body, tc.code)
		if tc.code == 405 && resp.Header.Get("Allow") != "GET, HEAD" {
			t.Error("405 lost its Allow header")
		}
		if tc.code == 502 && resp.Header.Get("X-Always") != "yes" {
			t.Error("the original location's add_header always is gone")
		}
	}
	if resp, body := fetchPlain(t, ts, "GET", "/busy"); resp.StatusCode != 503 || body != "maintenance" {
		t.Errorf("/busy: got %d %.80q", resp.StatusCode, body)
	}
}

// TestErrorPageWriterInformational: a 1xx is not the response, so the error
// that follows it must still be caught.
func TestErrorPageWriterInformational(t *testing.T) {
	w := httptest.NewRecorder()
	ew := &errorPageWriter{ResponseWriter: w}
	ew.WriteHeader(http.StatusEarlyHints)
	ew.WriteHeader(http.StatusBadGateway)
	if ew.intercepted != http.StatusBadGateway {
		t.Errorf("intercepted = %d, want 502", ew.intercepted)
	}
}
