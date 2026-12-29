package server

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crest/internal/fcgitest"
)

// Only the directory requires login. The same PHP location also handles
// public requests, for which client-supplied credentials prove nothing.
func TestFastCGIRedirectAccess(t *testing.T) {
	root := phpSite(t, "admin/index.php", "denied/index.php", "index.php")
	users := filepath.Join(t.TempDir(), "htpasswd")
	mustWrite(t, users, "bob:pw\n")
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}"; index index.php;
		location /admin/ {
			auth_basic "private"; auth_basic_user_file "{users}";
			try_files $uri $uri/ /index.php?$query_string;
		}
		location /denied/ { deny all; try_files $uri $uri/ /index.php?$query_string; }
		location ~ \.php$ { try_files $uri =404; fastcgi_pass {php}; }
	} }`, "root", root, "users", users, "php", php.Addr))

	for _, tc := range []struct {
		name, path, auth, script, user string
		code                           int
	}{
		{"index challenge", "/admin/", "", "", "", 401},
		{"index forbidden", "/denied/", "", "", "", 403},
		{"fallback challenge", "/admin/posts", "", "", "", 401},
		{"fallback wrong password", "/admin/posts", "Basic Ym9iOmJhZA==", "", "", 401},
		{"fallback forbidden", "/denied/posts", "", "", "", 403},
		{"index login", "/admin/", "Basic Ym9iOnB3", "/admin/index.php", "bob", 200},
		{"fallback login", "/admin/posts", "Basic Ym9iOnB3", "/index.php", "bob", 200},
		{"public", "/index.php", "Basic Ym9iOnB3", "/index.php", "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(php.Requests())
			resp, _ := fetchPlain(t, ts, "GET", tc.path, "Authorization", tc.auth, "Proxy", "http://evil:1234")
			got := php.Requests()[before:]
			if tc.code != 200 {
				if resp.StatusCode != tc.code || len(got) != 0 {
					t.Errorf("%s: status %d, PHP calls %d; want %d and no PHP calls", tc.path, resp.StatusCode, len(got), tc.code)
				}
				if tc.code == 401 && resp.Header.Get("WWW-Authenticate") != `Basic realm="private"` {
					t.Errorf("missing login challenge: %q", resp.Header.Get("WWW-Authenticate"))
				}
				return
			}
			if resp.StatusCode != 200 || len(got) != 1 {
				t.Fatalf("%s: status %d, PHP calls %d; want 200 and one call", tc.path, resp.StatusCode, len(got))
			}
			p := got[0].Params
			if _, present := p["HTTP_PROXY"]; present {
				t.Error("Proxy header reached PHP as HTTP_PROXY")
			}
			if p["SCRIPT_NAME"] != tc.script || p["REMOTE_USER"] != tc.user {
				t.Errorf("%s: script %q REMOTE_USER %q, want %q and %q", tc.path, p["SCRIPT_NAME"], p["REMOTE_USER"], tc.script, tc.user)
			}
		})
	}
}

func TestFastCGITryFilesScriptCandidate(t *testing.T) {
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}";
		location / { try_files $uri $uri.php =404; }
		location ~ \.php$ { try_files $uri =404; fastcgi_pass {php}; }
	} }`, "root", phpSite(t, "index.php", "style.css"), "php", php.Addr))
	wantBody(t, ts, "GET", "/style.css", 200, "static style.css")
	wantBody(t, ts, "GET", "/index.php", 200, "ran /index.php [] ")
	resp, body := fetchPlain(t, ts, "GET", "/index")
	if strings.Contains(body, "<?php") {
		t.Errorf("try_files matched index.php and returned PHP source (status %d)", resp.StatusCode)
	}
}

