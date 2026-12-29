package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// A try_files redirect leaves its location only after all of that location's
// policies, whatever it redirects to.
func TestTryFilesRunsInsidePolicies(t *testing.T) {
	root := phpSite(t, "index.php")
	users := filepath.Join(t.TempDir(), "htpasswd")
	mustWrite(t, users, "bob:pw\n")
	var hits atomic.Int32
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprintf(w, "app %s %d", r.URL.Path, n)
	}))
	defer app.Close()
	php := phpServer(t)
	for name, conf := range map[string]string{
		"nginx": `http { server { listen 8080; root "{root}";
    location /auth/ { auth_basic "x"; auth_basic_user_file "{users}"; try_files $uri @app; }
    location /deny/ { deny all; try_files $uri @app; }
    location /referer/ { valid_referers example.com; try_files $uri @app; }
    location /realip/ { set_real_ip_from 127.0.0.1; allow 192.0.2.7; deny all; try_files $uri @app; }
    location /small/ { client_max_body_size 5; try_files $uri @app; }
    location /php/ { auth_basic "x"; auth_basic_user_file "{users}"; try_files $uri @php; }
    location @app { proxy_pass {app}; client_max_body_size 20; }
    location @php { rewrite ^ /index.php last; }
    location ~ \.php$ { fastcgi_pass {php}; }
} }`,
		"yaml": `http:
  servers:
    - listen: [8080]
      root: "{root}"
      locations:
        - {path: /auth/, auth_basic: {realm: x, user_file: "{users}"}, try_files: [$uri, "@app"]}
        - {path: /deny/, access: [{deny: all}], try_files: [$uri, "@app"]}
        - {path: /referer/, valid_referers: [example.com], try_files: [$uri, "@app"]}
        - {path: /realip/, set_real_ip_from: [127.0.0.1], access: [{allow: 192.0.2.7}, {deny: all}], try_files: [$uri, "@app"]}
        - {path: /small/, client_max_body_size: "5", try_files: [$uri, "@app"]}
        - {path: /php/, auth_basic: {realm: x, user_file: "{users}"}, try_files: [$uri, "@php"]}
        - {path: "@app", proxy_pass: "{app}", client_max_body_size: "20"}
        - {path: "@php", rewrites: [{pattern: ^, replacement: /index.php, flag: last}]}
        - {path: \.php$, match: regex, fastcgi_pass: "{php}"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "root", root, "users", users, "app", app.URL, "php", php.Addr))
			hits.Store(0)
			before := len(php.Requests())
			wantBody(t, ts, "GET", "/auth/x", 401, "")
			wantBody(t, ts, "GET", "/php/x", 401, "", "Authorization", "Basic Ym9iOmJhZA==")
			wantBody(t, ts, "GET", "/deny/x", 403, "")
			wantBody(t, ts, "GET", "/referer/x", 403, "")
			wantBody(t, ts, "GET", "/realip/x", 403, "", "X-Real-IP", "192.0.2.8")
			wantBody(t, ts, "POST", "/small/x", 413, "")
			if n := hits.Load(); n != 0 || len(php.Requests()) != before {
				t.Fatalf("rejected requests reached the backends: %d proxied, %d PHP", n, len(php.Requests())-before)
			}
			wantBody(t, ts, "GET", "/auth/x", 200, "app /auth/x 0", "Authorization", "Basic Ym9iOnB3")
			wantBody(t, ts, "GET", "/referer/x", 200, "app /referer/x 0", "Referer", "http://example.com/")
			wantBody(t, ts, "GET", "/realip/x", 200, "app /realip/x 0", "X-Real-IP", "192.0.2.7")
			wantBody(t, ts, "GET", "/php/x", 200, "ran /index.php [] ", "Authorization", "Basic Ym9iOnB3")
			if u := php.Last(t).Params["REMOTE_USER"]; u != "bob" {
				t.Errorf("REMOTE_USER = %q after a login and two redirects", u)
			}
			// As in nginx, reading a body of unknown length is up to the limit of
			// the location that reads it.
			for size, code := range map[int]int{10: 200, 21: 413} {
				req, err := http.NewRequest("POST", ts.URL+"/small/x", struct{ io.Reader }{strings.NewReader(strings.Repeat("x", size))})
				if err != nil {
					t.Fatal(err)
				}
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != code || code == 200 && string(b) != "app /small/x 10" {
					t.Errorf("chunked body of %d bytes: %d %q, want %d", size, resp.StatusCode, b, code)
				}
			}
		})
	}
}

// Being counted in the zone of the first location must not exempt a request from
// the stricter zone of the one it is redirected to.
func TestTryFilesAppliesBothZones(t *testing.T) {
	php := phpServer(t)
	ts := serveConf(t, expand(`http {
    limit_req_zone $server_name zone=site:1m rate=1r/m;
    limit_req_zone $server_name zone=php:1m rate=1r/m;
    server { listen 8080; root "{root}";
        location / { limit_req zone=site burst=2 nodelay; try_files $uri /index.php; }
        location ~ \.php$ { limit_req zone=php burst=1 nodelay; fastcgi_pass {php}; }
    } }`, "root", phpSite(t, "index.php", "a.txt"), "php", php.Addr))
	wantBody(t, ts, "GET", "/x", 200, "")
	wantBody(t, ts, "GET", "/x", 200, "")
	wantBody(t, ts, "GET", "/x", 503, "")     // zone php is used up
	wantBody(t, ts, "GET", "/a.txt", 503, "") // and so is zone site, by the same three
}

// Which location answers for a file that try_files has found under another name.
func TestTryFilesCandidateLocation(t *testing.T) {
	root := phpSite(t, "a.png", "a.png.webp", "page.php", "legacy.php5", "about.html", "sub/index.php", "files/inner.txt")
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "app "+r.URL.Path) }))
	defer app.Close()
	php := phpServer(t)
	ts := serveConf(t, expand(`http {
    map $http_accept $webp { default ""; ~webp .webp; }
    server { listen 8080; root "{root}";
        location / { proxy_pass {app}; }
        location ~ \.png$ { add_header Vary Accept; try_files $uri$webp $uri =404; }
        location ~ \.html$ { add_header X-From html; }
        location ~ \.php$ { try_files $uri =404; fastcgi_pass {php}; }
        location ~ \.php5$ { proxy_pass {app}; }
        location ^~ /p/ { rewrite ^/p/(.*)$ /$1 break; try_files $uri $uri.php $uri.php5 $uri.html $uri/index.php =404; }
        location /files/ { rewrite ^/files/(.*)$ /files/$1 break; try_files $uri =404; }
        location /named/ { rewrite ^/named/(.*)$ /$1 break; try_files /none @found; }
        location @found { try_files $uri.html $uri.php @found; }
    } }`, "root", root, "app", app.URL, "php", php.Addr))

	// files stay in the location that found them, as in nginx
	if r := wantBody(t, ts, "GET", "/a.png", 200, "static a.png.webp", "Accept", "image/webp"); r.Header.Get("Vary") != "Accept" {
		t.Errorf("the .webp file was not answered by the location for images: %v", r.Header)
	}
	wantBody(t, ts, "GET", "/a.png", 200, "static a.png")
	if r := wantBody(t, ts, "GET", "/p/about", 200, "static about.html"); r.Header.Get("X-From") != "" {
		t.Error("a static file was handed to another static location")
	}
	wantBody(t, ts, "GET", "/files/inner.txt", 200, "static files/inner.txt")
	wantBody(t, ts, "GET", "/p/a.png", 200, "static a.png") // "break" means stay here
	wantBody(t, ts, "GET", "/named/about", 200, "static about.html")

	// scripts do not
	wantBody(t, ts, "GET", "/p/page?q=1", 200, "ran /page.php [q=1] ")
	wantBody(t, ts, "POST", "/p/page", 200, "ran /page.php [] 0123456789")
	wantBody(t, ts, "GET", "/p/sub", 200, "ran /sub/index.php [] ")
	wantBody(t, ts, "GET", "/p/legacy", 200, "app /legacy.php5")
	wantBody(t, ts, "GET", "/named/page", 200, "ran /page.php [] ")

	wantBody(t, ts, "GET", "/p/none", 404, "")
	wantBody(t, ts, "GET", "/named/none", 500, "") // @found refers to itself
}

// A file must not become public because a try_files elsewhere finds it, when its
// own location only gives it to some clients.
func TestTryFilesKeepsTargetRestrictions(t *testing.T) {
	root := phpSite(t, "report.bak", "private/report", "private/dir/index.html", "partner/report", "lan/report", "open/report", "off/report", "a.txt")
	users := filepath.Join(t.TempDir(), "htpasswd")
	mustWrite(t, users, "bob:pw\n")
	for name, conf := range map[string]string{
		"nginx": `http { server { listen 8080; root "{root}";
    location / { add_header X-From root; try_files $uri $uri.bak =404; }
    location ~ \.bak$ { deny all; }
    location /private/ { auth_basic "x"; auth_basic_user_file "{users}"; }
    location /partner/ { valid_referers example.com; }
    location /lan/ { allow 192.0.2.7; deny all; set_real_ip_from 127.0.0.1; }
    location /open/ { add_header X-From open; }
    location /off/ { auth_basic off; add_header X-From off; }
    location /try-private/ { rewrite ^/try-private(/.*)$ $1 break; add_header X-From try; try_files /private$uri /private$uri/ =404; }
    location /try-partner/ { rewrite ^/try-partner(/.*)$ $1 break; try_files /partner$uri =404; }
    location /try-lan/ { rewrite ^/try-lan(/.*)$ $1 break; try_files /lan$uri =404; }
    location /try-open/ { rewrite ^/try-open(/.*)$ $1 break; add_header X-From try; try_files /open$uri =404; }
    location /try-off/ { rewrite ^/try-off(/.*)$ $1 break; add_header X-From try; try_files /off$uri =404; }
    location /try-named/ { rewrite ^/try-named(/.*)$ $1 break; try_files /none @private; }
    location @private { try_files /private$uri =404; }
} }`,
		"yaml": `http:
  servers:
    - listen: [8080]
      root: "{root}"
      locations:
        - {path: /, add_headers: [{name: X-From, value: root}], try_files: [$uri, $uri.bak, =404]}
        - {path: \.bak$, match: regex, access: [{deny: all}]}
        - {path: /private/, auth_basic: {realm: x, user_file: "{users}"}}
        - {path: /partner/, valid_referers: [example.com]}
        - {path: /lan/, access: [{allow: 192.0.2.7}, {deny: all}], set_real_ip_from: [127.0.0.1]}
        - {path: /open/, add_headers: [{name: X-From, value: open}]}
        - {path: /off/, auth_basic: {realm: "off"}, add_headers: [{name: X-From, value: "off"}]}
        - {path: /try-private/, rewrites: [{pattern: ^/try-private(/.*)$, replacement: $1, flag: break}], add_headers: [{name: X-From, value: try}], try_files: [/private$uri, /private$uri/, =404]}
        - {path: /try-partner/, rewrites: [{pattern: ^/try-partner(/.*)$, replacement: $1, flag: break}], try_files: [/partner$uri, =404]}
        - {path: /try-lan/, rewrites: [{pattern: ^/try-lan(/.*)$, replacement: $1, flag: break}], try_files: [/lan$uri, =404]}
        - {path: /try-open/, rewrites: [{pattern: ^/try-open(/.*)$, replacement: $1, flag: break}], add_headers: [{name: X-From, value: try}], try_files: [/open$uri, =404]}
        - {path: /try-off/, rewrites: [{pattern: ^/try-off(/.*)$, replacement: $1, flag: break}], add_headers: [{name: X-From, value: try}], try_files: [/off$uri, =404]}
        - {path: /try-named/, rewrites: [{pattern: ^/try-named(/.*)$, replacement: $1, flag: break}], try_files: [/none, "@private"]}
        - {path: "@private", try_files: [/private$uri, =404]}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "root", root, "users", users))
			denied := func(path string, code int, header ...string) {
				t.Helper()
				resp, body := fetchPlain(t, ts, "GET", path, header...)
				if resp.StatusCode != code || strings.Contains(body, "static ") {
					t.Errorf("%s: got %d %.40q, want %d without the file", path, resp.StatusCode, body, code)
				}
			}
			login := []string{"Authorization", "Basic Ym9iOnB3"}
			denied("/report.bak", 403)
			denied("/report", 403)
			for _, path := range []string{"/private/report", "/try-private/report", "/try-named/report"} {
				denied(path, 401)
				denied(path, 401, "Authorization", "Basic Ym9iOmJhZA==")
				wantBody(t, ts, "GET", path, 200, "static private/report", login...)
			}
			denied("/try-private/dir/", 401)
			wantBody(t, ts, "GET", "/try-private/dir/", 200, "static private/dir/index.html", login...)
			denied("/try-partner/report", 403)
			wantBody(t, ts, "GET", "/try-partner/report", 200, "static partner/report", "Referer", "http://example.com/")
			denied("/try-lan/report", 403)
			wantBody(t, ts, "GET", "/try-lan/report", 200, "static lan/report", "X-Real-IP", "192.0.2.7")

			// files anyone may have stay in the location that found them
			for path, from := range map[string]string{"/a.txt": "root", "/try-open/report": "try", "/try-off/report": "try"} {
				if r := wantBody(t, ts, "GET", path, 200, ""); r.Header.Get("X-From") != from {
					t.Errorf("%s was answered by location %q, want %q", path, r.Header.Get("X-From"), from)
				}
			}
			wantBody(t, ts, "GET", "/try-private/none", 404, "")
		})
	}
}

