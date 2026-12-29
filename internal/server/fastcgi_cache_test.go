package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"crest/internal/fcgitest"
)

func TestFastCGICacheSetCookie(t *testing.T) {
	for _, tc := range []struct{ name, first string }{
		{"one cookie", ""}, {"two cookies", "Set-Cookie: theme=blue\r\n"}, {"empty first field", "Set-Cookie:\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			php := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string {
				id := fmt.Sprint(hits.Add(1))
				return fcgitest.OK(tc.first+"Set-Cookie: session="+id, "user "+id)
			})
			cache := t.TempDir()
			ts := serveConf(t, expand(`http {
				fastcgi_cache_path "{cache}" keys_zone=pages:1m;
				fastcgi_cache_valid any 1m;
				server { listen 8080; location / { fastcgi_cache pages; fastcgi_pass {php}; } }
			}`, "cache", cache, "php", php.Addr))
			for _, id := range []string{"1", "2"} {
				resp, body := fetchPlain(t, ts, "GET", "/login.php")
				cookies := resp.Header.Values("Set-Cookie")
				if resp.StatusCode != 200 || body != "user "+id || len(cookies) == 0 || cookies[len(cookies)-1] != "session="+id || resp.Header.Get("X-Cache-Status") == "HIT" {
					t.Errorf("client %s received %d %q cookies %q cache %q", id, resp.StatusCode, body, cookies, resp.Header.Get("X-Cache-Status"))
				}
			}
			if n := cacheFiles(t, cache); n != 0 || hits.Load() != 2 {
				t.Errorf("cookie response left %d cache files, PHP got %d requests; want 0 and 2", n, hits.Load())
			}
		})
	}
}

// PHP frameworks and session_start() both send Cache-Control, and header() with
// replace=false keeps the two lines apart.
func TestFastCGICacheEveryCacheControl(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		cached       bool
	}{
		{"private in the second line", "Cache-Control: public, max-age=60\r\nCache-Control: private, no-store", false},
		{"no-cache in the second line", "Cache-Control: public, max-age=60\r\nCache-Control: no-cache", false},
		{"max-age=0 in the second line", "Cache-Control: public, max-age=60\r\nCache-Control: max-age=0", false},
		{"empty first line", "Cache-Control:\r\nCache-Control: private", false},
		{"cacheable lines", "Cache-Control: public\r\nCache-Control: max-age=60", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			php := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string {
				return fcgitest.OK(tc.header, fmt.Sprint("user ", hits.Add(1)))
			})
			cache := t.TempDir()
			ts := serveConf(t, expand(`http {
				fastcgi_cache_path "{cache}" keys_zone=pages:1m;
				fastcgi_cache_valid any 1m;
				server { listen 8080; location / { fastcgi_cache pages; fastcgi_pass {php}; } }
			}`, "cache", cache, "php", php.Addr))
			second, files := "user 2", 0
			if tc.cached {
				second, files = "user 1", 1
			}
			wantBody(t, ts, "GET", "/account.php", 200, "user 1")
			wantBody(t, ts, "GET", "/account.php", 200, second)
			if n := cacheFiles(t, cache); n != files {
				t.Errorf("%d cache files, want %d", n, files)
			}
		})
	}
}

func TestFastCGICacheOwnErrors(t *testing.T) {
	php := phpServer(t)
	cache := t.TempDir()
	ts := serveConf(t, expand(`http {
		fastcgi_cache_path "{cache}" keys_zone=pages:1m;
		fastcgi_cache_valid any 1m;
		upstream php { server {php} max_fails=1 fail_timeout=1m; }
		server { listen 8080; client_max_body_size 1k; fastcgi_cache pages;
			location / { fastcgi_pass php; }
			location /down { fastcgi_pass {dead}; }
		}
	}`, "cache", cache, "php", php.Addr, "dead", freeAddr(t)))
	for i := 0; i < 2; i++ {
		resp, body := fetchPlain(t, ts, "GET", "/down.php")
		wantBuiltin(t, resp, body, 502)
		if resp.Header.Get("X-Cache-Status") == "HIT" || cacheFiles(t, cache) != 0 {
			t.Fatal("cached a connection failure")
		}
	}

	// Use a GET with no known length so both the cache and FastCGI's
	// chunked-body reader run. A POST would always bypass the cache.
	body := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", 1025))}
	req, err := http.NewRequest("GET", ts.URL+"/upload.php", body)
	if err != nil {
		t.Fatal(err)
	}
	req.TransferEncoding = []string{"chunked"}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	wantBuiltin(t, resp, string(b), 413)
	if n := cacheFiles(t, cache); n != 0 || len(php.Requests()) != 0 {
		t.Fatalf("oversized request: cache files %d, PHP calls %d", n, len(php.Requests()))
	}
	// Same key, same single upstream. A MarkDown on 413 would produce a
	// 502 here, and a poisoned cache would reproduce the previous error.
	for _, status := range []string{"MISS", "HIT"} {
		r := wantBody(t, ts, "GET", "/upload.php", 200, "ran /upload.php [] ")
		if got := r.Header.Get("X-Cache-Status"); got != status {
			t.Errorf("cache %q, want %q", got, status)
		}
	}
	if n := len(php.Requests()); n != 1 {
		t.Errorf("PHP got %d requests, want 1", n)
	}
}

