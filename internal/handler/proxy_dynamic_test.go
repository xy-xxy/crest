package handler

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"crest/internal/upstream"
	"crest/internal/vars"
)

// request returns a request whose captures are groups ($1, $2, ...).
func request(t *testing.T, target string, groups ...string) *http.Request {
	t.Helper()
	r := vars.WithExtras(httptest.NewRequest("GET", target, nil), nil)
	expr := "^" + strings.Repeat("(.*)", len(groups)) + "$"
	re, err := vars.CompileRegexp(expr, false)
	if err != nil {
		t.Fatal(err)
	}
	vars.SetCaptures(r, re, append([]string{""}, groups...))
	return r
}

func resolveURL(t *testing.T, raw, prefix string, r *http.Request) (*proxyTarget, error) {
	t.Helper()
	d, err := newDynamicURL(raw, &ProxyOptions{Prefix: prefix}, map[string]bool{"pool": true})
	if err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return d.resolve(r)
}

func TestDynamicURLTarget(t *testing.T) {
	for _, c := range []struct {
		raw, prefix, target string
		groups              []string
		want                string
	}{
		// no URI: path, encoding and arguments of the client
		{"https://$1.example.com", "", "/s/a%2Fb?x=1", []string{"a"}, "https://a.example.com/s/a%2Fb?x=1"},
		{"http://127.0.0.1:$1", "", "/s?", []string{"81"}, "http://127.0.0.1:81/s?"},
		{"HTTP://10.0.0.1$1:80", "", "/", []string{"7"}, "http://10.0.0.17:80/"},
		{"http://10.0.0.1$1", "", "/", []string{"7"}, "http://10.0.0.17/"},
		{"http://10.0.0.$1", "", "/", []string{"7"}, "http://10.0.0.7/"},
		{"http://node$1", "", "/", []string{"7"}, "http://node7/"},
		{"http://node.a$1", "", "/", []string{"7"}, "http://node.a7/"},
		{"http://[::1]:$1", "", "/", []string{"81"}, "http://[::1]:81/"},
		// the first variable behind a port may complete it, a URI may follow
		{"http://127.0.0.1:900$1", "", "/s", []string{"1"}, "http://127.0.0.1:9001/s"},
		{"http://127.0.0.1:900$1$2", "", "/s", []string{"1", ""}, "http://127.0.0.1:9001/s"},
		{"http://127.0.0.1:900$1$2", "", "/s", []string{"1", "/2"}, "http://127.0.0.1:9001/2"},
		{"http://127.0.0.1:900$1$is_args$args", "/", "/s?x=1", []string{"1"}, "http://127.0.0.1:9001/?x=1"},
		{"http://[::1]:900$1$2", "", "/s", []string{"1", "/2"}, "http://[::1]:9001/2"},
		{"http://node$1.example.com:$2$3", "", "/s", []string{"3", "81", "/x"}, "http://node3.example.com:81/x"},
		{"http://node$1.example.com:80$2", "", "/s", []string{"3", "/80"}, "http://node3.example.com:80/80"},
		{"http://node$1.example.com:80$2", "", "/s", []string{"3", ""}, "http://node3.example.com:80/s"},
		{"http://$1", "", "/", []string{"[fe80::1]:81"}, "http://[fe80::1]:81/"},
		{"http://$1", "", "/", []string{"例子.测试"}, "http://例子.测试/"},

		// a URI that begins in a variable
		{"https://node$1.example.com$2", "", "/s7/a/b?x=1", []string{"7", "/a/b"}, "https://node7.example.com/a/b?x=1"},
		{"https://node$1.example.com$2", "", "/s7?x=1", []string{"7", ""}, "https://node7.example.com/s7?x=1"},
		{"https://$1.example.com:8443$2", "", "/s", []string{"a", "/a?b#c"}, "https://a.example.com:8443/a%3Fb%23c"},
		{"http://$1$2", "", "/s", []string{"a:81", "/x"}, "http://a:81/x"},
		{"http://$1$2/tail", "", "/s", []string{"a", "/x"}, "http://a/x/tail"},
		{"http://a$request_uri", "/", "/s/a%2Fb//c?x=%20&y", nil, "http://a/s/a%2Fb//c?x=%20&y"},
		{"http://a$request_uri", "/", "/s", nil, "http://a/s"},
		{"http://a$uri$is_args$args", "/", "/s/a%20b?x=1", nil, "http://a/s/a%20b?x=1"},
		{"http://a$is_args$args", "/", "/s?x=1", nil, "http://a/?x=1"},

		// a URI with variables replaces the client's
		{"https://$1.example.com/$2", "", "/s/a/b?x=1", []string{"a", "b"}, "https://a.example.com/b?x=1"},
		{"https://$1.example.com/$2", "", "/s", []string{"a", ""}, "https://a.example.com/"},
		{"https://$1.example.com/api/$2", "/s/", "/s", []string{"a", "b"}, "https://a.example.com/api/b"},
		{"https://a/$1", "", "/s", []string{"x#y?z%2F \"\\é"}, "https://a/x%23y%3Fz%252F%20%22%5C%C3%A9"},
		{"https://a/$1?q=$2", "", "/s", []string{"x HTTP/1.1\r\nHost: y", "z HTTP/1.1\r\nHost: y"}, "https://a/x%20HTTP/1.1%0D%0AHost:%20y?q=z%20HTTP/1.1%0D%0AHost:%20y"},
		{"https://a/a%2Fb%20c/$1", "", "/s", []string{"x y"}, "https://a/a%2Fb%20c/x%20y"},
		{"https://a/$1", "", "/s", []string{"../../x/./y/.."}, "https://a/x/"},
		{"https://a/pub/$1", "", "/s", []string{"b/../c"}, "https://a/pub/c"},
		{"https://$1.example.com/fixed", "", "/s/x?q", []string{"a"}, "https://a.example.com/fixed?q"},

		// arguments
		{"http://a/$2$is_args$args", "", "/s?x=1&y=%26", []string{"", "b"}, "http://a/b?x=1&y=%26"},
		{"http://a/$2$is_args$args", "", "/s", []string{"", "b"}, "http://a/b"},
		{"http://a/$2?", "", "/s?x=1", []string{"", "b"}, "http://a/b"},
		{"http://a/$2?", "", "/s?", []string{"", "b"}, "http://a/b"},
		{"http://a/$2?$query_string", "", "/s?x=1", []string{"", "b"}, "http://a/b?x=1"},
		{"http://a/p?tenant=$1", "", "/s?x=1", []string{"t"}, "http://a/p?tenant=t"},
		{"http://a/p?t=$1&$args", "", "/s?x=1", []string{"a&b=c#d +%26;"}, "http://a/p?t=a%26b=c%23d%20%2B%2526%3B&x=1"},
		{"http://a/p?t=$uri&u=$arg_u", "", "/a%20b?u=1%262", nil, "http://a/p?t=/a%20b&u=1%262"},
		{"http://a?t=$1", "", "/s", []string{"x"}, "http://a/?t=x"},
		{"http://a/x$args", "", "/s?1", nil, "http://a/x1"},
		{"http://a/r$request_uri&z=1", "", "/s?x=1", nil, "http://a/r/s?x=1&z=1"},

		// a URI without variables replaces the location prefix, as it always did
		{"http://$1/v2/", "/api/", "/api/x%20y?q=1", []string{"a"}, "http://a/v2/x%20y?q=1"},
		{"http://$1/v2", "/api", "/api", []string{"a"}, "http://a/v2"},
		{"http://$1/v2/?k=1", "/api/", "/api/x?q=1", []string{"a"}, "http://a/v2/x?k=1"},
		{"http://$1/", "/api/", "/api/x", []string{"pool"}, "pool:http://pool/x"},
		{"http://$1", "", "/x", []string{"pool:80"}, "http://pool:80/x"},
	} {
		got, err := resolveURL(t, c.raw, c.prefix, request(t, c.target, c.groups...))
		if err != nil {
			t.Errorf("%s with %q: %v", c.raw, c.groups, err)
			continue
		}
		u := *request(t, c.target).URL
		u.Scheme, u.Host, u.Path, u.RawPath = got.scheme, "HOST", got.path, got.rawPath
		u.RawQuery, u.ForceQuery = got.query, got.forceQuery
		s := strings.Replace(u.String(), "HOST", got.host, 1)
		if got.pool != "" {
			s = got.pool + ":" + s
		}
		if s != c.want {
			t.Errorf("%s for %s with %q:\n got %s\nwant %s", c.raw, c.target, c.groups, s, c.want)
		}
	}
}

