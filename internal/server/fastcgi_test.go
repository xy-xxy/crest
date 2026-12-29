package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/fcgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"crest/internal/config"
	"crest/internal/fcgitest"
)

const phpSource = "<?php $password = 'secret';"

// phpSite creates a document root. Files ending in .php hold phpSource.
func phpSite(t *testing.T, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		content := "static " + f
		if strings.HasSuffix(strings.ToLower(f), ".php") {
			content = phpSource
		}
		mustWrite(t, p, content)
	}
	return root
}

// phpServer stands in for php-fpm: it "runs" the script by naming it.
func phpServer(t *testing.T) *fcgitest.Server {
	return fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		return fcgitest.OK("Content-Type: text/html; charset=UTF-8", "ran "+r.Params["SCRIPT_NAME"]+" ["+r.Params["QUERY_STRING"]+"] "+string(r.Body))
	})
}

// expand fills {name} placeholders; paths use forward slashes, which every
// platform accepts in a configuration.
func expand(conf string, pairs ...string) string {
	for i := 0; i+1 < len(pairs); i += 2 {
		conf = strings.ReplaceAll(conf, "{"+pairs[i]+"}", filepath.ToSlash(pairs[i+1]))
	}
	return conf
}

func wantBody(t *testing.T, ts *httptest.Server, method, path string, code int, body string, header ...string) *http.Response {
	t.Helper()
	resp, got := fetchPlain(t, ts, method, path, header...)
	if resp.StatusCode != code || body != "" && got != body {
		t.Errorf("%s %s: got %d %q, want %d %q", method, path, resp.StatusCode, got, code, body)
	}
	if strings.Contains(got, "secret") {
		t.Errorf("%s %s: the script's source was sent", method, path)
	}
	return resp
}

// The peer here is Go's own FastCGI implementation, not one of ours.
func TestFastCGIWithNetHTTPFCGI(t *testing.T) {
	app := http.NewServeMux()
	app.HandleFunc("/echo.php", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("X-Script", fcgi.ProcessEnv(r)["SCRIPT_FILENAME"])
		w.Header().Set("X-Query", r.URL.RawQuery)
		w.Header().Set("X-Host", r.Host)
		w.Header().Set("X-Agent", r.Header.Get("X-Agent"))
		w.Write(b)
	})
	app.HandleFunc("/cookie.php", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "a", Value: "1"})
		http.SetCookie(w, &http.Cookie{Name: "b", Value: "2"})
		http.Redirect(w, r, "/next.php", http.StatusSeeOther)
	})
	app.HandleFunc("/missing.php", http.NotFound)
	app.HandleFunc("/big.php", func(w http.ResponseWriter, r *http.Request) { w.Write(bytes.Repeat([]byte("0123456789"), 100000)) })

	for _, network := range []string{"tcp", "unix"} {
		for _, keep := range []string{"off", "on"} {
			t.Run(network+" keep_conn "+keep, func(t *testing.T) {
				address, target := "127.0.0.1:0", ""
				if network == "unix" {
					dir, err := os.MkdirTemp("", "crest")
					if err != nil {
						t.Fatal(err)
					}
					defer os.RemoveAll(dir)
					address = filepath.Join(dir, "php.sock")
					target = "unix:" + address
				}
				ln, err := net.Listen(network, address)
				if err != nil {
					if network == "unix" {
						t.Skipf("unix sockets unavailable: %v", err)
					}
					t.Fatal(err)
				}
				defer ln.Close()
				if target == "" {
					target = ln.Addr().String()
				}
				go fcgi.Serve(ln, app)

				root := phpSite(t, "echo.php")
				ts := serveConf(t, expand(`http { server { listen 8080; root "{root}";
    location ~ \.php$ { fastcgi_pass "{php}"; fastcgi_keep_conn {keep}; } } }`, "root", root, "php", target, "keep", keep))

				var wg sync.WaitGroup
				for i := 0; i < 12; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						body := bytes.Repeat([]byte{byte('a' + i)}, i*30000)
						var rd io.Reader = bytes.NewReader(body)
						if i%2 == 1 {
							rd = struct{ io.Reader }{rd} // chunked
						}
						resp, err := http.Post(fmt.Sprintf("%s/echo.php?i=%d", ts.URL, i), "text/plain", rd)
						if err != nil {
							t.Error(err)
							return
						}
						defer resp.Body.Close()
						got, err := io.ReadAll(resp.Body)
						if err != nil || resp.StatusCode != 200 || !bytes.Equal(got, body) || resp.Header.Get("X-Query") != fmt.Sprint("i=", i) {
							t.Errorf("request %d: %d, %d of %d bytes, %v", i, resp.StatusCode, len(got), len(body), err)
						}
					}(i)
				}
				wg.Wait()

				resp, _ := fetchPlain(t, ts, "GET", "/echo.php", "X-Agent", "x1")
				h := resp.Header
				if h.Get("X-Method") != "GET" || h.Get("X-Agent") != "x1" || h.Get("X-Host") != strings.TrimPrefix(ts.URL, "http://") ||
					filepath.ToSlash(h.Get("X-Script")) != filepath.ToSlash(root)+"/echo.php" {
					t.Errorf("request as seen by the application: %v", h)
				}
				resp, _ = fetchPlain(t, ts, "GET", "/cookie.php")
				if resp.StatusCode != 303 || resp.Header.Get("Location") != "/next.php" || len(resp.Header.Values("Set-Cookie")) != 2 {
					t.Errorf("redirect with cookies: %d %v", resp.StatusCode, resp.Header)
				}
				wantBody(t, ts, "GET", "/missing.php", 404, "404 page not found\n")
				if _, body := fetchPlain(t, ts, "GET", "/big.php"); len(body) != 1000000 {
					t.Errorf("large response: %d bytes", len(body))
				}
				if resp, body := fetchPlain(t, ts, "HEAD", "/big.php"); resp.StatusCode != 200 || body != "" {
					t.Errorf("HEAD: %d, %d bytes", resp.StatusCode, len(body))
				}
			})
		}
	}
}

