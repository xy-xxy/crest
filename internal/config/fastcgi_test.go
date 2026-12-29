package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Every FastCGI directive, in both syntaxes, must give the same settings.
func TestFastCGIFrontEndsAgree(t *testing.T) {
	ng, err := loadNginx(t, `
http {
    fastcgi_cache_path /var/cache/php keys_zone=php:10m;
    fastcgi_param B "two words";
    fastcgi_param A $request_method;
    fastcgi_connect_timeout 5s;
    fastcgi_send_timeout 1m;
    fastcgi_read_timeout 300;
    upstream php {
        server unix:/run/php/php-fpm.sock weight=2;
        server 127.0.0.1:9000 backup;
        keepalive 4;
    }
    server {
        listen 8080;
        fastcgi_index index.php;
        fastcgi_buffering off;
        fastcgi_keep_conn on;
        fastcgi_cache_valid 200 302 10m;
        fastcgi_cache_valid any 1m;
        location ~ ^(.+\.php)(/.*)?$ {
            fastcgi_pass php;
            fastcgi_split_path_info ^(.+\.php)(/.*)$;
            fastcgi_param HTTPS $https if_not_empty;
            fastcgi_param EMPTY "";
            fastcgi_buffers 16 16k;
            fastcgi_max_temp_file_size 0;
            fastcgi_intercept_errors on;
            fastcgi_hide_header X-Powered-By;
            fastcgi_hide_header X-Debug;
            fastcgi_pass_header X-Accel-Expires;
            fastcgi_cache php;
            fastcgi_buffer_size 32k;
            fastcgi_busy_buffers_size 32k;
            fastcgi_temp_file_write_size 256k;
            fastcgi_request_buffering off;
        }
    }
}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(ng.Warnings) != 0 {
		t.Errorf("warnings: %q", ng.Warnings)
	}
	ym, err := LoadYAML([]byte(`
http:
  cache_paths: {php: /var/cache/php}
  fastcgi_params: {A: $request_method, B: two words}
  fastcgi_connect_timeout: 5s
  fastcgi_send_timeout: 1m
  fastcgi_read_timeout: 300
  upstreams:
    php:
      keepalive: 4
      servers:
        - {address: "unix:/run/php/php-fpm.sock", weight: 2}
        - {address: "127.0.0.1:9000", backup: true}
  servers:
    - listen: [8080]
      fastcgi_index: index.php
      fastcgi_buffering: false
      fastcgi_keep_conn: true
      fastcgi_cache_valid: [{codes: [200, 302], time: 10m}, {any: true, time: 1m}]
      locations:
        - path: ^(.+\.php)(/.*)?$
          match: regex
          fastcgi_pass: php
          fastcgi_split_path_info: ^(.+\.php)(/.*)$
          fastcgi_params:
            - {name: HTTPS, value: $https, if_not_empty: true}
            - {name: EMPTY, value: ""}
          fastcgi_buffers: {count: 16, size: 16k}
          fastcgi_max_temp_file_size: "0"
          fastcgi_intercept_errors: true
          fastcgi_hide_header: [X-Powered-By, X-Debug]
          fastcgi_pass_header: [X-Accel-Expires]
          fastcgi_cache: php
`))
	if err != nil {
		t.Fatal(err)
	}

	byName := func(ps []FastCGIParam) map[string]FastCGIParam {
		m := map[string]FastCGIParam{}
		for _, p := range ps {
			m[p.Name] = p
		}
		return m
	}
	same := func(what string, a, b FastCGI) {
		t.Helper()
		if !reflect.DeepEqual(byName(a.Params), byName(b.Params)) {
			t.Errorf("%s parameters differ:\nnginx %+v\nyaml  %+v", what, a.Params, b.Params)
		}
		a.Params, b.Params = nil, nil // a YAML mapping has no order
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s differs:\nnginx %+v\nyaml  %+v", what, a, b)
		}
	}
	nl, yl := ng.HTTP.Servers[0].Locations[0], ym.HTTP.Servers[0].Locations[0]
	same("http", ng.HTTP.FastCGI, ym.HTTP.FastCGI)
	same("server", ng.HTTP.Servers[0].FastCGI, ym.HTTP.Servers[0].FastCGI)
	same("location", nl.FastCGI, yl.FastCGI)
	if !reflect.DeepEqual(ng.HTTP.CachePaths, ym.HTTP.CachePaths) || ng.HTTP.CachePaths["php"] != "/var/cache/php" {
		t.Errorf("cache paths: %v, %v", ng.HTTP.CachePaths, ym.HTTP.CachePaths)
	}
	if !reflect.DeepEqual(ng.HTTP.Upstreams["php"].Servers, ym.HTTP.Upstreams["php"].Servers) {
		t.Errorf("upstreams: %+v, %+v", ng.HTTP.Upstreams["php"].Servers, ym.HTTP.Upstreams["php"].Servers)
	}
	for _, l := range []*Location{nl, yl} {
		if l.FastCGIPass != "php" || l.FastCGISplitPath != `^(.+\.php)(/.*)$` {
			t.Errorf("location: %q %q", l.FastCGIPass, l.FastCGISplitPath)
		}
	}

	// and they are the right ones
	f := nl.FastCGI.Inherit(ng.HTTP.Servers[0].FastCGI).Inherit(ng.HTTP.FastCGI)
	want := []FastCGIParam{{Name: "B", Value: "two words"}, {Name: "A", Value: "$request_method"}, {Name: "HTTPS", Value: "$https", IfNotEmpty: true}, {Name: "EMPTY"}}
	if !reflect.DeepEqual(f.Params, want) {
		t.Errorf("effective params: %+v", f.Params)
	}
	if *f.ConnectTimeout != 5*time.Second || *f.SendTimeout != time.Minute || *f.ReadTimeout != 5*time.Minute ||
		f.Index != "index.php" || *f.Buffering || !*f.KeepConn || !*f.InterceptErrors ||
		*f.BufferMem != 256<<10 || *f.MaxTempFile != 0 || f.Cache != "php" || len(f.CacheValids) != 2 {
		t.Errorf("effective settings: %+v", f)
	}
}

func TestFastCGIInherit(t *testing.T) {
	yes, no := true, false
	outer := FastCGI{Index: "index.php", KeepConn: &yes, Cache: "z", HideHeaders: []string{"X-A"},
		Params: []FastCGIParam{{Name: "A", Value: "1"}, {Name: "B", Value: "2", IfNotEmpty: true}}}
	got := FastCGI{KeepConn: &no, Cache: "off", Params: []FastCGIParam{{Name: "B", Value: "3"}, {Name: "C", Value: "4"}, {Name: "C", Value: "5"}}}.Inherit(outer)
	want := FastCGI{Index: "index.php", KeepConn: &no, Cache: "off", HideHeaders: []string{"X-A"},
		Params: []FastCGIParam{{Name: "A", Value: "1"}, {Name: "B", Value: "3"}, {Name: "C", Value: "5"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if outer.Params[1].Value != "2" {
		t.Error("Inherit changed the outer scope, which other locations share")
	}
}

// A nested location inherits from the location around it, as in nginx.
func TestFastCGINestedLocation(t *testing.T) {
	cfg, err := loadNginx(t, `
http { server { location /app/ {
    fastcgi_split_path_info ^(.+\.php)(.*)$;
    fastcgi_param A outer; fastcgi_param B outer; fastcgi_index i.php;
    location ~ \.php$ { fastcgi_pass 127.0.0.1:9000; fastcgi_param B inner; }
} } }`)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range cfg.HTTP.Servers[0].Locations {
		if l.FastCGIPass == "" {
			continue
		}
		if want := []FastCGIParam{{Name: "A", Value: "outer"}, {Name: "B", Value: "inner"}}; !reflect.DeepEqual(l.FastCGI.Params, want) {
			t.Errorf("params: %+v", l.FastCGI.Params)
		}
		if l.FastCGI.Index != "i.php" || l.FastCGISplitPath == "" {
			t.Errorf("not inherited: %+v %q", l.FastCGI, l.FastCGISplitPath)
		}
		return
	}
	t.Fatal("the nested location is missing")
}

func TestParseFastCGIPass(t *testing.T) {
	for in, want := range map[string]struct {
		addr string
		name bool
	}{
		"127.0.0.1:9000":             {"127.0.0.1:9000", false},
		"fastcgi://127.0.0.1:9000":   {"127.0.0.1:9000", false},
		"php:9000":                   {"php:9000", false},
		"[::1]:9000":                 {"[::1]:9000", false},
		"unix:/run/php/fpm.sock":     {"unix:/run/php/fpm.sock", false},
		"unix:run/fpm.sock":          {"unix:run/fpm.sock", false},
		`unix:C:\php\new.sock`:       {`unix:C:\php\new.sock`, false},
		"fastcgi://unix:/run/f.sock": {"unix:/run/f.sock", false},
		"php_backend":                {"php_backend", true},
	} {
		addr, name, err := ParseFastCGIPass(in)
		if err != nil || addr != want.addr || name != want.name {
			t.Errorf("%q: got %q %v %v", in, addr, name, err)
		}
	}
	for _, in := range []string{"", "fastcgi://", "unix:", "http://127.0.0.1:9000", "127.0.0.1:9000/x", "127.0.0.1:", ":9000", "$backend", "a b", "::1:9000"} {
		if addr, _, err := ParseFastCGIPass(in); err == nil {
			t.Errorf("%q accepted as %q", in, addr)
		}
	}
}

func TestFastCGIInvalid(t *testing.T) {
	loc := func(s string) string { return "http { server { location / { " + s + " } } }" }
	for src, want := range map[string]string{
		loc("fastcgi_pass 127.0.0.1:9000; proxy_pass http://127.0.0.1:80;"): "both proxy_pass and fastcgi_pass",
		loc("fastcgi_pass;"):                       "fastcgi_pass",
		loc("fastcgi_pass http://127.0.0.1:9000;"): "invalid fastcgi_pass",
		loc("fastcgi_param A;"):                    "fastcgi_param",
		loc("fastcgi_param A b nope;"):             `"nope"`,
		loc("fastcgi_read_timeout soon;"):          "fastcgi_read_timeout",
		loc("fastcgi_keep_conn maybe;"):            "fastcgi_keep_conn",
		loc("fastcgi_buffers 8;"):                  "fastcgi_buffers",
		loc("fastcgi_split_path_info;"):            "fastcgi_split_path_info",
		loc("fastcgi_index a b;"):                  "fastcgi_index",
		"http { fastcgi_cache_path /a; }":          "keys_zone",
		"http { proxy_cache_path /a keys_zone=z:1m; fastcgi_cache_path /b keys_zone=z:1m; }": `"z"`,
		"http { fastcgi_cache_path /a keys_zone=z:1m; proxy_cache_path /b keys_zone=z:1m; }": `keys_zone "z" is already used for "/a"`,
		"http { proxy_cache_path /a keys_zone=z:1m; proxy_cache_path /b keys_zone=z:1m; }":   `keys_zone "z" is already used for "/a"`,
	} {
		if _, err := loadNginx(t, src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s\n  got %v, want an error naming %s", src, err, want)
		}
	}

	yloc := func(s string) string {
		return "http:\n  servers:\n    - locations:\n        - {path: /, " + s + "}\n"
	}
	for src, want := range map[string]string{
		yloc(`fastcgi_pass: "127.0.0.1:9000", proxy_pass: "http://127.0.0.1:80"`): "both proxy_pass and fastcgi_pass",
		yloc(`fastcgi_pass: "http://127.0.0.1:9000"`):                             "invalid fastcgi_pass",
		yloc(`fastcgi_params: {A: {value: b, if_empty: true}}`):                   `"if_empty"`,
		yloc(`fastcgi_params: {A: {if_not_empty: true}}`):                         "needs a value",
		yloc(`fastcgi_params: {A: [b]}`):                                          `fastcgi_params "A"`,
		yloc(`fastcgi_params: {A: {name: B, value: b}}`):                          `"name"`,
		yloc(`fastcgi_params: [{value: b}]`):                                      "fastcgi_params[0] needs a name",
		yloc(`fastcgi_params: [A]`):                                               "fastcgi_params[0]",
		yloc(`fastcgi_params: text`):                                              "mapping or a list",
		yloc(`fastcgi_params: {A: b, A: c}`):                                      "already defined",
		yloc(`fastcgi_read_timeout: soon`):                                        "fastcgi_read_timeout",
		yloc(`fastcgi_max_temp_file_size: big`):                                   "fastcgi_max_temp_file_size",
		yloc(`fastcgi_cache_valid: [{codes: [200]}]`):                             "fastcgi_cache_valid[0] needs a time",
		yloc(`fastcgi_parms: {A: b}`):                                             "fastcgi_parms",
		"http:\n  fastcgi_pass: 127.0.0.1:9000\n":                                 "fastcgi_pass",
	} {
		if _, err := LoadYAML([]byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s\n  got %v, want an error naming %s", src, err, want)
		}
	}
}

func TestFastCGIParamsYAMLForms(t *testing.T) {
	cfg, err := LoadYAML([]byte(`
http:
  fastcgi_params: &base {APP_ENV: prod, PORT: 8080, DEBUG: false}
  servers:
    - fastcgi_params: {<<: *base, APP_ENV: {value: test, if_not_empty: true}}
      locations: [{path: /, fastcgi_pass: "127.0.0.1:9000"}]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []FastCGIParam{{Name: "APP_ENV", Value: "test", IfNotEmpty: true}, {Name: "DEBUG", Value: "false"}, {Name: "PORT", Value: "8080"}}
	if got := cfg.HTTP.Servers[0].FastCGI.Params; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestFastCGIPathsAnchored(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "nginx.conf")
	writeFile(t, conf, `
http {
    fastcgi_cache_path cache\new keys_zone=z:1m;
    upstream php { server unix:run/a.sock; server 127.0.0.1:9000; }
    server {
        location /a { fastcgi_pass unix:run/b.sock; }
        location /b { fastcgi_pass fastcgi://unix:run/c.sock; }
        location /c { fastcgi_pass unix:/abs/d.sock; }
        location /d { fastcgi_pass php; }
    }
}`)
	cfg, err := LoadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range cfg.HTTP.Servers[0].Locations {
		got = append(got, l.FastCGIPass)
	}
	abs := "unix:/abs/d.sock"
	if runtime.GOOS == "windows" {
		abs = got[2] // no volume name, so how it is anchored is up to the platform
	}
	if want := []string{"unix:" + filepath.Join(dir, "run/b.sock"), "fastcgi://unix:" + filepath.Join(dir, "run/c.sock"), abs, "php"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fastcgi_pass: %q, want %q", got, want)
	}
	up := cfg.HTTP.Upstreams["php"].Servers
	if up[0].Addr != "unix:"+filepath.Join(dir, "run/a.sock") || up[1].Addr != "127.0.0.1:9000" {
		t.Errorf("upstream: %+v", up)
	}
	if got := cfg.HTTP.CachePaths["z"]; !strings.HasSuffix(got, `cache\new`) || !filepath.IsAbs(got) {
		t.Errorf("cache path: %q", got) // "\n" must not become a newline
	}
}

func TestBuiltinFastCGIIncludes(t *testing.T) {
	params := func(t *testing.T, dir, include string) (map[string]FastCGIParam, error) {
		t.Helper()
		conf := filepath.Join(dir, "nginx.conf")
		writeFile(t, conf, "http { server { location / { include "+include+"; fastcgi_pass 127.0.0.1:9000; } } }")
		cfg, err := LoadFile(conf)
		if err != nil {
			return nil, err
		}
		m := map[string]FastCGIParam{}
		for _, p := range cfg.HTTP.Servers[0].Locations[0].FastCGI.Params {
			m[p.Name] = p
		}
		return m, nil
	}
	for _, name := range []string{"fastcgi_params", "fastcgi_params.default", "fastcgi.conf", "fastcgi.conf.default", "/etc/nginx-missing/fastcgi_params", "snippets/fastcgi.conf"} {
		got, err := params(t, t.TempDir(), name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got["QUERY_STRING"].Value != "$query_string" || !got["HTTPS"].IfNotEmpty || got["REDIRECT_STATUS"].Value != "200" {
			t.Errorf("%s: incomplete set %v", name, got)
		}
		// nginx has SCRIPT_FILENAME only in fastcgi.conf
		if _, ok := got["SCRIPT_FILENAME"]; ok != strings.Contains(name, "fastcgi.conf") {
			t.Errorf("%s: SCRIPT_FILENAME defined: %v", name, ok)
		}
	}

	for _, name := range []string{"fastcgi_params", "fastcgi.conf"} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, name), "fastcgi_param ONLY disk;")
		got, err := params(t, dir, name)
		if err != nil || len(got) != 1 || got["ONLY"].Value != "disk" {
			t.Errorf("%s on disk must win: %v %v", name, got, err)
		}
		writeFile(t, filepath.Join(dir, name), "fastcgi_param BROKEN;")
		if _, err := params(t, dir, name); err == nil {
			t.Errorf("syntax error in local %s was silently ignored", name)
		}
	}

	for _, name := range []string{"fastcgi_params2", "my_fastcgi.conf", "mime.types", "proxy_params", "fastcgi_params.bak"} {
		if _, err := params(t, t.TempDir(), name); err == nil {
			t.Errorf("missing include %s accepted", name)
		}
	}
	// a file that is there but cannot be read is an error, not a fallback
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "fastcgi_params"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := params(t, dir, "fastcgi_params"); err == nil {
		t.Error("an unreadable fastcgi_params was replaced silently")
	}
	// a glob matching nothing stays empty, as before
	if got, err := params(t, t.TempDir(), "fastcgi_param[s]"); err != nil || len(got) != 0 {
		t.Errorf("glob: %v %v", got, err)
	}
}

// proxy_cache and fastcgi_cache may share a zone, as long as both name its directory.
func TestCachePathsShareZone(t *testing.T) {
	for _, src := range []string{
		"http { proxy_cache_path /a keys_zone=z:1m; fastcgi_cache_path /a keys_zone=z:1m; server {} }",
		"http { fastcgi_cache_path /a keys_zone=z:1m; proxy_cache_path /a keys_zone=z:1m; server {} }",
	} {
		cfg, err := loadNginx(t, src)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if len(cfg.HTTP.CachePaths) != 1 || cfg.HTTP.CachePaths["z"] == "" {
			t.Errorf("%s: got %v", src, cfg.HTTP.CachePaths)
		}
	}
}
