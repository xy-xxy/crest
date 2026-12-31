package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"crest/internal/config"
	"crest/internal/handler"
)

// fakeDNS leads every connection of proxy_pass to one address, whatever name it is
// for, and records the names. Without that address, connections go where they should.
type fakeDNS struct {
	to   string
	mu   sync.Mutex
	seen []string
}

func (d *fakeDNS) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.seen = append(d.seen, addr)
	d.mu.Unlock()
	if d.to != "" {
		addr = d.to
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

// take returns the addresses dialed since the last call.
func (d *fakeDNS) take() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := strings.Join(d.seen, " ")
	d.seen = nil
	return s
}

// buildWithDNS builds conf, in nginx syntax or YAML, and validates it like -t.
func buildWithDNS(t *testing.T, conf string, dns *fakeDNS) *Instance {
	t.Helper()
	name := "crest.conf"
	if !strings.HasPrefix(conf, "http {") {
		name = "crest.yml"
	}
	cfg, err := config.LoadBytes(filepath.Join(t.TempDir(), name), []byte(conf))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	inst, err := NewWithOptions(cfg, Options{dial: dns.dial})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inst.Shutdown(context.Background()) })
	return inst
}

// ask sends target, as written, and returns the status and body.
func ask(inst *Instance, host, target string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", target, nil)
	if host != "" {
		r.Host = host
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	inst.Addrs[0].ServeHTTP(w, r)
	return w
}

// echo answers with the Host and URI a backend was sent, and X-T if there is one.
func echo(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "%s %s", r.Host, r.RequestURI)
	if v := r.Header.Get("X-T"); v != "" {
		fmt.Fprintf(w, " [%s]", v)
	}
}

func startEcho(t *testing.T) (addr string, dns *fakeDNS) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(echo))
	t.Cleanup(ts.Close)
	addr = ts.Listener.Addr().String()
	return addr, &fakeDNS{to: addr}
}