// A root and fastcgi_pass are all PHP needs, in both syntaxes.
func TestFastCGIDefaultParams(t *testing.T) {
	root := phpSite(t, "index.php")
	php := phpServer(t)
	for name, conf := range map[string]string{
		"nginx": `http { server { listen 8080; server_name .shop.example www.shop.example; root "{root}"; index index.php;
    location ~ \.php$ { fastcgi_pass {php}; } } }`,
		"nginx with the stock files": `http { server { listen 8080; server_name .shop.example; root "{root}"; index index.php;
    location ~ \.php$ { fastcgi_pass {php}; fastcgi_param SCRIPT_FILENAME $document_root$fastcgi_script_name; fastcgi_param QUERY_STRING $query_string; } } }`,
		"yaml": `http:
  servers:
    - listen: [8080]
      server_name: [.shop.example, www.shop.example]
      root: "{root}"
      index: [index.php]
      locations:
        - {path: \.php$, match: regex, fastcgi_pass: "{php}"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "root", root, "php", php.Addr))
			req, err := http.NewRequest("POST", ts.URL+"/?a=1&b=%2F", strings.NewReader("k=v"))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "www.shop.example"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Proxy", "http://evil.example")
			req.SetBasicAuth("admin", "unchecked")
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if b, _ := io.ReadAll(resp.Body); string(b) != "ran /index.php [a=1&b=%2F] k=v" {
				t.Errorf("body: %q", b)
			}
			got := php.Last(t).Params
			host, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
			clean := filepath.Clean(root)
			for k, want := range map[string]string{
				"SCRIPT_FILENAME": filepath.ToSlash(clean) + "/index.php", "SCRIPT_NAME": "/index.php", "DOCUMENT_ROOT": filepath.ToSlash(clean),
				"DOCUMENT_URI": "/index.php", "REQUEST_URI": "/?a=1&b=%2F", "QUERY_STRING": "a=1&b=%2F", "REQUEST_METHOD": "POST",
				"CONTENT_TYPE": "application/x-www-form-urlencoded", "CONTENT_LENGTH": "3", "SERVER_PROTOCOL": "HTTP/1.1",
				"REQUEST_SCHEME": "http", "GATEWAY_INTERFACE": "CGI/1.1", "REMOTE_ADDR": "127.0.0.1", "REDIRECT_STATUS": "200",
				"SERVER_NAME": "shop.example", "SERVER_ADDR": host, "SERVER_PORT": port, "HTTP_HOST": "www.shop.example",
				// nobody has checked the password, so the name must not look authenticated
				"REMOTE_USER": "",
			} {
				if v, ok := got[k]; !ok || filepath.ToSlash(v) != want {
					t.Errorf("%s = %q (sent: %v), want %q", k, v, ok, want)
				}
			}
			for _, k := range []string{"HTTPS", "PATH_INFO", "PATH_TRANSLATED", "HTTP_PROXY", "HTTP_CONTENT_TYPE", "HTTP_CONTENT_LENGTH"} {
				if v, ok := got[k]; ok {
					t.Errorf("%s must not be sent, got %q", k, v)
				}
			}
			if !strings.HasPrefix(got["SERVER_SOFTWARE"], "crest") || got["REMOTE_PORT"] == "" || got["HTTP_AUTHORIZATION"] == "" {
				t.Errorf("SERVER_SOFTWARE %q, REMOTE_PORT %q, HTTP_AUTHORIZATION %q", got["SERVER_SOFTWARE"], got["REMOTE_PORT"], got["HTTP_AUTHORIZATION"])
			}
		})
	}
}

func TestFastCGIOverTLS(t *testing.T) {
	php := phpServer(t)
	inst := buildInstance(t, expand(`http { server { listen 8080; root "{root}"; location / { fastcgi_pass {php}; } } }`, "root", phpSite(t, "a.php"), "php", php.Addr))
	defer inst.Shutdown(context.Background())
	r := httptest.NewRequest("GET", "/a.php", nil)
	r.TLS = &tls.ConnectionState{}
	inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), r)
	if p := php.Last(t).Params; p["HTTPS"] != "on" || p["REQUEST_SCHEME"] != "https" {
		t.Errorf("HTTPS %q, REQUEST_SCHEME %q", p["HTTPS"], p["REQUEST_SCHEME"])
	}
}

// "index index.php" must hand the script to its location, for every method, and
// never send it as a file.
func TestIndexRedirect(t *testing.T) {
	root := phpSite(t, "index.php", "html/index.html", "both/index.html", "both/index.php", "empty/x.txt", "actuator/index.php")
	php := phpServer(t)
	for name, conf := range map[string]string{
		"nginx": `http { server { listen 8080; root "{root}"; index index.php index.html;
    location / { try_files $uri $uri/ =404; }
    location ~ \.php$ { try_files $uri =404; fastcgi_pass {php}; } } }`,
		"without a location for /": `http { server { listen 8080; root "{root}"; index index.php index.html;
    location ~ \.php$ { fastcgi_pass {php}; } } }`,
		"yaml": `http:
  servers:
    - listen: [8080]
      root: "{root}"
      index: [index.php, index.html]
      locations:
        - {path: /}
        - {path: \.php$, match: regex, fastcgi_pass: "{php}"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "root", root, "php", php.Addr))
			wantBody(t, ts, "GET", "/?q=1", 200, "ran /index.php [q=1] ")
			wantBody(t, ts, "POST", "/", 200, "ran /index.php [] 0123456789")
			beforeHead := len(php.Requests())
			resp, body := fetchPlain(t, ts, "HEAD", "/")
			if resp.StatusCode != 200 || body != "" || len(php.Requests()) != beforeHead+1 {
				t.Fatalf("HEAD /: status %d, body %q, PHP calls %d", resp.StatusCode, body, len(php.Requests())-beforeHead)
			}
			if p := php.Last(t).Params; p["REQUEST_METHOD"] != "HEAD" || p["SCRIPT_NAME"] != "/index.php" {
				t.Errorf("HEAD / reached PHP as %s %s", p["REQUEST_METHOD"], p["SCRIPT_NAME"])
			}
			wantBody(t, ts, "GET", "/both/", 200, "ran /both/index.php [] ")
			wantBody(t, ts, "GET", "/html/", 200, "static html/index.html")
			wantBody(t, ts, "GET", "/index.php", 200, "ran /index.php [] ")
			if resp := wantBody(t, ts, "GET", "/both", 301, ""); !strings.HasSuffix(resp.Header.Get("Location"), "/both/") {
				t.Errorf("directory without a slash: Location %q", resp.Header.Get("Location"))
			}
			wantBody(t, ts, "GET", "/empty/", 403, "")
			before := len(php.Requests())
			wantBody(t, ts, "GET", "/actuator/", 403, "") // block_actuator
			// none of these name the script, so none may return its source
			for _, p := range []string{"/index.php/", "/index.php/.", "/index.php%5C", "/index.php/x/.."} {
				if resp, body := fetchPlain(t, ts, "GET", p); resp.StatusCode == 200 && !strings.HasPrefix(body, "ran ") || strings.Contains(body, "secret") {
					t.Errorf("%s: %d %q", p, resp.StatusCode, body)
				}
			}
			for _, r := range php.Requests()[before:] {
				if strings.Contains(r.Params["SCRIPT_NAME"], "actuator") {
					t.Error("a blocked path reached the backend")
				}
			}
		})
	}
}