func TestFastCGIRedirectLimits(t *testing.T) {
	for _, tc := range []struct{ name, path, targetLimits string }{
		{"index", "/blog/", "limit_conn c 1; limit_req zone=r burst=1 nodelay;"},
		{"fallback", "/blog/missing", "limit_conn c 1; limit_req zone=r burst=1 nodelay;"},
		{"fallback with directory limits only", "/blog/missing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrived, release := make(chan struct{}), make(chan struct{})
			php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
				if r.Params["QUERY_STRING"] == "hold" {
					close(arrived)
					<-release
				}
				return fcgitest.OK("Content-Type: text/plain", "done")
			})
			inst := buildInstance(t, expand(`http {
				limit_req_zone $remote_addr zone=r:1m rate=1r/m;
				limit_conn_zone $remote_addr zone=c:1m;
				server { listen 8080; root "{root}"; index index.php;
					location /blog/ {
						limit_conn c 1; limit_req zone=r burst=1 nodelay;
						try_files $uri $uri/ /index.php?$query_string;
					}
					location ~ \.php$ { {limits} fastcgi_pass {php}; }
				} }`, "root", phpSite(t, "blog/index.php", "index.php"), "php", php.Addr, "limits", tc.targetLimits))
			defer inst.Shutdown(context.Background())
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- serve(inst, tc.path+"?hold") }()
			select {
			case <-arrived:
			case w := <-done:
				close(release)
				t.Fatalf("first request failed before reaching PHP: %d", w.Code)
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("first request did not reach PHP")
			}
			concurrent := serve(inst, tc.path)
			close(release)
			if concurrent.Code != 503 {
				t.Errorf("limit_conn 1 allowed a concurrent request: %d", concurrent.Code)
			}
			if first := <-done; first.Code != 200 || first.Body.String() != "done" {
				t.Errorf("first request returned %d", first.Code)
			}
			// The concurrent rejection should not cost a rate token. One
			// more request fits the burst after the first slot is released.
			for j, want := range []int{200, 503} {
				if w := serve(inst, tc.path); w.Code != want {
					t.Errorf("after release, request %d returned %d, want %d", j+1, w.Code, want)
				}
			}
			if n := len(php.Requests()); n != 2 {
				t.Errorf("PHP got %d requests, want 2", n)
			}
		})
	}
}

func TestFastCGIPathVariants(t *testing.T) {
	php := phpServer(t)
	ts := serveConf(t, expand(`http { server { listen 8080; root "{root}"; index index.php;
		location ~ \.php$ { try_files $uri =404; fastcgi_pass {php}; }
		location ~ ^/Orders$ { return 201; }
		location ~* ^/Health$ { return 204; }
	} }`, "root", phpSite(t, "index.php"), "php", php.Addr))
	for _, path := range []string{"//index.php", "/%5Cindex.php", "/sub/../index.php"} {
		wantBody(t, ts, "GET", path, 200, "ran /index.php [] ")
	}
	for _, path := range []string{"/index.php/", "/index.php.", "/index.php%20", "/index.php::$DATA"} {
		wantBody(t, ts, "GET", path, 404, "")
	}
	if n := len(php.Requests()); n != 3 {
		t.Errorf("PHP got %d requests, want only the three normalized script paths", n)
	}
	// README documents caseless regexes for the whole FastCGI vhost on
	// Windows and macOS. The flag must not affect an unrelated server.
	if caselessFS {
		wantBody(t, ts, "GET", "/index.PHP", 200, "ran /index.PHP [] ")
		wantBody(t, ts, "GET", "/orders", 201, "")
	} else {
		wantBody(t, ts, "GET", "/index.PHP", 404, "")
		wantBody(t, ts, "GET", "/orders", 404, "")
	}
	wantBody(t, ts, "GET", "/health", 204, "")
	plain := serveConf(t, `http { server { listen 8080;
		location / { return 404; }
		location ~ ^/Orders$ { return 201; }
		location ~* ^/Health$ { return 204; }
	} }`)
	wantBody(t, plain, "GET", "/orders", 404, "")
	wantBody(t, plain, "GET", "/Orders", 201, "")
	wantBody(t, plain, "GET", "/health", 204, "")
}

func TestFastCGIRedirectActuator(t *testing.T) {
	php := phpServer(t)
	inst := buildInstance(t, expand(`http { server { listen 8080; root "{root}";
		error_page 403 /index.php;
		location /docs/ { index /actuator/index.php; }
		location /posts/ { try_files $uri /actuator/index.php?s=$uri&$args; }
		location ~ \.php$ { fastcgi_pass {php}; }
	} }`, "root", phpSite(t, "docs/file", "actuator/index.php", "index.php"), "php", php.Addr))
	defer inst.Shutdown(context.Background())
	for _, path := range []string{"/docs/", "/posts/2?a=b"} {
		assertActuatorDenied(t, serve(inst, path), "GET")
	}
	if n := len(php.Requests()); n != 0 {
		t.Errorf("blocked redirects reached PHP %d times", n)
	}
}