// Every case is a server block in both syntaxes, and what the backend must get.
func TestDynamicProxyPass(t *testing.T) {
	type request struct{ host, target, want string }
	for _, c := range []struct {
		name, nginx, yaml string
		requests          []request
	}{
		{"eight services in one location", `
        location ~ ^/svc([1-8])(/.*)?$ { proxy_pass http://node$1.test.local:8080$2; }
        location ~ ^/bare([1-8]) { proxy_pass http://127.0.0.1:900$1; }
        location ~ ^/id(?<id>[1-8])/(?<rest>.*)$ { proxy_pass http://node${id}.test.local/$rest; proxy_set_header X-T $id-$1-$rest; }`, `
        - {path: '^/svc([1-8])(/.*)?$', match: regex, proxy_pass: 'http://node$1.test.local:8080$2'}
        - {path: '^/bare([1-8])', match: regex, proxy_pass: 'http://127.0.0.1:900$1'}
        - {path: '^/id(?<id>[1-8])/(?<rest>.*)$', match: regex, proxy_pass: 'http://node${id}.test.local/$rest', proxy_set_header: {X-T: '$id-$1-$rest'}}`,
			[]request{
				{"", "/svc1/a/b?x=1", "node1.test.local:8080 /a/b?x=1"},
				{"", "/svc8/", "node8.test.local:8080 /"},
				{"", "/svc3?x=1", "node3.test.local:8080 /svc3?x=1"}, // no URI at all, as in nginx
				{"", "/svc2/a%23b%3Fc%20d", "node2.test.local:8080 /a%23b%3Fc%20d"},
				{"", "/bare4/a%2Fb?q", "127.0.0.1:9004 /bare4/a%2Fb?q"},
				{"", "/id5/x/y?z=1", "node5.test.local /x/y?z=1 [5-5-x/y]"},
				{"", "/svc9/a", ""},
			}},
		{"query string", `
        location ~ ^/keep(\d)/(.*)$ { proxy_pass http://n$1.test.local/$2; }
        location ~ ^/args(\d)/(.*)$ { proxy_pass http://n$1.test.local/$2$is_args$args; }
        location ~ ^/drop(\d)/(.*)$ { proxy_pass http://n$1.test.local/$2?; }
        location ~ ^/own(\d)/(.*)$ { proxy_pass http://n$1.test.local/api?tenant=$2; }
        location /uri/ { proxy_pass http://$arg_h.test.local$request_uri; }`, `
        - {path: '^/keep(\d)/(.*)$', match: regex, proxy_pass: 'http://n$1.test.local/$2'}
        - {path: '^/args(\d)/(.*)$', match: regex, proxy_pass: 'http://n$1.test.local/$2$is_args$args'}
        - {path: '^/drop(\d)/(.*)$', match: regex, proxy_pass: 'http://n$1.test.local/$2?'}
        - {path: '^/own(\d)/(.*)$', match: regex, proxy_pass: 'http://n$1.test.local/api?tenant=$2'}
        - {path: /uri/, proxy_pass: 'http://$arg_h.test.local$request_uri'}`,
			[]request{
				{"", "/keep1/x?a=1&b=%26", "n1.test.local /x?a=1&b=%26"}, {"", "/keep1/x", "n1.test.local /x"},
				{"", "/args1/x?a=1&b=2", "n1.test.local /x?a=1&b=2"}, {"", "/args1/x", "n1.test.local /x"},
				{"", "/drop1/x?a=1", "n1.test.local /x"},
				{"", "/own1/acme?a=1", "n1.test.local /api?tenant=acme"},
				{"", "/own1/acme%26admin=1%23", "n1.test.local /api?tenant=acme%26admin=1%23"},
				{"", "/uri/a%2Fb//c?h=n7&x=%20", "n7.test.local /uri/a%2Fb//c?h=n7&x=%20"},
			}},
		{"fixed URI in a prefix location", `
        location /api/ { proxy_pass http://$http_x_to/v2/; }
        location = /one { proxy_pass http://$http_x_to/single; }`, `
        - {path: /api/, proxy_pass: 'http://$http_x_to/v2/'}
        - {path: /one, match: exact, proxy_pass: 'http://$http_x_to/single'}`,
			[]request{{"", "/api/x/y?q=1", "to.test.local /v2/x/y?q=1"}, {"", "//api/x", "to.test.local /v2/x"}, {"", "/one", "to.test.local /single"}}},
		{"rewrite", `
        rewrite ^/srv/(\w+)/(.*)$ /plain/$2;
        location /p/ { rewrite ^/p/([^/]+)/(.*)$ /$2 break; proxy_pass http://$1.test.local; }
        location /n/ { rewrite ^/n/(?<sub>[^/]+)/(?<rest>.*)$ /$rest break; proxy_pass http://$sub.test.local; }
        location /l/ { rewrite ^/l/([^/]+)/(.*)$ /plain/$2 last; }
        location /plain/ { proxy_pass http://$1.test.local; }`, `
        - {path: /p/, rewrites: {pattern: '^/p/([^/]+)/(.*)$', replacement: /$2, flag: break}, proxy_pass: 'http://$1.test.local'}
        - {path: /n/, rewrites: {pattern: '^/n/(?<sub>[^/]+)/(?<rest>.*)$', replacement: /$rest, flag: break}, proxy_pass: 'http://$sub.test.local'}
        - {path: /l/, rewrites: {pattern: '^/l/([^/]+)/(.*)$', replacement: /plain/$2, flag: last}}
        - {path: /plain/, proxy_pass: 'http://$1.test.local'}
      rewrites: {pattern: '^/srv/(\w+)/(.*)$', replacement: /plain/$2}`,
			[]request{
				{"", "/p/acme/x/y?z=1", "acme.test.local /x/y?z=1"}, {"", "/n/acme/x", "acme.test.local /x"},
				{"", "/l/acme/x?z=1", "acme.test.local /plain/x?z=1"}, {"", "/srv/acme/x", "acme.test.local /plain/x"},
			}},
	} {
		for syntax, conf := range map[string]string{
			"nginx": "http { access_log off; error_log stderr crit; server { listen 8080;" + c.nginx + "\n} }",
			"yaml":  "error_log: {path: stderr, level: crit}\nhttp:\n  access_log: {off: true}\n  servers:\n    - listen: [8080]\n      locations:" + c.yaml + "\n",
		} {
			conf := conf
			t.Run(c.name+"/"+syntax, func(t *testing.T) {
				_, dns := startEcho(t)
				inst := buildWithDNS(t, conf, dns)
				for _, r := range c.requests {
					dns.take()
					w := ask(inst, r.host, r.target, "X-To", "to.test.local")
					if r.want == "" {
						if w.Code != 404 || dns.take() != "" {
							t.Errorf("%s: got %d %.80q", r.target, w.Code, w.Body)
						}
						continue
					}
					if w.Code != 200 || w.Body.String() != r.want {
						t.Errorf("%s: got %d %q, want %q", r.target, w.Code, w.Body, r.want)
					}
				}
			})
		}
	}
}