// The index is part of the directory's location: its access rules, password
// and limits apply, and a request counts once although two locations handle it.
func TestIndexRedirectKeepsPolicies(t *testing.T) {
	root := phpSite(t, "private/index.php", "denied/index.php", "limited/index.php")
	users := filepath.Join(t.TempDir(), "htpasswd")
	mustWrite(t, users, "bob:pw\n")
	php := phpServer(t)
	ts := serveConf(t, expand(`http {
    limit_req_zone $server_name zone=r:1m rate=1r/m;
    limit_conn_zone $server_name zone=c:1m;
    server { listen 8080; root "{root}"; index index.php; limit_conn c 1;
        location /private/ { auth_basic "x"; auth_basic_user_file "{users}"; }
        location /denied/ { deny all; }
        location /limited/ { limit_req zone=r burst=1 nodelay; }
        location ~ \.php$ { limit_req zone=r burst=1 nodelay; fastcgi_pass {php}; }
        location = /private/index.php { fastcgi_pass {php}; auth_basic "x"; auth_basic_user_file "{users}"; }
    } }`, "root", root, "users", users, "php", php.Addr))
	wantBody(t, ts, "GET", "/private/", 401, "")
	wantBody(t, ts, "GET", "/denied/", 403, "")
	if n := len(php.Requests()); n != 0 {
		t.Fatalf("%d requests got past the directory's rules", n)
	}
	wantBody(t, ts, "GET", "/private/", 200, "ran /private/index.php [] ", "Authorization", "Basic Ym9iOnB3")
	if u := php.Last(t).Params["REMOTE_USER"]; u != "bob" {
		t.Errorf("REMOTE_USER = %q after a successful login", u)
	}
	// burst=1 allows two requests; counting each twice would reject the second
	wantBody(t, ts, "GET", "/limited/", 200, "")
	wantBody(t, ts, "GET", "/limited/", 200, "")
	wantBody(t, ts, "GET", "/limited/", 503, "")
}