// A missing error page is replaced by the built-in one, not by the front
// controller that a try_files of its location falls back to.
func TestErrorPageSkipsTryFiles(t *testing.T) {
	root := phpSite(t, "index.php", "404.html")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}";
    error_page 404 /404.html; error_page 403 /403.html;
    location / { try_files $uri /index.php; }
    location /gone/ { return 404; }
    location /deny/ { deny all; try_files $uri /index.php; }
    location ~ \.php$ { fastcgi_pass {php}; }
} }`, "root", root, "php", php.Addr))
	wantBody(t, ts, "GET", "/gone/", 404, "static 404.html")
	resp, body := fetchPlain(t, ts, "GET", "/deny/x")
	wantBuiltin(t, resp, body, 403)
	if err := os.Remove(filepath.Join(root, "404.html")); err != nil {
		t.Fatal(err)
	}
	resp, body = fetchPlain(t, ts, "GET", "/gone/")
	wantBuiltin(t, resp, body, 404)
	if n := len(php.Requests()); n != 0 {
		t.Errorf("error pages ran PHP %d times", n)
	}
}

// $remote_user stays what the client sent, for those who ask for it explicitly.
func TestFastCGIRemoteUserSources(t *testing.T) {
	root := phpSite(t, "a.php")
	users := filepath.Join(t.TempDir(), "htpasswd")
	mustWrite(t, users, "bob:pw\n")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}"; auth_basic "x"; auth_basic_user_file "{users}";
    location / { fastcgi_pass {php}; }
    location /off/ { auth_basic off; fastcgi_pass {php}; }
    location /claim/ { auth_basic off; fastcgi_pass {php}; fastcgi_param REMOTE_USER $remote_user; }
} }`, "root", root, "users", users, "php", php.Addr))
	for path, want := range map[string]string{"/a.php": "bob", "/off/a.php": "", "/claim/a.php": "bob"} {
		wantBody(t, ts, "GET", path, 200, "", "Authorization", "Basic Ym9iOnB3")
		if u, ok := php.Last(t).Params["REMOTE_USER"]; !ok || u != want {
			t.Errorf("%s: REMOTE_USER %q (sent: %v), want %q", path, u, ok, want)
		}
	}
}