func TestServerNameCaptures(t *testing.T) {
	const nginxConf = `http { access_log off; error_log stderr crit;
    server { listen 8080; server_name other.test; return 404; location / { return 200 "other"; } }
    server { listen 8080; server_name ~^([^.]+)\.gw\.example\.com$;
        root "{root}";
        location / { proxy_pass http://$1.internal.example.com; }
        location ~ \.txt$ { try_files $uri /fallback; }
        location ~ ^/v(\d)/ { proxy_pass http://127.0.0.1:900$1; }
    }
    server { listen 8080; server_name ~^(?<Tenant>\S+)-(?<env>\D+)\.multi\.test$;
        location / { proxy_pass http://$Tenant.$env.test.local; proxy_set_header X-T "$Tenant $1 $2 [$ver]"; }
        location ~ ^/(?<ver>v\d+)/ { proxy_pass http://$ver.$Tenant.test.local; proxy_set_header X-T "$1 [$2] $env"; }
    }
}`
	const yamlConf = `error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  servers:
    - {listen: [8080], server_name: [other.test], locations: [{path: /, return: {code: 200, body: other}}]}
    - listen: [8080]
      server_name: ['~^([^.]+)\.gw\.example\.com$']
      root: "{root}"
      locations:
        - {path: /, proxy_pass: 'http://$1.internal.example.com'}
        - {path: '\.txt$', match: regex, try_files: [$uri, /fallback]}
        - {path: '^/v(\d)/', match: regex, proxy_pass: 'http://127.0.0.1:900$1'}
    - listen: [8080]
      server_name: ['~^(?<Tenant>\S+)-(?<env>\D+)\.multi\.test$']
      locations:
        - {path: /, proxy_pass: 'http://$Tenant.$env.test.local', proxy_set_header: {X-T: '$Tenant $1 $2 [$ver]'}}
        - {path: '^/(?<ver>v\d+)/', match: regex, proxy_pass: 'http://$ver.$Tenant.test.local', proxy_set_header: {X-T: '$1 [$2] $env'}}
`
	for syntax, conf := range map[string]string{"nginx": nginxConf, "yaml": yamlConf} {
		t.Run(syntax, func(t *testing.T) {
			_, dns := startEcho(t)
			inst := buildWithDNS(t, expand(conf, "root", t.TempDir()), dns)
			for _, c := range []struct{ host, target, want string }{
				{"acme.gw.example.com", "/a/b?x=1", "acme.internal.example.com /a/b?x=1"},
				{"ACME.gw.example.com:8080", "/", "acme.internal.example.com /"},
				{"acme.gw.example.com", "/v7/x", "127.0.0.1:9007 /v7/x"},
				// the regex location in between has no say in what $1 is in "location /"
				{"acme.gw.example.com", "/none.txt", "acme.internal.example.com /fallback"},
				{"acme-prod.multi.test", "/x", "acme.prod.test.local /x [acme acme prod []]"},
				{"Acme-prod.multi.test", "/v2/x", "v2.acme.test.local /v2/x [v2 [] prod]"},
				{"other.test", "/x", "other"},
			} {
				if w := ask(inst, c.host, c.target); w.Code != 200 || w.Body.String() != c.want {
					t.Errorf("%s%s: got %d %q, want %q", c.host, c.target, w.Code, w.Body, c.want)
				}
			}
			// \D is not \d, although names are compared without regard to case
			if w := ask(inst, "acme-1.multi.test", "/x"); w.Body.String() != "other" {
				t.Errorf("\\D matched a digit: %q", w.Body)
			}
		})
	}
}