func TestInternalRedirectCycleIsBounded(t *testing.T) {
	root := phpSite(t, "a/x.txt", "b/x.txt")
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}";
    location /a/ { index /b/; }
    location /b/ { index /a/; }
    location /c { try_files /none /c?again; }
} }`, "root", root))
	wantBody(t, ts, "GET", "/a/", 500, "")
	wantBody(t, ts, "GET", "/c", 500, "")
}

func TestTryFilesFrontController(t *testing.T) {
	root := phpSite(t, "index.php", "css/app.css", "admin/index.php", "img/x.png")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}"; index index.php;
    location / { try_files $uri $uri/ /index.php?$query_string; }
    location /wp/ { try_files $uri $uri/ /index.php?q=$uri&$args; }
    location /search/ { try_files $uri /index.php?s=$uri&$args; }
    location /plain/ { try_files $uri /index.php; }
    location /reset/ { try_files $uri /index.php?; }
    location /named/ { try_files $uri @front; }
    location @front { rewrite ^/named/(.*)$ /index.php?page=$1 last; }
    location ~ \.php$ { try_files $uri =404; fastcgi_pass {php}; }
} }`, "root", root, "php", php.Addr))
	for _, c := range []struct {
		path string
		code int
		body string
	}{
		{"/", 200, "ran /index.php [] "},
		{"/css/app.css", 200, "static css/app.css"},
		{"/users/7?tab=a&x=%20", 200, "ran /index.php [tab=a&x=%20] "},
		{"/users/7", 200, "ran /index.php [] "},
		{"/admin/?y=1", 200, "ran /admin/index.php [y=1] "},
		{"/admin?y=1", 301, ""},
		{"/wp/post?p=1", 200, "ran /index.php [q=/wp/post&p=1] "},
		{"/search/post?p=1&order=desc", 200, "ran /index.php [s=/search/post&p=1&order=desc] "},
		{"/plain/a?keep=1", 200, "ran /index.php [keep=1] "},
		{"/reset/a?drop=1", 200, "ran /index.php [] "},
		{"/named/about", 200, "ran /index.php [page=about] "},
		{"/missing.php", 404, ""},
	} {
		wantBody(t, ts, "GET", c.path, c.code, c.body)
	}
	if resp, _ := fetchPlain(t, ts, "GET", "/admin?y=1"); resp.Header.Get("Location") != "/admin/?y=1" {
		t.Errorf("directory redirect: Location %q", resp.Header.Get("Location"))
	}
	wantBody(t, ts, "POST", "/users?a=b", 200, "ran /index.php [a=b] 0123456789")
	if p := php.Last(t).Params; p["REQUEST_URI"] != "/users?a=b" || p["DOCUMENT_URI"] != "/index.php" {
		t.Errorf("REQUEST_URI %q, DOCUMENT_URI %q", p["REQUEST_URI"], p["DOCUMENT_URI"])
	}
}

