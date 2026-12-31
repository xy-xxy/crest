package vars

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

func TestTemplateCaptureNames(t *testing.T) {
	resolve := func(name string) string { return "<" + name + ">" }
	for in, want := range map[string]string{
		"$1.example.com": "<1>.example.com",
		"$1_api":         "<1>_api",
		"$1foo":          "<1>foo",
		"$12":            "<1>2",
		"$1$2/$9":        "<1><2>/<9>",
		"${1}foo":        "<1>foo",
		"${1}2":          "<1>2",
		"$01":            "<01>", // a group number has one digit and no zero
		"$name1_x-y":     "<name1_x>-y",
		"${name}1":       "<name>1",
		"$":              "$",
		"a$-$":           "a$-$",
		"${1":            "${1",
	} {
		if got := Parse(in).Expand(resolve); got != want {
			t.Errorf("%q expands to %q, want %q", in, got, want)
		}
	}
}

func TestSplitURL(t *testing.T) {
	for _, c := range []struct{ raw, scheme, authority, uri string }{
		{"https://$1.example.com", "https", "$1.example.com", ""},
		{"https://$1.example.com/$2?x=$3", "https", "$1.example.com", "/$2?x=$3"},
		{"$scheme://a:80?x=/", "$scheme", "a:80", "?x=/"},
		{"http://$1/to?u=http://x/", "http", "$1", "/to?u=http://x/"},
		{"http://a$2", "http", "a$2", ""},
	} {
		scheme, authority, uri, ok := SplitURL(c.raw)
		if !ok || scheme != c.scheme || authority != c.authority || uri != c.uri {
			t.Errorf("%s: %q %q %q %v", c.raw, scheme, authority, uri, ok)
		}
	}
	if _, _, _, ok := SplitURL("$1.example.com/"); ok {
		t.Error("a URL without :// was split")
	}
}