// Whatever a client puts into a variable, it must not get out of the host that is
// written around it.
func TestDynamicURLRejects(t *testing.T) {
	for _, v := range []string{
		"evil.com/", "evil.com#", "evil.com?", "evil.com\\", "u@evil.com", "a:b@evil.com/", "evil.com:80/", "evil.com:80#",
		"evil.com:80", "evil.com:", " ", "a b", "a\tb", "a\r\nHost: x", "a\x00", "a\x7f", "a%2f", "%23", "a..b", ".", "[::1]", "[", "]",
		"evil.com／", "evil。com", "a℀", "\xff", "a,b", "a;b", "a'b", "a\"b", "a<b", "a*", "a$b", "a|b", "a^b", "a{b", "a`b", "a+b", "a=b", "a&b",
	} {
		if to, err := resolveURL(t, "https://node$1.example.com", "", request(t, "/", v)); err == nil {
			t.Errorf("%q was accepted: %+v", v, to)
		}
	}
	for _, c := range []struct {
		raw    string
		groups []string
	}{
		{"https://$1.example.com", []string{""}}, {"https://$1", []string{""}}, {"https://$1", []string{"/evil.com"}},
		{"https://$1", []string{"evil.com/x"}}, {"https://$1$2", []string{"", "/x"}}, {"https://$1$2", []string{"", ""}},
		// $2 is meant to be the path; "/svc1.evil.com" may make it anything
		{"https://$1.example.com$2", []string{"a", ".evil.com"}}, {"https://$1.example.com$2", []string{"a", ".evil.com/x"}},
		{"https://$1.example.com$2", []string{"a", "@evil.com"}}, {"https://$1.example.com$2", []string{"a", ":22"}},
		{"https://$1.example.com$2", []string{"a", "munity"}}, {"https://$1.example.co$2", []string{"a", "m"}},
		{"https://$1.example.com$2", []string{"a", "?x"}}, {"https://$1.example.com$2", []string{"a", "#x"}},
		{"https://$1.example.com$2$3", []string{"a", "", ".evil.com"}}, {"http://backend$1", []string{".evil.com"}},
		{"http://127.0.0.1$1", []string{".evil.com"}}, {"http://127.0.0.1$1", []string{":22"}}, {"http://[::1]$1", []string{":22"}},
		{"http://a:80$1", []string{"@evil.com"}}, {"http://a:80$1", []string{".evil.com"}},
		// a name with a top-level domain is complete, whatever follows
		{"https://node$1.example.com$2", []string{"3", "-evil"}}, {"https://node$1.example.com$2", []string{"3", "_evil"}},
		{"https://node$1.example.com$2", []string{"3", "1"}}, {"https://node$1.example.com$2", []string{"3", "-evil/x"}},
		{"https://node$1.example.com$2$3", []string{"3", "", "-evil"}}, {"http://$1.internal.local$2", []string{"a", "-evil"}},
		{"https://a.xn--p1ai$1", []string{"x"}}, {"https://a.xn--p1ai$1", []string{"-evil"}},
		{"https://a.இந்தியா$1", []string{".evil.com"}}, {"https://a.भारत$1", []string{"1"}},
		// a port that is complete
		{"http://node$1.example.com:80$2", []string{"3", "80"}}, {"http://node$1.example.com:80$2", []string{"3", "8/x"}},
		{"http://node$1.example.com:80$2$3", []string{"3", "", "80"}}, {"http://$1:80$2", []string{"[::1]", "80"}},
		{"http://127.0.0.1:900$1$2", []string{"1", "2"}}, {"http://127.0.0.1:500$1$2", []string{"1", "2"}}, // 50012 is a port
		{"http://127.0.0.1:900$1$2", []string{"", "2"}}, {"http://127.0.0.1:50$1$2$3", []string{"1", "", "2"}},
		{"http://127.0.0.1:8${1}0$2", []string{"1", "5"}}, {"http://127.0.0.1:$1$2", []string{"80", "80"}}, {"http://[::1]:50$1$2", []string{"1", "2"}},
		// ports
		{"http://a:$1", []string{""}}, {"http://a:$1", []string{"0"}}, {"http://a:$1", []string{"65536"}}, {"http://a:$1", []string{"-1"}},
		{"http://a:$1", []string{"+80"}}, {"http://a:$1", []string{"8_0"}}, {"http://a:$1", []string{"http"}}, {"http://a:$1", []string{"80:80"}},
		{"http://$1", []string{"a:b:80"}}, {"http://$1", []string{"[::1"}}, {"http://$1", []string{"[1.2.3.4]"}}, {"http://$1", []string{"[::1]x"}},
		{"http://$1", []string{"[fe80::1%25en0]"}}, {"http://$1", []string{"::1"}},
		// schemes
		{"$1://a", []string{"file"}}, {"$1://a", []string{"gopher"}}, {"$1://a", []string{""}}, {"$1://a", []string{"ftp"}},
		{"$1://a", []string{"http://evil.com/?"}}, {"$1://a", []string{"http "}}, {"$1s://a", []string{""}},
		// a ".." that leaves the directory written in the URL
		{"http://a/pub/$1", []string{"../admin"}}, {"http://a/pub/$1", []string{`..\admin`}}, {"http://a/pub/$1", []string{".."}},
		{"http://a/pub/x$1", []string{"/../../admin"}},
	} {
		if to, err := resolveURL(t, c.raw, "", request(t, "/", c.groups...)); err == nil {
			t.Errorf("%s with %q was accepted: %+v", c.raw, c.groups, to)
		}
	}
	for raw, r := range map[string]*http.Request{
		"$scheme://a": request(t, "/"), "$1://a": request(t, "/", "HTTPS"),
	} {
		if _, err := resolveURL(t, raw, "", r); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if _, err := newDynamicURL("http://$1/%zz", &ProxyOptions{}, nil); err == nil {
		t.Error("invalid escape accepted")
	}
}

func TestDynamicRedirectRule(t *testing.T) {
	for _, c := range []struct{ raw, prefix, from, to string }{
		{"http://$1", "/app/", "http://b/", "/"},
		{"http://$1/v2/", "/app/", "http://b/v2/", "/app/"},
		{"http://$1/$2", "/app/", "", ""},
		{"http://$1", "", "", ""}, {"http://$1/v2/", "", "", ""}, {"http://$1", "@named", "", ""},
	} {
		got, err := resolveURL(t, c.raw, c.prefix, request(t, "/app/x", "b", "y"))
		if err != nil || got.redirect != (RedirectRewrite{From: c.from, To: c.to}) {
			t.Errorf("%s in %q: %+v, %v", c.raw, c.prefix, got, err)
		}
	}
}

// Backends that do not answer hold their own dial slots only.
func TestLimitDialsPerAddr(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 8)
	dial := limitDialsPerAddr(func(ctx context.Context, _, addr string) (net.Conn, error) {
		started <- addr
		if addr == "dead" {
			<-release
		}
		return nil, errors.New("done")
	}, 2, 5*time.Second)
	done := make(chan struct{}, 8)
	call := func(addr string) {
		dial(context.Background(), "tcp", addr)
		done <- struct{}{}
	}
	for i := 0; i < 3; i++ {
		go call("dead")
	}
	for i := 0; i < 2; i++ {
		<-started
	}
	select {
	case a := <-started:
		t.Fatalf("a third dial to %s did not wait for a slot", a)
	case <-time.After(30 * time.Millisecond):
	}
	go call("alive")
	select {
	case a := <-started:
		if a != "alive" {
			t.Fatalf("dialed %s", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("another backend had to wait for the dead one")
	}
	close(release)
	for i := 0; i < 4; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a dial is stuck")
		}
	}
}

