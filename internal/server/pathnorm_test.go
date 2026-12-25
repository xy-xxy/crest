package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeMatchPath(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// root and degenerate input
		{"", "/"}, {"/", "/"}, {"//", "/"}, {"///", "/"}, {`\`, "/"}, {`\\`, "/"},
		{".", "/"}, {"..", "/"}, {"/.", "/"}, {"/..", "/"}, {"/../..", "/"},
		{"api", "/api"}, {"api/", "/api/"},
		// already normal
		{"/api", "/api"}, {"/api/", "/api/"}, {"/a/b.php", "/a/b.php"},
		// repeated slashes and backslashes
		{"//api/x", "/api/x"}, {"/api//x", "/api/x"}, {"/api//", "/api/"},
		{`/\admin\panel`, "/admin/panel"}, {`\admin`, "/admin"}, {`/admin\`, "/admin/"},
		{`/admin/\`, "/admin/"}, {`/a\/\b`, "/a/b"},
		// dot segments; one at the end names a directory (RFC 3986 5.2.4)
		{"/a/./b/../c", "/a/c"}, {"/a/../admin", "/admin"}, {`/a\..\admin`, "/admin"},
		{"/../admin", "/admin"}, {"/api/..", "/"}, {"/api/../", "/"},
		{"/api/.", "/api/"}, {"/api/./", "/api/"}, {"/a/b/..", "/a/"}, {`/a/b\..`, "/a/"},
		// dots that are part of a name
		{"/a/...", "/a/..."}, {"/a/b..", "/a/b.."}, {"/a/.b", "/a/.b"}, {"/..;/a", "/..;/a"},
	} {
		got := normalizeMatchPath(c.in)
		if got != c.want {
			t.Errorf("normalizeMatchPath(%q) = %q, want %q", c.in, got, c.want)
		}
		if again := normalizeMatchPath(got); again != got {
			t.Errorf("not idempotent: %q -> %q -> %q", c.in, got, again)
		}
	}
	// what a client sends percent-encoded arrives decoded
	for raw, want := range map[string]string{
		"/%5Cadmin%5cpanel": "/admin/panel", "/%2Fadmin": "/admin",
		"/a/%2e%2e/admin": "/admin", "/a%5C..%5Cadmin%5C": "/admin/",
	} {
		u, err := url.ParseRequestURI(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := normalizeMatchPath(u.Path); got != want {
			t.Errorf("%s: got %q, want %q", raw, got, want)
		}
	}
}

// serve sends target as the request line's URI, exactly as written.
func serve(inst *Instance, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	inst.Addrs[0].ServeHTTP(w, httptest.NewRequest("GET", target, nil))
	return w
}

// A client must not reach location / by respelling a protected path.
func TestLocationMatchesNormalizedPath(t *testing.T) {
	const nginxConf = `http {
    access_log off;
    server {
        listen 8080;
        location /admin/ { deny all; return 200 "admin"; }
        location = /exact/panel { return 200 "exact"; }
        location ^~ /static/ { return 200 "static"; }
        location ~* \.php$ { return 200 "php"; }
        location /api/ { return 200 "api"; }
        location / { return 200 "public"; }
    }
}`
	const yamlConf = `http:
  access_log: {off: true}
  servers:
    - listen: [8080]
      locations:
        - {path: /admin/, access: [{deny: all}], return: {code: 200, body: admin}}
        - {path: /exact/panel, match: exact, return: {code: 200, body: exact}}
        - {path: /static/, match: prefix_priority, return: {code: 200, body: static}}
        - {path: '\.php$', match: regex_i, return: {code: 200, body: php}}
        - {path: /api/, return: {code: 200, body: api}}
        - {path: /, return: {code: 200, body: public}}
`
	for format, inst := range map[string]*Instance{
		"nginx": buildInstance(t, nginxConf), "yaml": buildFromYAML(t, yamlConf),
	} {
		inst := inst
		t.Run(format, func(t *testing.T) {
			defer inst.Shutdown(context.Background())
			for _, target := range []string{
				"/admin/", "/admin/panel", "//admin/panel", "/admin//panel", "///admin///panel",
				"/%5Cadmin/panel", "/%5cadmin%5cpanel", `/\admin\panel`, "/%2Fadmin/panel",
				"/a/../admin/panel", "/a/%2e%2e/admin/panel", "/a%5C..%5Cadmin%5Cpanel",
				"/./admin/panel", "/../admin/panel", "/admin/.", "/admin/x/..", "/admin%5C",
			} {
				if w := serve(inst, target); w.Code != http.StatusForbidden {
					t.Errorf("%s bypassed location /admin/: %d %q", target, w.Code, w.Body)
				}
			}
			for target, want := range map[string]string{
				"/exact/panel": "exact", "//exact/panel": "exact", "/%5Cexact/panel": "exact",
				`/\exact\panel`: "exact", "/a/../exact/panel": "exact",
				"/exact/panel/": "public", "/exact/panel/x": "public",
				"//static/a.php": "static", "/%5Cstatic%5Ca.php": "static",
				"//x//a.PHP": "php", "/x.php/..": "public",
				"/api/": "api", "/api/x": "api", "//api/x": "api", "/api//": "api", "/api/.": "api",
				"/api": "public", "/api/..": "public", "/apix": "public",
				"/": "public", "//": "public", "/administrator": "public", "/x?next=//admin/": "public",
			} {
				if w := serve(inst, target); w.Code != http.StatusOK || w.Body.String() != want {
					t.Errorf("%s: got %d %q, want %q", target, w.Code, w.Body, want)
				}
			}
		})
	}
}

func TestActuatorProtectionNormalizesPath(t *testing.T) {
	inst := buildInstance(t, `http {
    access_log off;
    server { listen 8080; location / { return 200 "public"; } }
}`)
	defer inst.Shutdown(context.Background())
	for _, target := range []string{
		"/%5Cactuator/env", "/%5cACTUATOR", "/a/b/%5Cactuator/health", `/\actuator/env`,
		"/%5Cactuator%5Cenv", "/actuator%5Cenv", "/actuator%5C", "/a%5Cactuator;x/env",
		"//actuator//env", "/./actuator/../actuator/env", "/x/..%5Cactuator",
		// The upstream gets the path as sent and may not resolve these the way
		// crest does, so an actuator segment that normalizes away still counts.
		"/actuator/../public", "/actuator/health/x%5C..%5C..%5C..%5C..%5Cpublic",
		"/%5Cactuator/../public", "/actuator%5C..%5Cpublic",
	} {
		assertActuatorDenied(t, serve(inst, target), "GET")
	}
	for _, target := range []string{
		"/actuators", "/myactuator", "/%5Cactuators", "/%5Cmyactuator", "/actuator-info%5Cx",
		"/public?next=/actuator/env", "/public?next=%5Cactuator/env",
	} {
		if w := serve(inst, target); w.Code != http.StatusOK || w.Body.String() != "public" {
			t.Errorf("%s: got %d %q, want it allowed", target, w.Code, w.Body)
		}
	}
}

// Only the matching key is normalized. The upstream gets the path as the client
// sent it, unless that would name something outside the matched location.
func TestProxyPathAfterNormalizedMatch(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.RequestURI)
	}))
	defer backend.Close()
	logPath := filepath.Join(t.TempDir(), "access.log")
	inst := buildInstance(t, fmt.Sprintf(`http {
    log_format uri '$request';
    access_log %q uri;
    server {
        listen 8080;
        location /admin/ { deny all; proxy_pass %[2]s; }
        location /raw/ { proxy_pass %[2]s; }
        location /api/ { proxy_pass %[2]s/v1/; }
        location /noslash { proxy_pass %[2]s/v2; }
        location = /one { proxy_pass %[2]s/single; }
        location /old/ { rewrite ^/old/(.*)$ /new/$1 break; proxy_pass %[2]s/v1/; }
        location / { proxy_pass %[2]s; }
    }
}`, filepath.ToSlash(logPath), backend.URL))
	defer inst.Shutdown(context.Background())
	for _, c := range []struct{ target, want string }{
		// no URI in proxy_pass: unchanged, including slashes and encoding
		{"/raw/x", "/raw/x"}, {"//raw//x", "//raw//x"}, {"/%5Craw/x", "/%5Craw/x"},
		{"/raw/a%2Fb", "/raw/a%2Fb"}, {"/raw/a%5Cb", "/raw/a%5Cb"}, {"/raw/./x", "/raw/./x"},
		{"/raw/http://h/p?q=//x", "/raw/http://h/p?q=//x"}, {"/raw/a..b//c", "/raw/a..b//c"},
		// a URI replaces the location prefix however the client spelled it
		{"/api/x", "/v1/x"}, {"/api/", "/v1/"}, {"//api/x", "/v1/x"}, {"/%5Capi%5Cx", "/v1/x"},
		{"/api%5Cx", "/v1/x"}, {"/api//", "/v1//"}, {"/./api/x?q=1", "/v1/x?q=1"},
		{"/api/a//b", "/v1/a//b"}, {"/api/http://h/p", "/v1/http://h/p"},
		{"//noslash/x", "/v2/x"}, {"/noslash", "/v2"}, {"//one", "/single"},
		{"/old/x", "/v1/new/x"},
		// ".." is resolved first: forwarding it would let the upstream leave the
		// location, or serve a path that a deny rule above covers
		{"/api/x/../y", "/v1/y"}, {"/api/x/../../api/y", "/v1/y"},
		{"/raw/x/../y", "/raw/y"}, {"/admin/../public", "/public"},
		{"/admin/x%5C..%5C..%5Cpublic/", "/public/"}, {"/admin%2F..%2Fpublic", "/public"},
	} {
		if w := serve(inst, c.target); w.Code != http.StatusOK || w.Body.String() != c.want {
			t.Errorf("%s: upstream got %q (status %d), want %q", c.target, w.Body, w.Code, c.want)
		}
	}
	for _, target := range []string{"/raw/../admin/x", "/raw/..%5Cadmin/x", "//admin/x"} {
		if w := serve(inst, target); w.Code != http.StatusForbidden {
			t.Errorf("%s reached the upstream as %q", target, w.Body)
		}
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"//raw//x", "/%5Capi%5Cx", "/admin/x%5C..%5C..%5Cpublic/"} {
		if !strings.Contains(string(data), "GET "+target+" HTTP/1.1") {
			t.Errorf("access log lost the original request line of %s:\n%s", target, data)
		}
	}
}

func TestStaticPathAfterNormalizedMatch(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"aliased/x.txt": "alias", "www/r/x.txt": "root", "www/try.html": "fallback",
	} {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, file, body)
	}
	base := filepath.ToSlash(dir)
	inst := buildInstance(t, fmt.Sprintf(`http {
    access_log off;
    server {
        listen 8080;
        root "%[1]s/www";
        location /files/ { alias "%[1]s/aliased/"; }
        location /r/ { try_files $uri /try.html; }
        location / { return 404; }
        location = /try.html { }
    }
}`, base))
	defer inst.Shutdown(context.Background())
	for target, want := range map[string]string{
		"/files/x.txt": "alias", "//files/x.txt": "alias", "/%5Cfiles%5Cx.txt": "alias",
		"/a/../files//x.txt": "alias",
		"/r/x.txt":           "root", "//r/x.txt": "root", "/%5Cr/x.txt": "root", "//r/none": "fallback",
	} {
		if w := serve(inst, target); w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("%s: got %d %q, want %q", target, w.Code, w.Body, want)
		}
	}
}

// The redirect that adds a directory's trailing slash must stay on this host:
// browsers read a Location of "//docs/" or "/\docs/" as a URL on host "docs".
func TestStaticDirectoryRedirectStaysOnHost(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "docs", "index.html"), "docs index")
	mustWrite(t, filepath.Join(dir, "index.html"), "root index")
	inst := buildInstance(t, fmt.Sprintf(`http {
    access_log off;
    server {
        listen 8080;
        root %q;
        location /docs { }
        location / { }
    }
}`, filepath.ToSlash(dir)))
	defer inst.Shutdown(context.Background())
	for _, c := range []struct{ target, location, body string }{
		{"/docs", "/docs/", "docs index"}, {"//docs", "/docs/", "docs index"},
		{"///docs", "/docs/", "docs index"}, {"/%5Cdocs", "/docs/", "docs index"},
		{"/docs%5C", "/docs/", "docs index"}, {"/a/../docs", "/docs/", "docs index"},
		{"/%5C", "/", "root index"}, {"/%5C%5C", "/", "root index"}, {"/docs/..", "/", "root index"},
		{"//docs%5Csub", "/docs/sub/", ""},
	} {
		w := serve(inst, c.target)
		if got := w.Header().Get("Location"); w.Code != http.StatusMovedPermanently || got != c.location {
			t.Errorf("%s: got %d, Location %q; want 301 to %q", c.target, w.Code, got, c.location)
			continue
		}
		if c.body == "" {
			continue
		}
		if w := serve(inst, c.location); w.Code != http.StatusOK || w.Body.String() != c.body {
			t.Errorf("%s redirects to %s, which answers %d %q", c.target, c.location, w.Code, w.Body)
		}
	}
}