// The groups of a location stay when its try_files goes on in a @named one.
func TestNamedLocationKeepsCaptures(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, expand(`http { access_log off; error_log stderr crit;
    server { listen 8080; server_name ~^(.+)\.site\.test$; root "{root}";
        location ~ ^/img/(\w+)/(.*)$ { try_files /cache/$2 @gen; }
        location @gen { proxy_pass http://$1.gen.test.local/$2; }
        location / { return 200 "$1"; } } }`, "root", t.TempDir()), dns)
	if w := ask(inst, "a.site.test", "/img/cats/1.png?w=5"); w.Body.String() != "cats.gen.test.local /1.png?w=5" {
		t.Errorf("got %d %q", w.Code, w.Body)
	}
}

func TestMapCaptures(t *testing.T) {
	const nginxConf = `http { access_log off; error_log stderr crit;
    upstream pool { server {b1}; server {b2}; }
    map $uri $backend {
        default none.test.local;
        ~^/t/(?<name>\w+)/(\d+)$ $name-$2.test.local:81;
        ~^/t/(\w+) $1.test.local;
        /pool pool;
        /direct {b1};
        /var $http_x_to;
    }
    map $a $b { default $a; }
    map $b $a { default $b; }
    server { listen 8080;
        location = /cycle { return 200 "[$a]"; }
        location ~ ^/t/(.) { proxy_pass http://$backend; proxy_set_header X-T $1; }
        location / { proxy_pass http://$backend; } } }`
	const yamlConf = `error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  upstreams: {pool: {servers: [{address: "{b1}"}, {address: "{b2}"}]}}
  maps:
    - source: $uri
      target: $backend
      cases:
        default: none.test.local
        '~^/t/(?<name>\w+)/(\d+)$': $name-$2.test.local:81
        '~^/t/(\w+)': $1.test.local
        /pool: pool
        /direct: "{b1}"
        /var: $http_x_to
    - {source: $a, target: $b, cases: {default: $a}}
    - {source: $b, target: $a, cases: {default: $b}}
  servers:
    - listen: [8080]
      locations:
        - {path: /cycle, match: exact, return: {code: 200, body: "[$a]"}}
        - {path: '^/t/(.)', match: regex, proxy_pass: 'http://$backend', proxy_set_header: {X-T: $1}}
        - {path: /, proxy_pass: 'http://$backend'}
`
	for syntax, conf := range map[string]string{"nginx": nginxConf, "yaml": yamlConf} {
		t.Run(syntax, func(t *testing.T) {
			b1, _ := startEcho(t)
			b2, _ := startEcho(t)
			_, dns := startEcho(t)
			inst := buildWithDNS(t, expand(conf, "b1", b1, "b2", b2), dns)
			for _, c := range []struct{ target, want, dialed string }{
				// the map's own $1 and $2 do not replace those of the location
				{"/t/acme/7", "acme-7.test.local:81 /t/acme/7 [a]", "acme-7.test.local:81"},
				{"/t/acme", "acme.test.local /t/acme [a]", "acme.test.local:80"},
				{"/x", "none.test.local /x", "none.test.local:80"},
				{"/direct", b1 + " /direct", b1},
				{"/var", "to.test.local /var", "to.test.local:80"},
				{"/cycle", "[]", ""},
			} {
				w := ask(inst, "", c.target, "X-To", "to.test.local")
				if dialed := dns.take(); w.Code != 200 || w.Body.String() != c.want || dialed != c.dialed {
					t.Errorf("%s: got %d %q from %q, want %q from %q", c.target, w.Code, w.Body, dialed, c.want, c.dialed)
				}
			}
			dns.take()
			for i := 0; i < 4; i++ {
				if w := ask(inst, "", "/pool"); w.Code != 200 || w.Body.String() != "pool /pool" {
					t.Errorf("upstream: %d %q", w.Code, w.Body)
				}
			}
			// keep-alive may spare the second round of connections
			if dialed := dns.take(); !strings.Contains(dialed, b1) && !strings.Contains(dialed, b2) || strings.Contains(dialed, "pool") {
				t.Errorf("dialed %q", dialed)
			}
		})
	}
}

