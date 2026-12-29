package vars

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestConnectionVariables(t *testing.T) {
	r := httptest.NewRequest("POST", "/a", strings.NewReader("12345"))
	r.Header.Set("Content-Type", "text/x")
	r.SetBasicAuth("bob", "pw")
	r.RemoteAddr = "10.1.2.3:5555"
	r = WithExtras(r, nil)
	want := func(name, value string) {
		t.Helper()
		if got := Value(r, name); got != value {
			t.Errorf("$%s = %q, want %q", name, got, value)
		}
	}
	want("server_name", "")
	SetServerName(r, "example.com")
	want("server_name", "example.com")
	want("content_type", "text/x")
	want("content_length", "5")
	want("remote_user", "bob")
	want("remote_port", "5555")
	want("https", "")
	want("server_addr", "")
	want("server_port", "")

	r.RemoteAddr = "10.1.2.3:0" // real_ip replaced the address; the port is unknown
	want("remote_port", "")
	r.TLS = &tls.ConnectionState{}
	want("https", "on")
	r.ContentLength = -1
	want("content_length", "")
	r.ContentLength = 0
	want("content_length", "")
	r.Header.Set("Content-Length", "0")
	want("content_length", "0")

	for addr, parts := range map[string][2]string{
		"192.0.2.7:443": {"192.0.2.7", "443"}, "[2001:db8::1]:80": {"2001:db8::1", "80"}, "[fe80::1%en0]:80": {"fe80::1", "80"},
	} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(tcp)))
		want("server_addr", parts[0])
		want("server_port", parts[1])
	}
}

func TestLocationVariables(t *testing.T) {
	loc := &Location{
		DocumentRoot: "/srv", Index: "index.php", SplitPath: regexp.MustCompile(`^(.+?\.php)(/.*)$`),
		FilePath:  func(uri string) string { return "/srv" + uri },
		Normalize: func(p string) string { return withSlash(path.Clean(p), p) },
	}
	for uri, want := range map[string][2]string{
		"/a.php":            {"/a.php", ""},
		"/a.php/x/y":        {"/a.php", "/x/y"},
		"/dir/":             {"/dir/index.php", ""},
		"/a.php/":           {"/a.php", "/"},
		"/../../a.php/x":    {"/a.php", "/x"},
		"/a.php/../../etc/": {"/etc/index.php", ""},
	} {
		r := WithLocation(httptest.NewRequest("GET", "/", nil), loc)
		r.URL.Path = uri
		if s, i := Value(r, "fastcgi_script_name"), Value(r, "fastcgi_path_info"); s != want[0] || i != want[1] {
			t.Errorf("%s: script %q, path info %q, want %q", uri, s, i, want)
		}
	}

	r := WithLocation(httptest.NewRequest("GET", "/a.php/x", nil), loc)
	if d, f := Value(r, "document_root"), Value(r, "request_filename"); d != "/srv" || f != "/srv/a.php/x" {
		t.Errorf("document_root %q, request_filename %q", d, f)
	}
	// try_files $fastcgi_script_name: the path info survives, but only there
	KeepPathInfo(r, "/a.php")
	r.URL.Path = "/a.php"
	if got := Value(r, "fastcgi_path_info"); got != "/x" {
		t.Errorf("path info after try_files: %q", got)
	}
	r.URL.Path = "/b.php"
	if got := Value(r, "fastcgi_path_info"); got != "" {
		t.Errorf("path info of another script: %q", got)
	}
	r.URL.Path = "/a.php"
	SetLocation(r, &Location{})
	if got := Value(r, "fastcgi_path_info"); got != "" {
		t.Errorf("path info kept across locations: %q", got)
	}

	// outside any location
	r = httptest.NewRequest("GET", "/a.php", nil)
	for name, want := range map[string]string{"document_root": "", "realpath_root": "", "request_filename": "", "fastcgi_path_info": "", "fastcgi_script_name": "/a.php"} {
		if got := Value(r, name); got != want {
			t.Errorf("$%s without a location = %q, want %q", name, got, want)
		}
		if got := Value(WithExtras(r, nil), name); got != want {
			t.Errorf("$%s before location matching = %q, want %q", name, got, want)
		}
	}
}

func withSlash(cleaned, original string) string {
	if strings.HasSuffix(original, "/") && !strings.HasSuffix(cleaned, "/") {
		return cleaned + "/"
	}
	return cleaned
}

func TestRealpathRoot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := WithLocation(httptest.NewRequest("GET", "/", nil), &Location{DocumentRoot: dir})
	if got := Value(r, "realpath_root"); got != dir {
		t.Errorf("got %q, want %q", got, dir)
	}
	r = WithLocation(httptest.NewRequest("GET", "/", nil), &Location{DocumentRoot: filepath.Join(dir, "missing")})
	if got := Value(r, "realpath_root"); got != filepath.Join(dir, "missing") {
		t.Errorf("a root that does not exist: %q", got)
	}
}

func TestPerRequestCounters(t *testing.T) {
	r := WithExtras(httptest.NewRequest("GET", "/", nil), nil)
	if a, b := CountRedirect(r), CountRedirect(r); a != 1 || b != 2 {
		t.Errorf("counted %d, %d", a, b)
	}
	LimitsOf(r).Req["a"] = true
	if !LimitsOf(r).Req["a"] || LimitsOf(r).Conn["a"] {
		t.Error("limit state lost")
	}
	if LimitsOf(r).Req["b"] {
		t.Error("being counted in one zone must not exempt from another")
	}
	if LimitsOf(httptest.NewRequest("GET", "/", nil)) == nil {
		t.Error("nil state for a bare request")
	}
}
