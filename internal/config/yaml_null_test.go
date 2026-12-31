package config

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// yaml.v3 decodes a null entry of a pointer list or map to a nil pointer, and
// drops one from a struct list. Such an entry must be reported, neither
// dereferenced nor silently dropped.
func TestYAMLNullEntriesRejected(t *testing.T) {
	const okServer = `
  servers:
    - listen: [8080]
      locations:
        - {path: /, return: {code: 200, body: ok}}
`
	const okStream = `
  servers:
    - {listen: "3306", proxy_pass: "127.0.0.1:3307"}
`
	location := func(directive string) string {
		return "http:\n  servers:\n    - locations:\n        - {path: /api/, proxy_pass: \"http://127.0.0.1:9001\", " + directive + "}\n"
	}
	cases := []struct {
		name, src, want string
	}{
		{"http servers null", "http:\n  servers: [null]\n", "http.servers[0]"},
		{"http servers tilde", "http:\n  servers: [~]\n", "http.servers[0]"},
		{"http servers bare dash", "http:\n  servers:\n    -\n", "http.servers[0]"},
		{"http servers dash comment", "http:\n  servers:\n    - # listen: [80]\n", "http.servers[0]"},
		{"http servers second entry", "http:" + okServer + "    -\n", "http.servers[1]"},
		{"locations null", "http:\n  servers:\n    - listen: [8080]\n      locations: [null]\n", "http.servers[0].locations[0]"},
		{"locations bare dash", "http:" + okServer + "        -\n", "http.servers[0].locations[1]"},
		{"http upstream null", "http:\n  upstreams: {api: null}" + okServer, `http.upstreams "api"`},
		{"http upstream no value", "http:\n  upstreams:\n    api:" + okServer, `http.upstreams "api"`},
		{"stream upstream null", "stream:\n  upstreams: {db: null}" + okStream, `stream.upstreams "db"`},
		{"stream servers null", "stream:\n  servers: [null]\n", "stream.servers[0]"},
		{"stream servers bare dash", "stream:" + okStream + "    -\n", "stream.servers[1]"},

		// dropping one of these would leave the location open to everyone
		{"access null", location("access: [null]"), "access[0]"},
		{"access null after allow", location("access: [{allow: 127.0.0.1}, null]"), "access[1]"},
		{"access empty mapping", location("access: [{}]"), "access[0]"},
		{"access allow and deny in one entry", location("access: [{allow: 127.0.0.1, deny: all}]"), "access[0]"},
		{"access commented out deny", "http:\n  access:\n    - allow: 127.0.0.1\n    - # deny: all" + okServer, "access[1]"},
		{"access null in server", "http:\n  servers:\n    - access: [null]\n", "access[0]"},

		{"add_headers null", location("add_headers: [null]"), "add_headers[0]"},
		{"add_headers without name", location("add_headers: [{name: X-A, value: b}, {value: b}]"), "add_headers[1]"},
		{"add_headers null in http", "http:\n  add_headers: [null]" + okServer, "add_headers[0]"},
		{"add_headers null in server", "http:\n  servers:\n    - add_headers: [null]\n", "add_headers[0]"},

		// an empty "from" is a prefix of everything and would shadow later rules
		{"proxy_redirect null", location("proxy_redirect: [null]"), `location "/api/": proxy_redirect[0]`},
		{"proxy_redirect null after default", location("proxy_redirect: [default, null]"), `location "/api/": proxy_redirect[1]`},
		{"proxy_cookie_path null", location("proxy_cookie_path: [null]"), `location "/api/": proxy_cookie_path[0]`},
		{"fastcgi_params null value", location("fastcgi_params: {A: null}"), `line 4: fastcgi_params "A"`},
		{"fastcgi_params no value", "http:\n  fastcgi_params:\n    A:" + okServer, `fastcgi_params "A"`},
		{"fastcgi_params null value field", location("fastcgi_params: {A: {value: null}}"), `fastcgi_params "A": value`},
		{"fastcgi_params null in list", location("fastcgi_params: [{name: A, value: b}, null]"), "fastcgi_params[1]"},
		{"fastcgi_params bare dash", "http:\n  fastcgi_params:\n    - {name: A, value: b}\n    -" + okServer, "fastcgi_params[1]"},
		{"fastcgi_params null name", location("fastcgi_params: [{name: null, value: b}]"), "fastcgi_params[0]: name"},
		{"fastcgi_hide_header null", location("fastcgi_hide_header: [X-A, null]"), "fastcgi_hide_header[1]"},
		{"fastcgi_pass_header null", "http:\n  servers:\n    - fastcgi_pass_header: [null]\n", "fastcgi_pass_header[0]"},
		{"fastcgi_cache_valid null", location("fastcgi_cache_valid: [null]"), "fastcgi_cache_valid[0]"},

		// silently dropping one would send text the rule was meant to hide
		{"sub_filters null", location("sub_filters: [null]"), "line 4: sub_filters[0] is empty"},
		{"sub_filters tilde after a rule", location("sub_filters: [{from: a, to: b}, ~]"), "sub_filters[1] is empty"},
		{"sub_filters bare dash", "http:\n  sub_filters:\n    - {from: a, to: b}\n    -" + okServer, "sub_filters[1] is empty"},
		{"sub_filters dash comment in server", "http:\n  servers:\n    - sub_filters:\n        - # {from: a, to: b}\n", "sub_filters[0] is empty"},
		{"sub_filters empty mapping", location("sub_filters: [{}]"), "sub_filters[0]: needs a from"},
		{"sub_filters single empty mapping", location("sub_filters: {}"), "sub_filters: needs a from"},
		{"sub_filters null from", location("sub_filters: [{from: null, to: b}]"), "sub_filters[0]: needs a from"},
		{"sub_filters empty from", location("sub_filters: [{from: '', to: b}]"), "sub_filters[0]: needs a from"},
		{"sub_filters null to", location("sub_filters: [{from: a, to: null}]"), "sub_filters[0]: needs a to"},

		{"proxy_cookie_path without from", location("proxy_cookie_path: [{from: /a, to: /b}, {to: /}]"), `location "/api/": proxy_cookie_path[1]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := LoadYAML([]byte(c.src))
			if err == nil {
				t.Fatalf("invalid entry accepted: %+v", cfg)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not name the entry %q", err, c.want)
			}
		})
	}
}

// The admin editor validates unsaved text in the serving process, so no null
// anywhere in the document may panic. Replace every node in turn, which also
// covers fields added to this document later.
func TestYAMLNullAnywhereDoesNotPanic(t *testing.T) {
	const src = `
error_log: {path: error.log, level: warn}
log_rotate: {max_size: 50m, max_backups: 3, max_age: 7d}
ui: {listen: "127.0.0.1:9000", token: secret, open: false, allow: [127.0.0.1]}
http:
  root: /var/www
  index: [index.html]
  gzip: {enabled: true, types: [text/css], min_length: 1k, level: 5}
  add_headers: [{name: X-A, value: b, always: true}]
  access: [{allow: 127.0.0.1}, {deny: all}]
  auth_basic: {realm: r, user_file: htpasswd}
  autoindex: true
  client_max_body_size: 1m
  proxy_connect_timeout: 5s
  proxy_read_timeout: 5s
  proxy_send_timeout: 5s
  expires: 1h
  limit_rate: 1m
  limit_rate_after: 1m
  gzip_static: true
  proxy_ssl_verify: true
  proxy_intercept_errors: true
  proxy_buffering: true
  proxy_buffers: {count: 8, size: 4k}
  proxy_max_temp_file_size: 1m
  set_real_ip_from: [10.0.0.0/8]
  real_ip_header: X-Real-IP
  real_ip_recursive: true
  access_log: {path: access.log, format: main}
  log_formats: {main: $remote_addr}
  upstreams:
    api:
      balancer: least_conn
      keepalive: 8
      servers: [{address: "127.0.0.1:9001", weight: 2, max_fails: 1, fail_timeout: 5s, backup: false, down: false}]
  limit_req_zones: {perip: {key: $remote_addr, rate: 5r/s}}
  limit_conn_zones: {conns: $remote_addr}
  cache_paths: {c: cache}
  sub_filters: [{from: a, to: b, match: regex, regex: true, case_insensitive: false, once: true}]
  sub_filter_once: false
  sub_filter_types: [text/css]
  sub_filter_last_modified: true
  fastcgi_params: {APP_ENV: prod, HTTPS: {value: $https, if_not_empty: true}}
  fastcgi_connect_timeout: 5s
  fastcgi_send_timeout: 5s
  fastcgi_read_timeout: 5s
  fastcgi_buffering: true
  fastcgi_buffers: {count: 8, size: 4k}
  fastcgi_max_temp_file_size: 1m
  maps: [{source: $host, target: $site, cases: {default: a, "~^b": c}}]
  server_tokens: false
  block_actuator: true
  ssl_protocols: [TLSv1.2]
  servers:
    - listen: [8080, {port: 8443, ssl: true, default: true}]
      server_name: [example.com]
      access_log: {off: true}
      ssl_certificate: cert.pem
      ssl_certificate_key: key.pem
      rewrites: [{pattern: ^/a$, replacement: /b, flag: last}]
      proxy_cache: c
      proxy_cache_valid: [{codes: [200], time: 1m}]
      error_pages: [{codes: [502], uri: /50x.html}]
      limit_req: {zone: perip, burst: 5, nodelay: true}
      limit_conn: {zone: conns, max: 5}
      server_tokens: true
      block_actuator: false
      ssl_protocols: [TLSv1.3]
      valid_referers: [none]
      locations:
        - path: /api/
          match: prefix
          proxy_pass: http://api
          proxy_set_header: {Host: $host}
          proxy_cookie_path: [{from: /a, to: /b}]
          proxy_redirect: [default, {from: "http://a/", to: /}]
          proxy_hide_header: [X-A]
          proxy_pass_header: [Server]
          rewrites: {pattern: ^/a$, replacement: /b}
          proxy_cache: c
          proxy_cache_valid: [{any: true, time: 1m}]
          limit_req: {zone: perip}
          limit_conn: {zone: conns, max: 1}
          valid_referers: [none]
          gzip: {enabled: false}
          sub_filters: {from: a, to: b}
        - path: \.php$
          match: regex
          fastcgi_pass: unix:/run/php.sock
          fastcgi_index: index.php
          fastcgi_split_path_info: ^(.+\.php)(/.*)$
          fastcgi_params: [{name: A, value: b, if_not_empty: true}]
          fastcgi_intercept_errors: true
          fastcgi_keep_conn: true
          fastcgi_hide_header: [X-A]
          fastcgi_pass_header: [X-B]
          fastcgi_cache: c
          fastcgi_cache_valid: [{codes: [200], time: 1m}]
        - {path: /files/, alias: /srv/files, try_files: [$uri, =404]}
        - {path: /, return: {code: 200, body: ok}}
stream:
  upstreams: {db: {servers: [{address: "127.0.0.1:3307"}]}}
  servers:
    - {listen: "3306", udp: false, proxy_pass: db, proxy_timeout: 1m, proxy_connect_timeout: 5s, proxy_responses: 1}
`
	if _, err := LoadYAML([]byte(src)); err != nil {
		t.Fatalf("base document must be valid: %v", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatal(err)
	}
	load := func(where string) {
		t.Helper()
		out, err := yaml.Marshal(&doc)
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("null at %s panics: %v", where, p)
			}
		}()
		LoadYAML(out) // most nulls just mean "unset"; only a panic is wrong here
	}
	replaced := 0
	var walk func(n *yaml.Node, where string)
	walk = func(n *yaml.Node, where string) {
		for i, child := range n.Content {
			at := fmt.Sprintf("%s[%d]", where, i)
			if n.Kind == yaml.MappingNode {
				if i%2 == 0 {
					continue // a key
				}
				at = where + "." + n.Content[i-1].Value
			}
			n.Content[i] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
			load(at)
			replaced++
			n.Content[i] = child
			walk(child, at)
		}
	}
	walk(&doc, "")
	if replaced < 205 {
		t.Fatalf("only %d nodes replaced; the walk is broken", replaced)
	}
}