func TestFastCGIInterceptForgedHeaders(t *testing.T) {
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		marker := "X-Crest-Internal: 1"
		if r.Params["SCRIPT_NAME"] == "/intercept.php" {
			marker = "X-Crest-Pass-Error: 1"
		}
		return fcgitest.OK("Status: 404 Not Found\r\n"+marker, "application error")
	})
	ts := serveConf(t, expand(`http { server { listen 8080;
		location /intercept.php { fastcgi_pass {php}; fastcgi_intercept_errors on; }
		location /pass.php { fastcgi_pass {php}; fastcgi_intercept_errors off; }
	} }`, "php", php.Addr))
	resp, body := fetchPlain(t, ts, "GET", "/intercept.php")
	wantBuiltin(t, resp, body, 404)
	wantBody(t, ts, "GET", "/pass.php", 404, "application error")
}

func TestFastCGIReloadDrainsAndTransfersCache(t *testing.T) {
	php := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		return fcgitest.OK("Content-Type: text/plain", r.Params["GENERATION"]+" "+r.Params["REQUEST_URI"])
	})
	arrived, release := make(chan struct{}, 1), make(chan struct{})
	slow := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		arrived <- struct{}{}
		<-release
		return fcgitest.OK("Content-Type: text/plain", r.Params["GENERATION"]+" slow")
	})
	cache, addr := t.TempDir(), freeAddr(t)
	conf := func(generation string) string {
		return expand(`http {
			access_log off;
			fastcgi_cache_path "{cache}" keys_zone=pages:1m;
			fastcgi_cache_valid 200 1m;
			fastcgi_keep_conn on;
			fastcgi_param GENERATION {gen};
			server { listen {addr}; fastcgi_cache pages;
				location / { fastcgi_pass {php}; }
				location /slow { fastcgi_pass {slow}; }
			}
		}`, "cache", cache, "addr", addr, "php", php.Addr, "slow", slow.Addr, "gen", generation)
	}
	waitOpen := func(s *fcgitest.Server, want int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); s.Open() != want; time.Sleep(2 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s still has %d connections, want %d", s.Addr, s.Open(), want)
			}
		}
	}
	// A failed assertion during handoff must still drain both instances,
	// including an asynchronous shutdown that may already be running.
	shutdown := func(inst *Instance) func() error {
		var once sync.Once
		var err error
		stop := func() error {
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				err = inst.Shutdown(ctx)
			})
			return err
		}
		t.Cleanup(func() { stop() })
		return stop
	}
	old := buildInstance(t, conf("old"))
	stopOld := shutdown(old)
	oldErr := startInstance(t, old)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	mustFetch(t, addr, "/a.php", "old /a.php")
	mustFetch(t, addr, "/b.php", "old /b.php")
	if php.Last(t).Conn != 1 || php.Open() != 1 {
		t.Fatal("expected one reused connection before reload")
	}

	result := make(chan string, 1)
	go func() {
		code, body, err := fetch(addr, "/slow.php")
		result <- fmt.Sprintf("%d %s %v", code, body, err)
	}()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("old instance did not reach the slow worker")
	}
	next := buildReplacing(t, conf("new"), old)
	stopNext := shutdown(next)
	nextErr, err := next.StartReplacing(old)
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan error, 1)
	go func() { drained <- stopOld() }()
	// Shutdown releases the idle worker before it waits for the busy one.
	waitOpen(php, 0)
	if slow.Open() != 1 {
		t.Fatal("shutdown interrupted the active PHP request")
	}
	mustFetch(t, addr, "/a.php", "old /a.php")
	mustFetch(t, addr, "/new.php", "new /new.php")
	unblock()
	if got := <-result; got != "200 old slow <nil>" {
		t.Errorf("in-flight request returned %q", got)
	}
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	waitOpen(slow, 0)
	// The old instance may publish its final response into the shared
	// cache, but may not close the cache or the new instance's pool.
	mustFetch(t, addr, "/slow.php", "old slow")
	mustFetch(t, addr, "/b.php", "old /b.php")
	mustFetch(t, addr, "/new.php", "new /new.php")
	if len(php.Requests()) != 3 || len(slow.Requests()) != 1 || php.Open() != 1 {
		t.Errorf("after handoff: PHP calls %d, slow calls %d, open %d", len(php.Requests()), len(slow.Requests()), php.Open())
	}
	if err := stopNext(); err != nil {
		t.Fatal(err)
	}
	waitOpen(php, 0)
	if n := cacheFiles(t, cache); n != 0 {
		t.Errorf("shutdown left %d cache files", n)
	}
	assertNoServeError(t, oldErr)
	assertNoServeError(t, nextErr)
}