func TestFastCGISplitPathInfo(t *testing.T) {
	root := phpSite(t, "index.php", "a.php/x.txt")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}";
    location ~ ^/checked/.+\.php(/|$) { fastcgi_split_path_info ^/checked(/.+?\.php)(/.*)$; try_files $fastcgi_script_name =404; fastcgi_pass {php}; }
    location ~ \.php(/|$) {
        fastcgi_split_path_info ^(.+?\.php)(/.*)$;
        fastcgi_param PATH_INFO $fastcgi_path_info;
        fastcgi_pass {php};
    }
    location ~ /$ { fastcgi_index index.php; fastcgi_pass {php}; }
} }`, "root", root, "php", php.Addr))
	native := filepath.ToSlash(filepath.Clean(root))
	for _, c := range []struct{ path, script, info string }{
		{"/index.php/users/7?x=1", "/index.php", "/users/7"},
		{"/index.php", "/index.php", ""},
		{"/index.php/", "/index.php", "/"},
		{"/index.php/a.php/b", "/index.php", "/a.php/b"},
		{"/checked/index.php/p/q", "/index.php", "/p/q"},
		{"/sub/", "/sub/index.php", ""},
		// the script must not leave the document root
		{"/x/../../../index.php/y", "/index.php", "/y"},
	} {
		wantBody(t, ts, "GET", c.path, 200, "")
		p := php.Last(t).Params
		if p["SCRIPT_NAME"] != c.script || p["PATH_INFO"] != c.info || filepath.ToSlash(p["SCRIPT_FILENAME"]) != native+c.script {
			t.Errorf("%s: SCRIPT_NAME %q PATH_INFO %q SCRIPT_FILENAME %q", c.path, p["SCRIPT_NAME"], p["PATH_INFO"], p["SCRIPT_FILENAME"])
		}
		if want := native + c.info; c.info != "" && filepath.ToSlash(p["PATH_TRANSLATED"]) != want {
			t.Errorf("%s: PATH_TRANSLATED %q, want %q", c.path, p["PATH_TRANSLATED"], want)
		}
	}
	n := len(php.Requests())
	wantBody(t, ts, "GET", "/checked/missing.php/p", 404, "")
	if len(php.Requests()) != n {
		t.Error("a missing script reached the backend")
	}
}

func TestFastCGIAlias(t *testing.T) {
	root := phpSite(t, "tool/index.php", "tool/run.php")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root /nonexistent;
    location /admin/ { alias "{root}/tool/"; index index.php; try_files $uri =404; fastcgi_pass {php}; }
} }`, "root", root, "php", php.Addr))
	wantBody(t, ts, "GET", "/admin/run.php", 200, "")
	p := php.Last(t).Params
	if want := filepath.ToSlash(filepath.Clean(root)) + "/tool/run.php"; filepath.ToSlash(p["SCRIPT_FILENAME"]) != want || p["SCRIPT_NAME"] != "/admin/run.php" {
		t.Errorf("SCRIPT_FILENAME %q (want %q), SCRIPT_NAME %q", p["SCRIPT_FILENAME"], want, p["SCRIPT_NAME"])
	}
	wantBody(t, ts, "GET", "/admin/none.php", 404, "")
}

func TestFastCGIParamScopes(t *testing.T) {
	php := phpServer(t)
	ts := serveConf(t, expand(`http {
    map $arg_env $app_env { default prod; test test; }
    fastcgi_param APP_ENV $app_env; fastcgi_param A http; fastcgi_param B http;
    server { listen 8080; root "{root}"; fastcgi_param B server;
        location / { fastcgi_pass {php}; fastcgi_param SERVER_SOFTWARE nginx; fastcgi_param C "$request_method $realpath_root"; fastcgi_param D $arg_none if_not_empty; }
    } }`, "root", phpSite(t, "a.php"), "php", php.Addr))
	wantBody(t, ts, "GET", "/a.php?env=test", 200, "")
	p := php.Last(t).Params
	if p["APP_ENV"] != "test" || p["A"] != "http" || p["B"] != "server" || p["SERVER_SOFTWARE"] != "nginx" || !strings.HasPrefix(p["C"], "GET ") || len(p["C"]) < 6 {
		t.Errorf("params: %v", p)
	}
	if _, ok := p["D"]; ok {
		t.Error("if_not_empty parameter sent empty")
	}
}