// A variable that names an upstream gets everything an upstream does.
func TestDynamicUpstreamPool(t *testing.T) {
	var hits [2]atomic.Int32
	var addrs [2]string
	for i := range addrs {
		i := i
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits[i].Add(1)
			if r.Header.Get("Upgrade") != "" {
				conn, rw, _ := w.(http.Hijacker).Hijack()
				defer conn.Close()
				rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nhello")
				rw.Flush()
				return
			}
			echo(w, r)
		}))
		defer ts.Close()
		addrs[i] = ts.Listener.Addr().String()
	}
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead.Close()
	logFile := filepath.Join(t.TempDir(), "access.log")
	inst := buildInstance(t, expand(`http { log_format up "$1 $upstream_addr"; access_log "{log}" up; error_log stderr crit;
    upstream rr { server {a}; server {b}; keepalive 2; }
    upstream failover { server {dead}; server {a}; }
    upstream least { least_conn; server {a}; server {b}; }
    server { listen 8080; location ~ ^/([a-z]+)/ { proxy_pass http://$1; proxy_set_header Host $host; } } }`,
		"log", logFile, "a", addrs[0], "b", addrs[1], "dead", dead.Addr().String()))
	defer inst.Shutdown(context.Background())
	for i := 0; i < 6; i++ {
		if w := ask(inst, "front.test", "/rr/x"); w.Body.String() != "front.test /rr/x" {
			t.Fatalf("got %d %q", w.Code, w.Body)
		}
	}
	if a, b := hits[0].Load(), hits[1].Load(); a != 3 || b != 3 {
		t.Errorf("round robin: %d and %d requests", a, b)
	}
	for i := 0; i < 3; i++ {
		if w := ask(inst, "front.test", "/failover/x"); w.Code != 200 {
			t.Errorf("failover: %d %q", w.Code, w.Body)
		}
	}
	// a backend that is not released would never be picked again
	hits[0].Store(0)
	for i := 0; i < 4; i++ {
		ask(inst, "front.test", "/least/x")
	}
	if a := hits[0].Load(); a != 4 {
		t.Errorf("least_conn: the idle first backend got %d of 4 requests", a)
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !strings.Contains(got, "rr "+addrs[0]+"\n") || !strings.Contains(got, "rr "+addrs[1]+"\n") || !strings.Contains(got, "failover "+addrs[0]+"\n") {
		t.Errorf("$upstream_addr in the log:\n%s", got)
	}

	ts := httptest.NewServer(inst.Addrs[0])
	defer ts.Close()
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "GET /rr/ws HTTP/1.1\r\nHost: a\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	if b, _ := io.ReadAll(conn); !strings.HasPrefix(string(b), "HTTP/1.1 101 ") || !strings.HasSuffix(string(b), "hello") {
		t.Errorf("websocket: %q", b)
	}
}

func TestDynamicProxyTLS(t *testing.T) {
	var sni, uri atomic.Value
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sni.Store(r.TLS.ServerName)
		uri.Store(r.Host + " " + r.RequestURI)
	}))
	backend.Config.ErrorLog = nil
	backend.TLS = &tls.Config{}
	backend.StartTLS()
	defer backend.Close()
	const nginxConf = `http { access_log off; error_log stderr crit;
    server { listen 8080;
        location ~ ^/svc([1-8])(/.*)?$ { proxy_pass https://node$1.test.local:8443$2; }
        location ~ ^/off(\d) { proxy_pass $http_x_proto://node$1.test.local; proxy_ssl_verify off; }
        location ~ ^/on(\d) { proxy_pass https://node$1.test.local; proxy_ssl_verify on; } } }`
	const yamlConf = `error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  servers:
    - listen: [8080]
      locations:
        - {path: '^/svc([1-8])(/.*)?$', match: regex, proxy_pass: 'https://node$1.test.local:8443$2'}
        - {path: '^/off(\d)', match: regex, proxy_pass: '$http_x_proto://node$1.test.local', proxy_ssl_verify: false}
        - {path: '^/on(\d)', match: regex, proxy_pass: 'https://node$1.test.local', proxy_ssl_verify: true}
`
	for syntax, conf := range map[string]string{"nginx": nginxConf, "yaml": yamlConf} {
		t.Run(syntax, func(t *testing.T) {
			dns := &fakeDNS{to: backend.Listener.Addr().String()}
			inst := buildWithDNS(t, conf, dns)
			for _, c := range []struct{ target, sni, uri, dialed string }{
				{"/svc3/a?x=1", "node3.test.local", "node3.test.local:8443 /a?x=1", "node3.test.local:8443"},
				{"/svc4/a", "node4.test.local", "node4.test.local:8443 /a", "node4.test.local:8443"},
				{"/off5", "node5.test.local", "node5.test.local /off5", "node5.test.local:443"},
			} {
				w := ask(inst, "", c.target, "X-Proto", "HTTPS")
				if dialed := dns.take(); w.Code != 200 || sni.Load() != c.sni || uri.Load() != c.uri || dialed != c.dialed {
					t.Errorf("%s: %d, SNI %v, request %v, dialed %s", c.target, w.Code, sni.Load(), uri.Load(), dialed)
				}
			}
			sni.Store("")
			if w := ask(inst, "", "/on6"); w.Code != 502 || sni.Load() != "" {
				t.Errorf("proxy_ssl_verify on accepted a self-signed certificate: %d", w.Code)
			}
		})
	}
}