// A header value http.Transport refuses is the client's doing. Counted as a failure
// of the backends, one request could take all of them out of rotation.
func TestInvalidHeaderDoesNotMarkBackendsDown(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.Header.Get("X-Tenant")))
	}))
	defer backend.Close()
	for _, raw := range []string{"http://pool", "http://$2"} {
		pool := upstream.NewRoundRobin([]*upstream.Backend{{Addr: backend.Listener.Addr().String()}})
		h, err := NewProxy(raw, ProxyOptions{Headers: []HeaderPair{{Name: "X-Tenant", Value: vars.Parse("$1")}}},
			map[string]upstream.Pool{"pool": pool}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			tenant string
			code   int
		}{{"a\nX-Admin: 1", 502}, {"a\x00", 502}, {"ok\t1", 200}} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, request(t, "/", c.tenant, "pool"))
			if w.Code != c.code || c.code == 200 && w.Body.String() != c.tenant {
				t.Errorf("%s with %q: %d %q", raw, c.tenant, w.Code, w.Body)
			}
		}
		CloseIdleConnections(h)
	}
}

// countingPool counts the failures of the backends.
type countingPool struct {
	upstream.Pool
	down atomic.Int32
}

func (p *countingPool) MarkDown(b *upstream.Backend) {
	p.down.Add(1)
	p.Pool.MarkDown(b)
}