func TestFastCGIInterceptErrors(t *testing.T) {
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		if r.Params["SCRIPT_NAME"] == "/overload.php" {
			return fcgitest.End(2)
		}
		return fcgitest.OK("Status: "+r.Params["QUERY_STRING"]+"\r\nContent-Type: application/json\r\nX-Powered-By: PHP", `{"error":"app"}`)
	})
	const conf = `http { server { listen 8080; root "{root}"; fastcgi_intercept_errors {on};
    location / { fastcgi_pass {php}; }
    location /custom/ { fastcgi_pass {php}; error_page 404 /404.html; fastcgi_intercept_errors on; }
    location = /404.html { }
    location /down/ { fastcgi_pass {dead}; }
} }`
	dead := freeAddr(t)
	root := phpSite(t, "404.html")
	off := serveConf(t, expand(conf, "root", root, "php", php.Addr, "dead", dead, "on", "off"))
	on := serveConf(t, expand(conf, "root", root, "php", php.Addr, "dead", dead, "on", "on"))
	for _, code := range []int{404, 500, 503} {
		wantBody(t, off, "GET", fmt.Sprintf("/api?%d", code), code, `{"error":"app"}`)
		resp, body := fetchPlain(t, on, "GET", fmt.Sprintf("/api?%d", code))
		wantBuiltin(t, resp, body, code)
	}
	wantBody(t, on, "GET", "/api?200", 200, `{"error":"app"}`)
	for _, ts := range []*httptest.Server{off, on} {
		// crest's own errors always use its page
		for _, p := range []string{"/overload.php", "/down/x.php"} {
			resp, body := fetchPlain(t, ts, "GET", p)
			wantBuiltin(t, resp, body, 502)
		}
	}
	wantBody(t, on, "GET", "/api?404", 404, "")
}