// A client controls the captures. It must not get crest to connect to any host but
// the one the configuration writes around them.
func TestDynamicProxyRejectsEscapes(t *testing.T) {
	const nginxConf = `http { access_log off; error_log stderr crit;
    server { listen 8080; server_name ~^(.+)\.gw\.test$;
        location ~ ^/svc/([^/]*)(/.*)?$ { proxy_pass http://$1.example.com; }
        location ~ ^/mid/([^/]*)/(.*)$ { proxy_pass http://n$1.example.com/$2; }
        location ~ ^/tail/([^/]*)(.*)$ { proxy_pass http://n.example.com$1; }
        location /proto { proxy_pass $arg_proto://n.example.com; }
        location /whole { proxy_pass http://$arg_to; }
        location /port { proxy_pass http://n.example.com:$arg_port; }
        location /pub { proxy_pass http://n.example.com/pub/$arg_f; }
        location / { proxy_pass http://$1.example.com; } } }`
	const yamlConf = `error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  servers:
    - listen: [8080]
      server_name: ['~^(.+)\.gw\.test$']
      locations:
        - {path: '^/svc/([^/]*)(/.*)?$', match: regex, proxy_pass: 'http://$1.example.com'}
        - {path: '^/mid/([^/]*)/(.*)$', match: regex, proxy_pass: 'http://n$1.example.com/$2'}
        - {path: '^/tail/([^/]*)(.*)$', match: regex, proxy_pass: 'http://n.example.com$1'}
        - {path: /proto, proxy_pass: '$arg_proto://n.example.com'}
        - {path: /whole, proxy_pass: 'http://$arg_to'}
        - {path: /port, proxy_pass: 'http://n.example.com:$arg_port'}
        - {path: /pub, proxy_pass: 'http://n.example.com/pub/$arg_f'}
        - {path: /, proxy_pass: 'http://$1.example.com'}
`
	for syntax, conf := range map[string]string{"nginx": nginxConf, "yaml": yamlConf} {
		t.Run(syntax, func(t *testing.T) {
			_, dns := startEcho(t)
			inst := buildWithDNS(t, conf, dns)
			refused := func(host, target string) {
				t.Helper()
				w := ask(inst, host, target)
				if dialed := dns.take(); dialed != "" {
					t.Errorf("%s: connected to %s", target, dialed)
				}
				// the built-in page shows that the error is crest's own
				if w.Code != 502 || w.Body.String() != RenderErrorPage(502, w.Header().Get("Server")) || w.Header().Get(handler.InternalErrorHeader) != "" {
					t.Errorf("%s: got %d %.60q", target, w.Code, w.Body)
				}
			}
			for _, v := range []string{
				"evil.com%23", "evil.com%3F", "evil.com%3f", "u%40evil.com", "u:p%40evil.com%23", "%40", "evil.com:80%23", "evil.com:80",
				"evil.com%20", "%20", "evil.com%09", "evil.com%00", "evil.com%0D%0AHost:%20x", "evil.com%7F", "evil.com%2523", "evil.com%252F",
				"evil.com%EF%BC%8F", "evil%E3%80%82com%E2%84%80", "evil.com%FF", "%5B::1%5D", "a..b", "a%2C", "a%3B",
			} {
				refused("a.gw.test", "/svc/"+v)
				refused("a.gw.test", "/svc/"+v+"/x")
				refused("a.gw.test", "/mid/"+v+"/x")
			}
			// "%2F" and "%5C" separate path segments before the location is matched, so
			// the host ends there and the rest is only a path
			for _, v := range []string{"evil.com%2F", "evil.com%5C", "evil.com%2Fx%23", "evil.com%5C%5Cx"} {
				w := ask(inst, "a.gw.test", "/svc/"+v)
				if want := "evil.com.example.com /svc/" + v; w.Body.String() != want {
					t.Errorf("/svc/%s: got %d %.80q, want %q", v, w.Code, w.Body, want)
				}
			}
			dns.take()
			for _, v := range []string{".evil.com", "@evil.com", "%40evil.com", ":22", "munity", "%23", "%3Fx", ".evil.com/x"} {
				refused("a.gw.test", "/tail/"+v)
			}
			for _, v := range []string{"", "file", "gopher", "ftp", "https%3A//evil.com/%3F", "http%20", "javascript", "unix"} {
				refused("a.gw.test", "/proto?proto="+v)
			}
			for _, v := range []string{"", "/evil.com", "//evil.com", "evil.com/x", "evil.com%3Fx", "u%40evil.com", "evil.com%5C", "a%0Ab", "a:b", "a:0", "a:99999", "[::1"} {
				refused("a.gw.test", "/whole?to="+v)
			}
			for _, v := range []string{"", "80%40evil.com", "80/x", "0", "65536", "80%23", "-1", "%2B80"} {
				refused("a.gw.test", "/port?port="+v)
			}
			for _, v := range []string{"../admin", "..%2Fadmin", "..%5Cadmin", "x/../../admin", ".."} {
				refused("a.gw.test", "/pub?f="+v)
			}
			for _, host := range []string{"evil.com/.gw.test", "u@evil.com#.gw.test", "a b.gw.test", "evil.com?.gw.test", "a:1.gw.test"} {
				refused(host, "/x")
			}
			for target, want := range map[string]string{
				"/mid/1/a%23b":            "n1.example.com /a%23b",
				"/mid/1/a%3Fb=c?d=e":      "n1.example.com /a%3Fb=c?d=e",
				"/mid/1/a%40b%20c%25%09d": "n1.example.com /a@b%20c%25%09d",
				"/mid/1/%2523":            "n1.example.com /%2523",
			} {
				w := ask(inst, "a.gw.test", target)
				if dialed := dns.take(); w.Code != 200 || w.Body.String() != want || dialed != "" && dialed != "n1.example.com:80" {
					t.Errorf("%s: got %d %.80q from %q, want %q", target, w.Code, w.Body, dialed, want)
				}
			}
		})
	}
}

