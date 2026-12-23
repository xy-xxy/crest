package config

import (
	"strings"
	"testing"
)

// TestProxyInterceptErrorsBothFormats checks that every scope keeps its own
// setting, and that an absent one stays nil so the server build can inherit.
func TestProxyInterceptErrorsBothFormats(t *testing.T) {
	ds, err := Parse(`http {
    proxy_intercept_errors on;
    server {
        listen 80;
        proxy_intercept_errors off;
        location /a/ { proxy_pass http://b; proxy_intercept_errors on; }
        location /b/ { proxy_pass http://b; }
    }
    server { listen 81; }
}`)
	if err != nil {
		t.Fatal(err)
	}
	fromNginx, err := Load(ds)
	if err != nil {
		t.Fatal(err)
	}
	fromYAML, err := LoadYAML([]byte(`
http:
  proxy_intercept_errors: true
  servers:
    - listen: [80]
      proxy_intercept_errors: false
      locations:
        - {path: /a/, proxy_pass: "http://b", proxy_intercept_errors: true}
        - {path: /b/, proxy_pass: "http://b"}
    - listen: [81]
`))
	if err != nil {
		t.Fatal(err)
	}
	show := func(b *bool) string {
		switch {
		case b == nil:
			return "unset"
		case *b:
			return "on"
		}
		return "off"
	}
	for name, cfg := range map[string]*Config{"nginx": fromNginx, "yaml": fromYAML} {
		if len(cfg.Warnings) != 0 {
			t.Errorf("%s: unexpected warnings %v", name, cfg.Warnings)
		}
		s := cfg.HTTP.Servers
		got := []string{
			show(cfg.HTTP.ProxyInterceptErrors), show(s[0].ProxyInterceptErrors),
			show(s[0].Locations[0].ProxyInterceptErrors), show(s[0].Locations[1].ProxyInterceptErrors),
			show(s[1].ProxyInterceptErrors),
		}
		if g := strings.Join(got, " "); g != "on off on unset unset" {
			t.Errorf("%s: http/server/location settings = %s", name, g)
		}
	}
}

func TestProxyInterceptErrorsNestedLocation(t *testing.T) {
	ds, err := Parse(`http { server { listen 80;
    location /a/ {
        proxy_intercept_errors on;
        location /a/inherit/ {
            proxy_pass http://b;
            location /a/inherit/deep/ { proxy_pass http://b; }
        }
        location /a/off/ {
            proxy_pass http://b;
            location /a/off/deep/ { proxy_pass http://b; }
            location /a/off/on/ { proxy_pass http://b; proxy_intercept_errors on; }
            proxy_intercept_errors off;
        }
    }
} }`)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(ds)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"/a/": true, "/a/inherit/": true, "/a/inherit/deep/": true,
		"/a/off/": false, "/a/off/deep/": false, "/a/off/on/": true,
	}
	for _, loc := range cfg.HTTP.Servers[0].Locations {
		value, ok := want[loc.Pattern]
		if !ok {
			t.Errorf("unexpected location %s", loc.Pattern)
		} else if loc.ProxyInterceptErrors == nil || *loc.ProxyInterceptErrors != value {
			t.Errorf("%s: expected proxy_intercept_errors = %t", loc.Pattern, value)
		}
		delete(want, loc.Pattern)
	}
	if len(want) != 0 {
		t.Errorf("missing nested locations: %v", want)
	}
}

func TestProxyInterceptErrorsRejectsBadValue(t *testing.T) {
	for _, conf := range []string{
		`http { proxy_intercept_errors yes; }`,
		`http { server { listen 80; proxy_intercept_errors; } }`,
		`http { server { listen 80; location / { proxy_intercept_errors on off; } } }`,
	} {
		ds, err := Parse(conf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Load(ds); err == nil || !strings.Contains(err.Error(), "proxy_intercept_errors") {
			t.Errorf("%s: err = %v", conf, err)
		}
	}
	if _, err := LoadYAML([]byte("http: {proxy_intercept_errors: maybe}")); err == nil {
		t.Error("YAML accepted a non-boolean value")
	}
}
