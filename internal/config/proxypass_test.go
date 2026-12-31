package config

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// loadBoth loads one location in both syntaxes.
func loadBoth(t *testing.T, proxyPass string) map[string]error {
	t.Helper()
	nginx := fmt.Sprintf("http { server { listen 80; location / { proxy_pass %s; } } }", strconv.Quote(proxyPass))
	yaml := fmt.Sprintf("http:\n  servers:\n    - listen: [80]\n      locations:\n        - {path: /, proxy_pass: %q}\n", proxyPass)
	out := map[string]error{}
	for file, src := range map[string]string{"crest.conf": nginx, "crest.yml": yaml} {
		cfg, err := LoadBytes(file, []byte(src))
		out[file] = err
		if err == nil && cfg.HTTP.Servers[0].Locations[0].ProxyPass != proxyPass {
			t.Errorf("%s: proxy_pass %q became %q", file, proxyPass, cfg.HTTP.Servers[0].Locations[0].ProxyPass)
		}
	}
	return out
}

func TestProxyPassURLs(t *testing.T) {
	for _, u := range []string{
		"http://backend", "https://10.0.0.1:8443/x/", "http://[::1]:80", "HTTP://a",
		"https://node$1.example.com$2", "https://$1.internal.example.com", "http://$backend", "http://127.0.0.1:$port/",
		"$scheme://$host$request_uri", "https://${sub}.example.com/$2$is_args$args", "http://$1/a?b=$2", "HTTPS://$1",
		"http://[::1]:$port", "$1s://a", "http://a/$",
	} {
		for file, err := range loadBoth(t, u) {
			if err != nil {
				t.Errorf("%s: %q rejected: %v", file, u, err)
			}
		}
	}
	for _, u := range []string{
		"ftp://a", "a.example.com", "http://", "http:///x", "http:a", "://a", "http://a b/", "http://a:x/", "unix:/run/x.sock",
		"ftp://$1", "$1.example.com", "$backend", "http:$1", "http://$1.example.com\\x", "http://u@$1", "http://a#$1",
		"http:///$1", "http://?$args", "http:// $1", "://$1", "http://${1", "http://$-$1", "file://$host$uri", "http ://$1",
	} {
		for file, err := range loadBoth(t, u) {
			if err == nil || !strings.Contains(err.Error(), "invalid proxy_pass URL") {
				t.Errorf("%s: %q: %v", file, u, err)
			}
		}
	}
	if _, err := LoadBytes("crest.conf", []byte("http {\n server {\n location / {\n proxy_pass ftp://$1;\n } } }")); err == nil || !strings.Contains(err.Error(), "line 4") {
		t.Errorf("the error does not name the line: %v", err)
	}
}

func TestLexBracedVariables(t *testing.T) {
	for src, want := range map[string][]string{
		"proxy_pass http://node${1}.example.com${path};": {"http://node${1}.example.com${path}"},
		"return 200 ${a}${b_2};":                         {"200", "${a}${b_2}"},
		"return 200 a${a};":                              {"200", "a${a}"},
	} {
		ds, err := Parse(src)
		if err != nil || len(ds) != 1 || !reflect.DeepEqual(ds[0].Args, want) {
			t.Errorf("%s: %+v, %v", src, ds, err)
		}
	}
	// a brace behind any other "$" still opens or ends a block
	for _, src := range []string{`location ~ \.php${ return 200 a$; }`, `location ~ x${return 200;}`, "location ~ x$ { root ${a}b; }"} {
		ds, err := Parse(src)
		if err != nil || len(ds) != 1 || len(ds[0].Block) != 1 {
			t.Errorf("%s: %+v, %v", src, ds, err)
		}
	}
}

// The first regex that matches decides, so the order of a map must survive YAML.
func TestYAMLMapKeepsOrder(t *testing.T) {
	var yml, conf strings.Builder
	yml.WriteString("http:\n  maps:\n    - source: $uri\n      target: $x\n      cases:\n        default: d\n")
	conf.WriteString("http { map $uri $x { default d;\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&yml, "        '~^/%d(.)': $1-%d\n", 97*i%20, i)
		fmt.Fprintf(&conf, "~^/%d(.) $1-%d;\n", 97*i%20, i)
	}
	yml.WriteString("        '~*Q': ''\n        plain: null\n  servers: [{listen: [80]}]\n")
	conf.WriteString("~*Q ''; plain ''; } server { listen 80; } }")
	a, err := LoadBytes("crest.yml", []byte(yml.String()))
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadBytes("crest.conf", []byte(conf.String()))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := a.HTTP.Maps[0].Cases, b.HTTP.Maps[0].Cases; !reflect.DeepEqual(got, want) {
		t.Errorf("YAML: %+v\nnginx: %+v", got, want)
	}

	a, err = LoadBytes("crest.yml", []byte("http:\n  maps:\n    - {source: $a, target: $b, cases: &base {z: 1, '~y': 2}}\n    - {source: $a, target: $c, cases: *base}\n    - {source: $a, target: $d, cases: {'~x': 3, <<: *base}}\n  servers: [{listen: [80]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"z ~y", "z ~y", "~x z ~y"} {
		var keys []string
		for _, c := range a.HTTP.Maps[i].Cases {
			if c.IsRegex {
				c.Key = "~" + c.Key
			}
			keys = append(keys, c.Key)
		}
		if got := strings.Join(keys, " "); got != want {
			t.Errorf("map %d: %s, want %s", i, got, want)
		}
	}
	if _, err := LoadBytes("crest.yml", []byte("http:\n  maps: [{source: $a, target: $b, cases: {x: 1, x: 2}}]\n  servers: [{listen: [80]}]\n")); err == nil || !strings.Contains(err.Error(), "already defined") {
		t.Errorf("duplicate key: %v", err)
	}
}