// A configured error_page answers for a target that was refused.
func TestDynamicProxyErrorPage(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
    server { listen 8080; error_page 502 /err/502;
        location ~ ^/svc/(.*)$ { proxy_pass http://$1.example.com; }
        location ~ ^/err/(\d+)$ { return 200 "page $1"; } } }`, dns)
	if w := ask(inst, "", "/svc/evil.com%23"); w.Code != 502 || w.Body.String() != "page 502" {
		t.Errorf("got %d %q", w.Code, w.Body)
	}
}

// After "rewrite ... break" the URI no longer tells two backends apart; their
// responses must not be mixed up in the cache.
func TestDynamicProxyCacheKey(t *testing.T) {
	_, dns := startEcho(t)
	inst := buildWithDNS(t, expand(`http { access_log off; error_log stderr crit; proxy_cache_path "{dir}" keys_zone=z:1m;
    server { listen 8080; proxy_cache z; proxy_cache_valid any 1m;
        location /p/ { rewrite ^/p/([^/]+)/(.*)$ /$2 break; proxy_pass http://$1.test.local; }
        location /h/ { proxy_pass http://$http_x_to; } } }`, "dir", t.TempDir()), dns)
	for i, status := range []string{"MISS", "HIT"} {
		for _, c := range []struct{ target, to, want string }{
			{"/p/one/x", "", "one.test.local /x"}, {"/p/two/x", "", "two.test.local /x"},
			{"/h/x", "a.test.local", "a.test.local /h/x"}, {"/h/x", "b.test.local", "b.test.local /h/x"},
		} {
			w := ask(inst, "", c.target, "X-To", c.to)
			if w.Body.String() != c.want || w.Header().Get("X-Cache-Status") != status {
				t.Errorf("round %d, %s to %q: %q, %s", i, c.target, c.to, w.Body, w.Header().Get("X-Cache-Status"))
			}
		}
	}
}

func TestDynamicProxyRedirect(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.Header.Get("X-Loc"))
		w.WriteHeader(302)
	}))
	defer backend.Close()
	inst := buildWithDNS(t, `http { access_log off; error_log stderr crit;
    server { listen 8080;
        location /app/ { proxy_pass http://$arg_h.test.local; }
        location /api/ { proxy_pass http://$arg_h.test.local/v2/; }
        location /off/ { proxy_pass http://$arg_h.test.local; proxy_redirect off; }
        location ~ ^/re/ { proxy_pass http://$arg_h.test.local; } } }`, &fakeDNS{to: backend.Listener.Addr().String()})
	for _, c := range []struct{ target, loc, want string }{
		{"/app/x?h=a", "http://a.test.local/app/login", "/app/login"},
		{"/app/x?h=a", "http://b.test.local/app/login", "http://b.test.local/app/login"},
		{"/app/x?h=a", "http://a.test.local.evil.com/", "http://a.test.local.evil.com/"},
		{"/api/x?h=a", "http://a.test.local/v2/login", "/api/login"},
		{"/off/x?h=a", "http://a.test.local/x", "http://a.test.local/x"},
		{"/re/x?h=a", "http://a.test.local/x", "http://a.test.local/x"},
	} {
		if got := ask(inst, "", c.target, "X-Loc", c.loc).Header().Get("Location"); got != c.want {
			t.Errorf("%s, Location %s: got %q, want %q", c.target, c.loc, got, c.want)
		}
	}
}