func TestTranslateNamedGroups(t *testing.T) {
	for in, want := range map[string]string{
		`^(?<sub>[^.]+)\.example\.com$`:  `^(?P<sub>[^.]+)\.example\.com$`,
		`(?<a>x)(?<b_2>y)(?'c'z)(?P<d>)`: `(?P<a>x)(?P<b_2>y)(?P<c>z)(?P<d>)`,
		`((?<in>x)|y)`:                   `((?P<in>x)|y)`,
		`(?:a)(?i)(b)`:                   `(?:a)(?i)(b)`,
		// lookbehinds and invalid names are left for the compiler to reject
		`(?<=a)b(?<!c)`:  `(?<=a)b(?<!c)`,
		`(?<1a>x)(?<>y)`: `(?<1a>x)(?<>y)`,
		`(?<a-b>x)(?<a`:  `(?<a-b>x)(?<a`,
		// not groups at all
		`\(?<a>`:                 `\(?<a>`,
		`\\(?<a>x)`:              `\\(?P<a>x)`,
		`[(?<a>](?<b>x)`:         `[(?<a>](?P<b>x)`,
		`[](?<a>](?<b>x)`:        `[](?<a>](?P<b>x)`,
		`[^](?<a>](?<b>x)`:       `[^](?<a>](?P<b>x)`,
		`[\](?<a>](?<b>x)`:       `[\](?<a>](?P<b>x)`,
		`[[:alpha:](?<a>](?<b>)`: `[[:alpha:](?<a>](?P<b>)`,
		`\Q(?<a>[\E(?<b>x)`:      `\Q(?<a>[\E(?P<b>x)`,
		`(?<a>x)\`:               `(?P<a>x)\`,
		`(?<a>x)[a`:              `(?P<a>x)[a`,
	} {
		if got := translateNamedGroups(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
	re, err := CompileRegexp(`^(?<Sub>\S+)\.x$`, true)
	if err != nil || re.SubexpNames()[1] != "Sub" || !re.MatchString("a.X") {
		t.Errorf("compiled to %v, %v", re, err)
	}
	if _, err := CompileRegexp(`(?<=a)b`, false); err == nil {
		t.Error("a lookbehind compiled")
	}
}

func matchOf(t *testing.T, expr, s string) (*regexp.Regexp, []string) {
	t.Helper()
	re, err := CompileRegexp(expr, false)
	if err != nil {
		t.Fatal(err)
	}
	groups := FindGroups(re, s)
	if groups == nil {
		t.Fatalf("%s does not match %s", expr, s)
	}
	return re, groups
}

func TestCaptureScopes(t *testing.T) {
	r := WithExtras(httptest.NewRequest("GET", "http://acme.test/a", nil), nil)
	check := func(step, want string) {
		t.Helper()
		if got := Parse("$1|$2|$tenant|$ver|$uri").Expand(Request(r)); got != want+"|/a" {
			t.Errorf("%s: %s, want %s", step, got, want)
		}
	}
	check("before any match", "|||")
	re, m := matchOf(t, `^(?<tenant>\w+)\.(\w+)$`, "acme.test")
	SetCaptures(r, re, m)
	check("server_name", "acme|test|acme|")
	SetCaptures(r, re, nil)
	SetLocationCaptures(r, nil, nil)
	check("a prefix location keeps them", "acme|test|acme|")
	re, m = matchOf(t, `^/(?<ver>v\d)/`, "/v1/x")
	SetLocationCaptures(r, re, m)
	check("a regex location replaces all numbers, not the names", "v1||acme|v1")
	re, m = matchOf(t, `\.php$`, "/x.php")
	SetLocationCaptures(r, re, m)
	check("a regex without groups", "||acme|v1")
	SetLocationCaptures(r, nil, nil)
	check("on to a prefix location", "acme|test|acme|v1")
	re, m = matchOf(t, `^/(?<uri>.*)-(?<ver>.*)$`, "/x-v2")
	SetCaptures(r, re, m)
	SetLocationCaptures(r, nil, nil)
	check("rewrite; $uri cannot be replaced", "x|v2|acme|v2")

	// without captures of the server, those of the location it comes from stay
	r = WithExtras(httptest.NewRequest("GET", "http://acme.test/a", nil), nil)
	re, m = matchOf(t, `^/(.*)$`, "/doc")
	SetLocationCaptures(r, re, m)
	SetLocationCaptures(r, nil, nil)
	check("nothing to bring back", "doc|||")

	// a request that has not been through WithExtras
	plain := httptest.NewRequest("GET", "/a", nil)
	SetCaptures(plain, re, m)
	SetLocationCaptures(plain, re, m)
	if got := Parse("[$1$ver]").Expand(Request(plain)); got != "[]" {
		t.Errorf("without extras: %s", got)
	}
}

func TestMatchIsLocal(t *testing.T) {
	r := WithExtras(httptest.NewRequest("GET", "/a?x=1", nil), nil)
	re, m := matchOf(t, `^/(.)`, "/outer")
	SetCaptures(r, re, m)
	re, m = matchOf(t, `^(?<args>\w)(\w)?$`, "i")
	if got := Parse("$1,$2,$3,$args,$uri").Expand(Match(re, m, Request(r))); got != "i,,,i,/a" {
		t.Errorf("local: %s", got)
	}
	if got := Parse("$1,$args").Expand(Request(r)); got != "o,x=1" {
		t.Errorf("the request's own captures changed: %s", got)
	}
}

func TestDecoded(t *testing.T) {
	r := WithExtras(httptest.NewRequest("GET", "/a", nil), nil)
	re, m := matchOf(t, `^(?<id>.)`, "/a")
	SetCaptures(r, re, m)
	for name, want := range map[string]bool{
		"1": true, "9": true, "id": true, "uri": true, "arg_x": true,
		"args": false, "request_uri": false, "host": false, "other": false,
	} {
		if _, got := Join(Pieces(r, name)); got != want {
			t.Errorf("$%s: decoded = %v", name, got)
		}
	}
}

func TestEnterMap(t *testing.T) {
	r := WithExtras(httptest.NewRequest("GET", "/a", nil), nil)
	if !EnterMap(r, "a") || !EnterMap(r, "b") || EnterMap(r, "a") {
		t.Error("a map variable was entered twice, or not at all")
	}
	LeaveMap(r, "a")
	if !EnterMap(r, "a") {
		t.Error("a map variable cannot be evaluated again")
	}
	var plain *http.Request = httptest.NewRequest("GET", "/a", nil)
	if !EnterMap(plain, "a") {
		t.Error("needs extras")
	}
}

// A client chooses what a group holds. It must not replace what a variable says about
// the request, even if the request has no such header, argument or cookie.
func TestCaptureCannotHideVariable(t *testing.T) {
	r := WithExtras(httptest.NewRequest("GET", "http://acme.test/a?mode=x", nil), func(name string) ([]Piece, bool) {
		return []Piece{{Text: "map"}}, name == "mapped"
	})
	re, m := matchOf(t, `^(?<host>.)(?<arg_mode>.)(?<arg_none>.)(?<http_x_user>.)(?<cookie_id>.)(?<mapped>.)(?<own>.)$`, "1234567")
	SetCaptures(r, re, m)
	const tmpl = "$host $arg_mode [$arg_none$http_x_user$cookie_id] $mapped $own $4"
	if got := Parse(tmpl).Expand(Request(r)); got != "acme.test x [] map 7 4" {
		t.Errorf("got %s", got)
	}
	// where a value comes from follows the same order
	for name, want := range map[string]bool{"host": false, "http_x_user": false, "mapped": false, "own": true, "4": true} {
		if _, got := Join(Pieces(r, name)); got != want {
			t.Errorf("$%s: decoded = %v", name, got)
		}
	}
}
