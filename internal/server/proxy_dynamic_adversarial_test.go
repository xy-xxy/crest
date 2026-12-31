package server

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"crest/internal/handler"
)

// The dialer records even unsuccessful TLS attempts. An upstream connection
// failure that happens to produce the same 502 must not satisfy this test.
func TestDynamicProxyInvalidAuthorityNoDial(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
		server { listen 8080;
			location ~ ^/node([1-8])((?s:.*))$ { proxy_pass https://node$1.example.com$2; }
			location ~ ^/mid/([^/]*)(/.*)$ { proxy_pass https://node$1.example.com$2; }
			location ~ ^/tenant/([^/]*)/(.*)$ { proxy_pass http://$1.internal.local/$2; }
			location ~ ^/fixed([1-8])((?s:.*))$ { proxy_pass http://node$1.example.com:80$2; }
			location ~ ^/bare([1-8])((?s:.*))$ { proxy_pass http://127.0.0.1:900$1$2; }
			location ~ ^/high([1-8])((?s:.*))$ { proxy_pass http://127.0.0.1:500$1$2; }
			location ~ ^/port/([^/]*)/(.*)$ { proxy_pass http://127.0.0.1:$1/$2; }
			location /scheme { proxy_pass $arg_proto://127.0.0.1:8080; }
			location /address { proxy_pass http://$arg_address; }
		}
	}`, dns)
	reject := func(target string) {
		t.Helper()
		w := ask(inst, "gateway.test", target)
		if dialed := dns.take(); dialed != "" {
			t.Errorf("%s: unexpectedly dialed %q", target, dialed)
		}
		if w.Code != 502 || w.Body.String() != RenderErrorPage(502, w.Header().Get("Server")) || w.Header().Get(handler.InternalErrorHeader) != "" {
			t.Errorf("%s: got %d %.80q, want the built-in 502 page", target, w.Code, w.Body)
		}
	}
	for _, v := range []string{"%23", "%3F", "%40", "%0d%0a", "%00", "%09", "%20", "%5B::1", "::1%5D"} {
		reject("/node3" + v)
		reject("/mid/3" + v + "/item")
		reject("/node3" + v + "/item")
		reject("/tenant/abc" + v + "/item")
		reject("/port/80" + v + "/item")
	}
	for _, tail := range []string{".evil.com", "munity", ".community", ":8080", "-evil", "_evil", "1"} {
		reject("/node3" + tail)
		reject("/node3" + tail + "/item")
	}
	// the port is complete: 8080 and 50012 are not what the configuration says
	for _, target := range []string{"/fixed380", "/fixed31", "/bare12", "/high12"} {
		reject(target)
		reject(target + "/item")
	}
	for _, value := range []string{"0", "70000", "65536", "80:80"} {
		reject("/port/" + value + "/item")
	}
	for _, value := range []string{"", "file", "gopher", "http%20", "http%0d%0a"} {
		reject("/scheme?proto=" + value)
	}
	for _, value := range []string{"%5B::1", "::1%5D", "%5B::1%5D%5D", "%5B::1%5Dx:80", "%5B::1%5D:70000"} {
		reject("/address?address=" + value)
	}
}

// What TestDynamicProxyInvalidAuthorityNoDial refuses must not cost the URLs that look
// alike and are meant.
func TestDynamicProxyCompletedAuthority(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
		server { listen 8080;
			location ~ ^/node([1-8])((?s:.*))$ { proxy_pass http://node$1.example.com$2; }
			location ~ ^/fixed([1-8])((?s:.*))$ { proxy_pass http://node$1.example.com:80$2; }
			location ~ ^/bare([1-8])((?s:.*))$ { proxy_pass http://127.0.0.1:900$1$2; }
			location ~ ^/one([1-8]) { proxy_pass http://127.0.0.1:900$1; }
			location ~ ^/args([1-8]) { proxy_pass http://127.0.0.1:900$1$is_args$args; }
			location ~ ^/ip([1-8]) { proxy_pass http://10.0.0.1$1; }
			location ~ ^/name([1-8]) { proxy_pass http://node$1; }
			location ~ ^/short([1-8]) { proxy_pass http://node.a$1; }
		}
	}`, dns)
	for _, tc := range []struct{ target, want, dialed string }{
		{"/node3", "node3.example.com /node3", "node3.example.com:80"},
		{"/node4/-evil", "node4.example.com /-evil", "node4.example.com:80"},
		{"/fixed3", "node3.example.com:80 /fixed3", "node3.example.com:80"},
		{"/fixed4/80?x=1", "node4.example.com:80 /80?x=1", "node4.example.com:80"},
		{"/bare1", "127.0.0.1:9001 /bare1", "127.0.0.1:9001"},
		{"/bare2/2", "127.0.0.1:9002 /2", "127.0.0.1:9002"},
		{"/one8", "127.0.0.1:9008 /one8", "127.0.0.1:9008"},
		{"/args3?x=1", "127.0.0.1:9003 /?x=1", "127.0.0.1:9003"},
		{"/args4", "127.0.0.1:9004 /args4", "127.0.0.1:9004"},
		{"/ip7", "10.0.0.17 /ip7", "10.0.0.17:80"},
		{"/name7", "node7 /name7", "node7:80"},
		{"/short7", "node.a7 /short7", "node.a7:80"},
	} {
		dns.take()
		w := ask(inst, "gateway.test", tc.target)
		if dialed := dns.take(); w.Code != 200 || w.Body.String() != tc.want || dialed != tc.dialed && dialed != "" {
			t.Errorf("%s: got %d %.80q from %q, want %q from %q", tc.target, w.Code, w.Body, dialed, tc.want, tc.dialed)
		}
	}
}

// A client that brings a Host the backends cannot be sent is refused, and the
// upstream goes on serving everyone else.
func TestInvalidUpstreamHostKeepsPool(t *testing.T) {
	const nginxConf = `http { access_log off; error_log stderr crit;
		upstream pool { server {a}; server {b}; }
		server { listen 8080;
			location ~ ^/fixed/([^/]*)/ { proxy_pass http://pool; proxy_set_header Host $1; }
			location ~ ^/named/([^/]*)/(pool)$ { proxy_pass http://$2; proxy_set_header Host $1; }
		}
	}`
	const yamlConf = `error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  upstreams: {pool: {servers: [{address: "{a}"}, {address: "{b}"}]}}
  servers:
    - listen: [8080]
      locations:
        - {path: '^/fixed/([^/]*)/', match: regex, proxy_pass: 'http://pool', proxy_set_header: {Host: $1}}
        - {path: '^/named/([^/]*)/(pool)$', match: regex, proxy_pass: 'http://$2', proxy_set_header: {Host: $1}}
`
	for syntax, conf := range map[string]string{"nginx": nginxConf, "yaml": yamlConf} {
		t.Run(syntax, func(t *testing.T) {
			var hits [2]atomic.Int32
			var addrs [2]string
			for i := range addrs {
				i := i
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits[i].Add(1)
					echo(w, r)
				}))
				defer ts.Close()
				addrs[i] = ts.Listener.Addr().String()
			}
			// connections go where the upstream says
			inst := buildWithDNS(t, expand(conf, "a", addrs[0], "b", addrs[1]), &fakeDNS{})
			for _, location := range []string{"/fixed/", "/named/"} {
				for _, v := range []string{"a%0d%0aX-Admin:%201", "a%0a", "a%00", "a%20b", "a%09", "a%7F", "%C3%A9.xn--0"} {
					w := ask(inst, "front.test", location+v+"/pool")
					if w.Code != 502 || w.Body.String() != RenderErrorPage(502, w.Header().Get("Server")) {
						t.Errorf("%s%s: got %d %.80q, want the built-in 502 page", location, v, w.Code, w.Body)
					}
				}
				if a, b := hits[0].Swap(0), hits[1].Swap(0); a+b != 0 {
					t.Errorf("%s: the backends got %d and %d invalid requests", location, a, b)
				}
				for i := 0; i < 4; i++ {
					want := "ok.test " + location + "ok.test/pool"
					if w := ask(inst, "front.test", location+"ok.test/pool"); w.Code != 200 || w.Body.String() != want {
						t.Errorf("%s: got %d %.80q afterwards, want %q", location, w.Code, w.Body, want)
					}
				}
				if a, b := hits[0].Swap(0), hits[1].Swap(0); a != 2 || b != 2 {
					t.Errorf("%s: %d and %d requests afterwards, want 2 each", location, a, b)
				}
			}
		})
	}
}

func TestDynamicProxyCaptureRequestURI(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
		map $uri $item { ~^/map/[^/]+/(.+)$ $1; }
		server { listen 8080;
			location ~ ^/path/([^/]+)/(.*)$ { proxy_pass http://$1.internal.local/base/$2; }
			location ~ ^/query/([^/]+)/(.*)$ { proxy_pass http://$1.internal.local/base?item=$2; }
			location ~ ^/map/([^/]+)/(.*)$ { proxy_pass http://$1.internal.local/base?item=$item; }
			location /rewrite/ { rewrite ^/rewrite/([^/]+)/(.*)$ /$2 break; proxy_pass http://$1.internal.local; }
			location /guard/ { rewrite ^/guard/([^/]+)/(.*)$ /fixed break; proxy_pass http://$1.internal.local/base/$2; }
		}
	}`, dns)
	for _, tc := range []struct{ name, path, want string }{
		{"encoded", "/path/app/%E4%B8%AD%E6%96%87%20a%23b%3Fx=1?old=%26", "/base/%E4%B8%AD%E6%96%87%20a%23b%3Fx=1?old=%26"},
		{"dot-segments", "/path/app/a/%2E%2E/b%3Fadmin=1?x=2", "/base/b%3Fadmin=1?x=2"},
		{"in-base", "/guard/app/a/../b?q=ok", "/base/b?q=ok"},
		{"outside-base", "/guard/app/../other", ""},
		{"outside-base-backslash", "/guard/app/..%5Cother", ""},
		{"query", "/query/app/a%26flag=1%23b%20c?old=1", "/base?item=a%26flag=1%23b%20c"},
		{"map-query", "/map/app/a%26flag=1%23b%20c?old=1", "/base?item=a%26flag=1%23b%20c"},
		{"rewrite", "/rewrite/app/a%23b%3Fflag=1?old=1", "/a%23b%3Fflag=1?old=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := ask(inst, "gateway.test", tc.path)
			dialed := dns.take()
			if tc.want == "" {
				if dialed != "" || w.Code != 502 || w.Body.String() != RenderErrorPage(502, w.Header().Get("Server")) {
					t.Errorf("%s: got %d %.80q, dialed %q; want local 502", tc.path, w.Code, w.Body, dialed)
				}
				return
			}
			if want := "app.internal.local " + tc.want; w.Code != 200 || w.Body.String() != want {
				t.Errorf("%s: got %d %.100q, want 200 %q", tc.path, w.Code, w.Body, want)
			}
		})
	}
}

// A named group that collides with a request variable remains accessible
// by number. The variable must still describe the request.
func TestDynamicProxyCaptureBuiltinNames(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
		server { listen 8080;
			location ~ ^/v/(?<host>a)(?<arg_mode>b)(?<cookie_tag>c)(?<http_x_item>d)(e)(f)(g)(h)(?<last>i)$ {
				proxy_pass http://node$9.test/$1$2$3$4$5$6$7$8$9?;
				proxy_set_header X-T "$host:$arg_mode:$cookie_tag:$http_x_item:$last";
			}
		}
	}`, dns)
	w := ask(inst, "front.test", "/v/abcdefghi?mode=normal", "Cookie", "tag=green", "X-Item", "book")
	const want = "nodei.test /abcdefghi [front.test:normal:green:book:i]"
	if w.Code != 200 || w.Body.String() != want {
		t.Errorf("got %d %.100q, want 200 %q", w.Code, w.Body, want)
	}
}

func TestDynamicProxyCaptureTransitions(t *testing.T) {
	_, dns := startEcho(t)
	root := phpSite(t, "docs/index.html")
	inst := buildWithDNS(t, expand(`http { access_log off; error_log stderr crit;
		map $arg_region $region { ~^([a-z]+)-([0-9]+)$ $2-$1; }
		map $region $node { ~^([0-9]+)-(?<area>[a-z]+)$ node$1.$area; }
		map $node $target { default $node.test; }
		map $uri $left { default $right; }
		map $uri $right { default $left; }
		server { listen 8080; server_name ~^(?<tenant>[^.]+)\.test$; root "{root}"; index index.html;
			location ~ ^/(?<section>docs)/$ { try_files $uri /missing; }
			location ~ ^/missing/(?<section>[a-z]+)$ { try_files $uri /fallback; }
			location ~ ^/map/([a-z]+)/([0-9]+)$ {
				proxy_pass http://$target/$1/$2?;
				proxy_set_header X-T "$1:$2:$tenant:$region:$target:[$left][$right]:$1";
			}
			location / {
				proxy_pass http://$1.internal.local;
				proxy_set_header X-T "$tenant:$section:$1";
			}
		}
	}`, "root", root), dns)
	for _, tc := range []struct{ host, path, want string }{
		{"one.test", "/plain", "one.internal.local /plain [one::one]"},
		{"two.test", "/docs/?p=1", "two.internal.local /docs/index.html?p=1 [two:docs:two]"},
		{"one.test", "/missing/help", "one.internal.local /fallback [one:help:one]"},
		{"two.test", "/map/cart/7?region=eu-4", "node4.eu.test /cart/7 [cart:7:two:4-eu:node4.eu.test:[][]:cart]"},
		{"one.test", "/map/doc/9?region=us-2", "node2.us.test /doc/9 [doc:9:one:2-us:node2.us.test:[][]:doc]"},
		{"two.test", "/plain", "two.internal.local /plain [two::two]"},
	} {
		w := ask(inst, tc.host, tc.path)
		if w.Code != 200 || w.Body.String() != tc.want {
			t.Errorf("%s%s: got %d %.120q, want %q", tc.host, tc.path, w.Code, w.Body, tc.want)
		}
	}
}

func TestDynamicProxyCacheDistinctPorts(t *testing.T) {
	var ports [2]string
	var hits [2]atomic.Int32
	for i := range ports {
		i := i
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits[i].Add(1)
			fmt.Fprintf(w, "backend-%d %s", i, r.RequestURI)
		}))
		defer s.Close()
		_, port, err := net.SplitHostPort(s.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		ports[i] = port
	}
	inst := buildSub(t, expand(`http { access_log off; proxy_cache_path "{dir}" keys_zone=z:1m;
		server { listen 8080; location /p/ {
			rewrite ^/p/([0-9]+)/(.*)$ /$2 break;
			proxy_pass http://127.0.0.1:$1; proxy_cache z; proxy_cache_valid 1m;
		} }
	}`, "dir", t.TempDir()))
	for _, status := range []string{"MISS", "HIT"} {
		for i, port := range ports {
			w := ask(inst, "site.test", "/p/"+port+"/item?k=1")
			if got, want := w.Header().Get("X-Cache-Status"), fmt.Sprintf("backend-%d /item?k=1", i); w.Code != 200 || w.Body.String() != want || got != status {
				t.Errorf("port %s: got %d %q %s, want 200 %q %s", port, w.Code, w.Body, got, want, status)
			}
		}
	}
	if a, b := hits[0].Load(), hits[1].Load(); a != 1 || b != 1 {
		t.Errorf("origin hits %d and %d, want one each", a, b)
	}
}

// Identical concatenated variable values need not mean identical upstream
// requests. The boundaries of the URL components matter on cache hits too.
func TestDynamicProxyCacheBoundaries(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, expand(`http { access_log off; error_log stderr crit;
		proxy_cache_path "{dir}" keys_zone=z:1m;
		server { listen 8080; proxy_cache z; proxy_cache_valid 1m;
			location /file { proxy_pass http://origin.test/$http_x_file?lang=$http_x_lang; }
			location /target { proxy_pass http://$http_x_node/$http_x_file; }
		}
	}`, "dir", t.TempDir()), dns)
	t.Run("path-query", func(t *testing.T) {
		for _, status := range []string{"MISS", "HIT"} {
			for _, tc := range []struct{ file, lang, want string }{
				{"doc?lang=de", "en", "origin.test /doc%3Flang=de?lang=en"},
				{"doc", "de?lang=en", "origin.test /doc?lang=de?lang=en"},
			} {
				w := ask(inst, "front.test", "/file", "X-File", tc.file, "X-Lang", tc.lang)
				if got := w.Header().Get("X-Cache-Status"); w.Code != 200 || got != status || w.Body.String() != tc.want {
					t.Errorf("file=%q lang=%q: got %d %s %q, want 200 %s %q", tc.file, tc.lang, w.Code, got, w.Body, status, tc.want)
				}
			}
		}
	})
	t.Run("authority-path", func(t *testing.T) {
		dns.take()
		reject := func() {
			t.Helper()
			w := ask(inst, "front.test", "/target", "X-Node", "origin.test/folder", "X-File", "item")
			if dialed := dns.take(); w.Code != 502 || w.Body.String() != RenderErrorPage(502, w.Header().Get("Server")) || dialed != "" {
				t.Errorf("invalid host: got %d %s %.80q, dialed %q; want built-in 502", w.Code, w.Header().Get("X-Cache-Status"), w.Body, dialed)
			}
		}
		reject()
		w := ask(inst, "front.test", "/target", "X-Node", "origin.test", "X-File", "folder/item")
		if w.Code != 200 || w.Body.String() != "origin.test /folder/item" || w.Header().Get("X-Cache-Status") != "MISS" {
			t.Fatalf("priming request: %d %v %q", w.Code, w.Header(), w.Body)
		}
		dns.take()
		reject()
	})
}