// Captures work wherever variables do, not only in proxy_pass.
func TestCapturesInOtherDirectives(t *testing.T) {
	php := phpServer(t)
	root := phpSite(t, "app/index.php")
	ts := serveConf(t, expand(`http { access_log off; error_log stderr crit;
    server { listen 8080; root "{root}";
        location ~ ^/go/(?<to>\w+)/(.*)$ { return 302 https://$to.example.com/$2; }
        location ~ ^/hdr/(\w+) { add_header X-Got $1_x; return 200 "$1_api $1foo ${1}2"; }
        location ~ ^/(?<app>\w+)/run/(.*)$ { fastcgi_pass {php}; fastcgi_param APP "$app $2"; }
        location ~ ^(?<script>.+\.php)(?<info>/.*)$ { fastcgi_split_path_info ^(?<s>.+\.php)(?<i>/.*)$; fastcgi_pass {php}; } } }`, "root", root, "php", php.Addr))
	if got := wantBody(t, ts, "GET", "/go/acme/x", 302, "").Header.Get("Location"); got != "https://acme.example.com/x" {
		t.Errorf("return: %s", got)
	}
	if got := wantBody(t, ts, "GET", "/hdr/a", 200, "a_api afoo a2").Header.Get("X-Got"); got != "a_x" {
		t.Errorf("add_header: %s", got)
	}
	wantBody(t, ts, "GET", "/crm/run/job", 200, "")
	if got := php.Last(t).Params["APP"]; got != "crm job" {
		t.Errorf("fastcgi_param: %q", got)
	}
	wantBody(t, ts, "GET", "/app/index.php/users/7", 200, "")
	if p := php.Last(t).Params; p["SCRIPT_NAME"] != "/app/index.php" || p["PATH_INFO"] != "/users/7" {
		t.Errorf("fastcgi_split_path_info: %q %q", p["SCRIPT_NAME"], p["PATH_INFO"])
	}
}