// The same goes for the Host header. "é.xn--0" cannot be converted to ASCII, and for
// the others http.Transport would send an empty Host.
func TestInvalidHostDoesNotMarkBackendsDown(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, r.Host)
	}))
	defer backend.Close()
	for _, raw := range []string{"http://pool", "http://$2"} {
		pool := &countingPool{Pool: upstream.NewRoundRobin([]*upstream.Backend{{Addr: backend.Listener.Addr().String()}})}
		h, err := NewProxy(raw, ProxyOptions{Headers: []HeaderPair{{Name: "Host", Value: vars.Parse("$1")}}},
			map[string]upstream.Pool{"pool": pool}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ host, want string }{ // want "" = 502
			{"a\r\nX-Admin: 1", ""}, {"a\nb", ""}, {"a\x00", ""}, {"a\x7f", ""}, {"a b", ""}, {"a\tb", ""}, {" ", ""},
			{"a/b", ""}, {"a\"b", ""}, {"u@a", ""}, {"é.xn--0", ""}, {"é b", ""}, {"é.xn--0:80", ""},
			{"a.test", "a.test"}, {"a.test:8080", "a.test:8080"}, {"[::1]:80", "[::1]:80"}, {"a_b-c.test", "a_b-c.test"},
			{"例子.测试", "xn--fsqu00a.xn--0zwm56d"}, {"", "pool"},
		} {
			before, w := hits.Load(), httptest.NewRecorder()
			h.ServeHTTP(w, request(t, "/", c.host, "pool"))
			n := hits.Load() - before
			if c.want == "" && (w.Code != 502 || n != 0) || c.want != "" && (w.Code != 200 || w.Body.String() != c.want) {
				t.Errorf("%s with Host %q: %d %q after %d requests, want %q", raw, c.host, w.Code, w.Body, n, c.want)
			}
			if n := pool.down.Swap(0); n != 0 {
				t.Errorf("%s with Host %q: %d backends marked down", raw, c.host, n)
			}
		}
		CloseIdleConnections(h)
	}
}