func TestFastCGICache(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		mu.Lock()
		defer mu.Unlock()
		hits++
		return fcgitest.OK("Content-Type: text/html", fmt.Sprintf("%s #%d", r.Params["REQUEST_URI"], hits))
	})
	dir := t.TempDir()
	for name, conf := range map[string]string{
		"nginx": `http { fastcgi_cache_path "{cache}/n" keys_zone=php:1m; fastcgi_cache_valid 200 1m;
  server { listen 8080; root "{root}"; index index.php; fastcgi_cache php;
    location / { try_files $uri $uri/ /index.php?$query_string; }
    location ~ \.php$ { fastcgi_pass {php}; }
    location /live/ { fastcgi_pass {php}; fastcgi_cache off; } } }`,
		"yaml": `http:
  cache_paths: {php: "{cache}/y"}
  fastcgi_cache_valid: [{codes: [200], time: 1m}]
  servers:
    - listen: [8080]
      root: "{root}"
      index: [index.php]
      fastcgi_cache: php
      locations:
        - {path: /, try_files: [$uri, $uri/, "/index.php?$query_string"]}
        - {path: \.php$, match: regex, fastcgi_pass: "{php}"}
        - {path: /live/, fastcgi_pass: "{php}", fastcgi_cache: "off"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "root", phpSite(t, "index.php"), "php", php.Addr, "cache", dir))
			// All run /index.php; only the original URI tells them apart.
			seen := map[string]bool{}
			for _, p := range []string{"/news", "/shop", "/news?p=2", "/posts/1", "/posts/2"} {
				first, a := fetchPlain(t, ts, "GET", p)
				second, b := fetchPlain(t, ts, "GET", p)
				if first.Header.Get("X-Cache-Status") != "MISS" || second.Header.Get("X-Cache-Status") != "HIT" || a != b || !strings.HasPrefix(a, p+" #") || seen[a] {
					t.Errorf("%s: %q %q, then %q %q", p, first.Header.Get("X-Cache-Status"), a, second.Header.Get("X-Cache-Status"), b)
				}
				seen[a] = true
			}
			_, a := fetchPlain(t, ts, "GET", "/live/x")
			if _, b := fetchPlain(t, ts, "GET", "/live/x"); a == b {
				t.Error("fastcgi_cache off was ignored")
			}
			_, a = fetchPlain(t, ts, "POST", "/news")
			if _, b := fetchPlain(t, ts, "POST", "/news"); a == b {
				t.Error("a POST was answered from the cache")
			}
		})
	}
}

func TestFastCGIUpstream(t *testing.T) {
	sock := fcgitest.NewServer(t, "unix", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "socket") })
	backup := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "backup") })
	for name, conf := range map[string]string{
		"nginx": `http { upstream php { server {dead} max_fails=1; server {sock}; server {backup} backup; }
    server { listen 8080; location / { fastcgi_pass php; } } }`,
		"nginx with scheme": `http { upstream php { server {dead}; server {sock}; server {backup} backup; }
    server { listen 8080; location / { fastcgi_pass fastcgi://php; } } }`,
		"yaml": `http:
  upstreams:
    php:
      servers: [{address: "{dead}"}, {address: "{sock}"}, {address: "{backup}", backup: true}]
  servers:
    - {listen: [8080], locations: [{path: /, fastcgi_pass: php}]}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "dead", freeAddr(t), "sock", sock.Addr, "backup", backup.Addr))
			for i := 0; i < 4; i++ {
				wantBody(t, ts, "POST", "/a.php", 200, "socket")
			}
		})
	}
	ts := serveConf(t, expand(`http { upstream php { server {dead}; server unix:/nonexistent.sock; server {backup} backup; }
    server { listen 8080; location / { fastcgi_pass php; } } }`, "dead", freeAddr(t), "backup", backup.Addr))
	wantBody(t, ts, "GET", "/a.php", 200, "")
	wantBody(t, ts, "GET", "/a.php", 200, "backup")
}

func TestFastCGIShutdownClosesIdleConnections(t *testing.T) {
	php := phpServer(t)
	conf := expand(`http { fastcgi_keep_conn on; server { listen 127.0.0.1:{port}; location / { fastcgi_pass {php}; } } }`,
		"php", php.Addr, "port", strings.TrimPrefix(freeAddr(t), "127.0.0.1:"))
	inst := buildInstance(t, conf)
	for i := 0; i < 3; i++ {
		if w := serve(inst, "/a.php"); w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
	}
	if n := php.Last(t).Conn; n != 1 || php.Open() != 1 {
		t.Fatalf("connection %d used, %d open; want one, kept open", n, php.Open())
	}
	inst.Shutdown(context.Background())
	for deadline := time.Now().Add(5 * time.Second); php.Open() != 0; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Shutdown left the idle connection open; php-fpm would keep a worker busy with it")
		}
	}
}

func TestFastCGIStderrGoesToErrorLog(t *testing.T) {
	php := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string {
		return fcgitest.Frame(7, "PHP message: PHP Fatal error: boom") + fcgitest.OK("Status: 500", "")
	})
	log := filepath.Join(t.TempDir(), "error.log")
	ts := serveConf(t, expand(`http { error_log "{log}" error; server { listen 8080; location / { fastcgi_pass {php}; } } }`, "log", log, "php", php.Addr))
	wantBody(t, ts, "GET", "/a.php", 500, "")
	b, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(b), "PHP Fatal error: boom") {
		t.Errorf("error_log: %q %v", b, err)
	}
}

func TestFastCGIBodyLimit(t *testing.T) {
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; client_max_body_size 1k; location / { fastcgi_pass {php}; } } }`, "php", php.Addr))
	for _, chunked := range []bool{false, true} {
		var body io.Reader = strings.NewReader(strings.Repeat("x", 5000))
		if chunked {
			body = struct{ io.Reader }{body}
		}
		resp, err := http.Post(ts.URL+"/a.php", "text/plain", body)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		wantBuiltin(t, resp, string(b), 413)
	}
	wantBody(t, ts, "POST", "/a.php", 200, "")
}

// Where file names ignore case, so must the location that runs scripts.
func TestFastCGICaselessFileSystem(t *testing.T) {
	root := phpSite(t, "config.php")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}"; location ~ \.php$ { fastcgi_pass {php}; } } }`, "root", root, "php", php.Addr))
	resp, body := fetchPlain(t, ts, "GET", "/config.PHP")
	if strings.Contains(body, "secret") {
		t.Fatalf("the script's source was sent: %d", resp.StatusCode)
	}
	if want := map[bool]int{true: 200, false: 404}[caselessFS]; resp.StatusCode != want {
		t.Errorf("status %d, want %d", resp.StatusCode, want)
	}
}