// The certificate of httptest is for example.com and 127.0.0.1. A member's address
// must not stand in for the name of its upstream, and an idle connection that has been
// checked for one upstream is of no use to another with the same member.
func TestUpstreamTLSIdentity(t *testing.T) {
	var hits atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, r.TLS.ServerName)
	}))
	backend.Config.ErrorLog = log.New(io.Discard, "", 0) // failed handshakes
	backend.StartTLS()
	defer backend.Close()
	addr := backend.Listener.Addr().String()
	roots := x509.NewCertPool()
	roots.AddCert(backend.Certificate())
	trust := func(rt http.RoundTripper) {
		rt.(*http.Transport).TLSClientConfig.RootCAs = roots
	}
	build := func(raw string, verify bool) http.Handler {
		pools := map[string]upstream.Pool{} // of its own: a failure marks the member down
		for _, name := range []string{"example.com", "other.test"} {
			pools[name] = upstream.NewRoundRobin([]*upstream.Backend{{Addr: addr}})
		}
		h, err := NewProxy(raw, ProxyOptions{SSLVerify: verify}, pools, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { CloseIdleConnections(h) })
		switch p := h.(type) {
		case *dynamicProxy:
			dt := p.rp.Transport.(*dynamicTransport)
			trust(dt.direct)
			for _, rt := range dt.pools {
				trust(rt.(*retryTransport).base)
			}
		case *httputil.ReverseProxy:
			trust(p.Transport.(*retryTransport).base)
		}
		return h
	}
	get := func(h http.Handler, name string, code int, body string) {
		t.Helper()
		before, w := hits.Load(), httptest.NewRecorder()
		h.ServeHTTP(w, request(t, "/", name))
		n := int(hits.Load() - before)
		if w.Code != code || code == 200 && w.Body.String() != body || (n == 1) != (code == 200) {
			t.Errorf("%s: got %d %q after %d requests, want %d %q", name, w.Code, w.Body, n, code, body)
		}
	}
	dynamic := build("https://$1", true)
	get(dynamic, "example.com", 200, "example.com")
	get(dynamic, addr, 200, "") // the address itself; not sent as SNI
	get(dynamic, "other.test", 502, "")
	get(dynamic, "example.com", 200, "example.com")
	get(build("https://$1", false), "other.test", 200, "other.test")
	get(build("https://example.com", true), "", 200, "example.com")
	get(build("https://other.test", true), "", 502, "")
	get(build("https://other.test", false), "", 200, "other.test")
}

func TestCloseIdleConnectionsOfDynamicProxy(t *testing.T) {
	closed := make(chan struct{}, 4)
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	backend.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed <- struct{}{}
		}
	}
	backend.Start()
	defer backend.Close()
	addr := backend.Listener.Addr().String()
	pools := map[string]upstream.Pool{}
	for _, name := range []string{"pool", "small"} {
		pools[name] = upstream.NewRoundRobin([]*upstream.Backend{{Addr: addr}})
	}
	h, err := NewProxy("http://$1", ProxyOptions{PoolKeepalive: map[string]int{"small": 1}}, pools, nil)
	if err != nil {
		t.Fatal(err)
	}
	// each upstream has connections of its own, and so have addresses
	for _, to := range []string{addr, "pool", "small"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request(t, "/", to))
		if w.Code != 200 {
			t.Fatalf("%s: %d", to, w.Code)
		}
	}
	CloseIdleConnections(h)
	for i := 0; i < 3; i++ {
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatalf("%d of 3 idle connections closed", i)
		}
	}
}