// The same if PHP is only reached through a @named location.
func TestFastCGICaselessNamedLocation(t *testing.T) {
	root := phpSite(t, "index.php", "a.txt")
	php := phpServer(t)
	for name, conf := range map[string]string{
		"nginx": `http { server { listen 8080; root "{root}";
    location / { try_files $uri =404; }
    location ~ \.php$ { try_files /none @php; }
    location @php { fastcgi_pass {php}; }
} }`,
		"yaml": `http:
  servers:
    - listen: [8080]
      root: "{root}"
      locations:
        - {path: /, try_files: [$uri, =404]}
        - {path: \.php$, match: regex, try_files: [/none, "@php"]}
        - {path: "@php", fastcgi_pass: "{php}"}
`,
	} {
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(conf, "root", root, "php", php.Addr))
			wantBody(t, ts, "GET", "/index.php", 200, "ran /index.php [] ")
			wantBody(t, ts, "GET", "/a.txt", 200, "static a.txt")
			if caselessFS {
				wantBody(t, ts, "GET", "/index.PHP", 200, "ran /index.PHP [] ")
				wantBody(t, ts, "GET", "/Index.Php", 200, "ran /Index.Php [] ")
			} else {
				wantBody(t, ts, "GET", "/index.PHP", 404, "")
			}
		})
	}
}

// A client that stops its upload when the 401 arrives, like curl, must also get
// the end of the response, through everything a location can put around it.
func TestFastCGIEarlyAnswerToStalledUpload(t *testing.T) {
	const page = "<p>log in"
	php := fcgitest.NewHastyServer(t, fcgitest.OK("Status: 401\r\nContent-Type: text/html", page))
	for name, settings := range map[string]string{
		"keep_conn off": "",
		"keep_conn on":  "fastcgi_keep_conn on;",
		"unbuffered":    "fastcgi_buffering off;",
		"all wrappers": `gzip on; add_header X-A b always; expires 1h; limit_rate 1m; client_max_body_size 8m;
			fastcgi_cache z; auth_basic off;`,
		"intercepted": "fastcgi_intercept_errors on;",
	} {
		settings := settings
		t.Run(name, func(t *testing.T) {
			ts := serveConf(t, expand(`http { fastcgi_cache_path "{cache}" keys_zone=z:1m;
				server { listen 8080; location / { fastcgi_pass {php}; {settings} } } }`,
				"cache", t.TempDir(), "php", php, "settings", settings))
			c, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(10 * time.Second))
			answered, stopped := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(stopped)
				const size, chunk = 8 << 20, 4 << 10
				fmt.Fprintf(c, "POST /a.php HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
				for n := 0; n < size; n += chunk {
					select {
					case <-answered:
						return
					case <-time.After(time.Millisecond):
					}
					if _, err := c.Write(make([]byte, chunk)); err != nil {
						return
					}
				}
			}()
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			close(answered)
			<-stopped
			if err != nil {
				t.Fatalf("no response: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 401 || !resp.Close {
				t.Errorf("got %d, close %v, %v", resp.StatusCode, resp.Close, err)
			}
			if name == "intercepted" {
				wantBuiltin(t, resp, string(body), 401)
			} else if string(body) != page {
				t.Errorf("got body %q", body)
			}
		})
	}
}

func TestFastCGIReturnWins(t *testing.T) {
	ts := serveConf(t, `http { server { listen 8080; location / { fastcgi_pass 127.0.0.1:1; return 204; } } }`)
	wantBody(t, ts, "GET", "/", 204, "")
}

func TestValidateFastCGI(t *testing.T) {
	loc := func(s string) string { return "http { server { listen 8080; location / { " + s + " } } }" }
	for src, want := range map[string]string{
		loc("fastcgi_pass php;"): `fastcgi_pass "php"`,
		loc("fastcgi_pass 127.0.0.1:9000; fastcgi_split_path_info ^(.+\\.php)$;"):                  "two captures",
		loc("fastcgi_pass 127.0.0.1:9000; fastcgi_split_path_info ^(.+\\.php(/.*)$;"):              "invalid regex",
		loc("fastcgi_pass 127.0.0.1:9000; fastcgi_cache none;"):                                    `fastcgi_cache zone "none"`,
		loc("fastcgi_pass unix:/run/php/php-fpm.sock; fastcgi_split_path_info ^(.+\\.php)(/.*)$;"): "",
		loc("fastcgi_pass 127.0.0.1:9000; include fastcgi_params;"):                                "",
	} {
		file := filepath.Join(t.TempDir(), "nginx.conf")
		mustWrite(t, file, src)
		cfg, err := config.LoadFile(file)
		if err == nil {
			err = Validate(cfg)
		}
		switch {
		case want == "" && err != nil:
			t.Errorf("%s\n  rejected: %v", src, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s\n  got %v, want an error naming %s", src, err, want)
		}
	}
}
