package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestIncludeAllContextsAndGlob(t *testing.T) {
	dir := t.TempDir()

	// Real nginx mime.types style file (types block silently accepted in http)
	writeFile(t, filepath.Join(dir, "mime.types"), `
types {
    text/html html htm;
    application/javascript js;
}
`)
	// Shared snippet reused across two locations (must not trigger cycle error)
	writeFile(t, filepath.Join(dir, "snippets", "proxy_params"), `
proxy_set_header Host $host;
proxy_set_header X-Real-IP $remote_addr;
`)
	// Map entries included inside map block
	writeFile(t, filepath.Join(dir, "snippets", "map_entries.conf"), `
default "";
websocket upgrade;
`)
	// Upstream nodes included inside upstream block
	writeFile(t, filepath.Join(dir, "snippets", "up_nodes.conf"), `
server 127.0.0.1:9001 weight=2;
server 127.0.0.1:9002;
`)
	// Two vhosts loaded via conf.d/*.conf glob + nested include to snippets/
	writeFile(t, filepath.Join(dir, "conf.d", "01-a.conf"), `
server {
    listen 8081;
    server_name a.example.com;
    location /a/ {
        include snippets/proxy_params;
        proxy_pass http://app;
    }
}
`)
	writeFile(t, filepath.Join(dir, "conf.d", "02-b.conf"), `
server {
    listen 8082;
    server_name b.example.com;
    location /b/ {
        include snippets/proxy_params;
        proxy_pass http://app;
    }
}
`)
	// Subdirectory inside conf.d should be skipped by glob
	if err := os.MkdirAll(filepath.Join(dir, "conf.d", "disabled.conf"), 0755); err != nil {
		t.Fatal(err)
	}
	// Stream config included at top level
	writeFile(t, filepath.Join(dir, "stream.conf"), `
stream {
    server {
        listen 15432;
        proxy_pass 127.0.0.1:5432;
    }
}
`)
	// Main config
	mainPath := filepath.Join(dir, "nginx.conf")
	writeFile(t, mainPath, `
include stream.conf;
http {
    include mime.types;
    include empty_dir/*.conf;
    map $http_upgrade $conn_upgrade {
        include snippets/map_entries.conf;
    }
    upstream app {
        include snippets/up_nodes.conf;
    }
    include conf.d/*.conf;
}
`)

	cfg, err := LoadFile(mainPath)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", cfg.Warnings)
	}
	if cfg.Stream == nil || len(cfg.Stream.Servers) != 1 || cfg.Stream.Servers[0].Addr != ":15432" {
		t.Fatalf("stream include missing: %+v", cfg.Stream)
	}
	if cfg.HTTP == nil || len(cfg.HTTP.Servers) != 2 {
		t.Fatalf("want 2 servers from conf.d/*.conf, got %+v", cfg.HTTP)
	}
	if cfg.HTTP.Servers[0].ServerNames[0] != "a.example.com" || cfg.HTTP.Servers[1].ServerNames[0] != "b.example.com" {
		t.Errorf("glob order wrong: %v, %v", cfg.HTTP.Servers[0].ServerNames, cfg.HTTP.Servers[1].ServerNames)
	}
	for idx, sv := range cfg.HTTP.Servers {
		if len(sv.Locations) != 1 || len(sv.Locations[0].ProxyHeaders) != 2 {
			t.Errorf("server %d missing proxy_params headers: %+v", idx, sv.Locations)
		}
	}
	if up := cfg.HTTP.Upstreams["app"]; up == nil || len(up.Servers) != 2 {
		t.Errorf("upstream include wrong: %+v", up)
	}
	if len(cfg.HTTP.Maps) != 1 || len(cfg.HTTP.Maps[0].Cases) != 2 {
		t.Errorf("map include wrong: %+v", cfg.HTTP.Maps)
	}
	if len(cfg.Includes) != 7 {
		t.Errorf("Includes len = %d (%v), want 7 unique files", len(cfg.Includes), cfg.Includes)
	}
}

func TestIncludeMissingLiteralErrors(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "nginx.conf")
	writeFile(t, mainPath, `
http {
    include does-not-exist.conf;
    server { listen 80; }
}
`)
	_, err := LoadFile(mainPath)
	if err == nil || !strings.Contains(err.Error(), "does-not-exist.conf") {
		t.Fatalf("expected error for missing literal include, got %v", err)
	}
}

func TestIncludeCycleDetected(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.conf")
	b := filepath.Join(dir, "b.conf")
	writeFile(t, a, "http { include b.conf; }")
	writeFile(t, b, "include a.conf;")

	_, err := LoadFile(a)
	if err == nil || !strings.Contains(err.Error(), "include cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}

	// Self-include via glob in same directory
	self := filepath.Join(dir, "self.conf")
	writeFile(t, self, "http { include self*.conf; }")
	_, err = LoadFile(self)
	if err == nil || !strings.Contains(err.Error(), "include cycle") {
		t.Fatalf("expected self-glob cycle error, got %v", err)
	}

	if runtime.GOOS != "windows" {
		symDir := t.TempDir()
		mainC := filepath.Join(symDir, "main.conf")
		linkC := filepath.Join(symDir, "link.conf")
		writeFile(t, mainC, "http { include link.conf; }")
		if err := os.Symlink(mainC, linkC); err != nil {
			t.Fatal(err)
		}
		_, err = LoadFile(mainC)
		if err == nil || !strings.Contains(err.Error(), "include cycle") {
			t.Fatalf("expected symlink cycle error, got %v", err)
		}
	}
}

func TestIncludeErrorReportsIncludedFileAndLine(t *testing.T) {
	dir := t.TempDir()
	badPath := filepath.Join(dir, "conf.d", "bad.conf")
	writeFile(t, badPath, "server {\n    listen;\n}\n")
	mainPath := filepath.Join(dir, "nginx.conf")
	writeFile(t, mainPath, "http { include conf.d/*.conf; }")

	_, err := LoadFile(mainPath)
	if err == nil {
		t.Fatal("expected error for invalid directive in included file")
	}
	if !strings.Contains(err.Error(), badPath) || !strings.Contains(err.Error(), ":2:") {
		t.Fatalf("error should report included file and line, got: %v", err)
	}
}

func TestLoadBytesResolvesAgainstMainPath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "conf.d", "site.conf"), `
server {
    listen 8080;
    location / { return 200 "from-include"; }
}
`)
	mainPath := filepath.Join(dir, "nginx.conf")
	// Even without mainPath written on disk, LoadBytes anchors includes to dir.
	cfg, err := LoadBytes(mainPath, []byte("http { include conf.d/*.conf; }"))
	if err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}
	if len(cfg.HTTP.Servers) != 1 || cfg.HTTP.Servers[0].Locations[0].ReturnArg != "from-include" {
		t.Fatalf("unexpected cfg: %+v", cfg.HTTP.Servers)
	}
}

func TestLogRotateNginxAndYAMLParity(t *testing.T) {
	nginxSrc := `
log_rotate max_size=20m max_backups=5 max_age=7d;
http {
    server { listen 80; location / { return 200 ok; } }
}
`
	ds, err := Parse(nginxSrc)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := Load(ds)
	if err != nil {
		t.Fatal(err)
	}

	yamlSrc := `
log_rotate:
  max_size: 20m
  max_backups: 5
  max_age: 7d
http:
  servers:
    - listen: [80]
      locations:
        - path: /
          return: {code: 200, body: ok}
`
	yc, err := LoadYAML([]byte(yamlSrc))
	if err != nil {
		t.Fatal(err)
	}

	for name, lr := range map[string]*LogRotate{"nginx": nc.LogRotate, "yaml": yc.LogRotate} {
		if lr == nil || lr.Off {
			t.Fatalf("%s: unexpected nil/off LogRotate: %+v", name, lr)
		}
		if lr.MaxSize == nil || *lr.MaxSize != 20<<20 {
			t.Errorf("%s: MaxSize = %v, want 20MiB", name, lr.MaxSize)
		}
		if lr.MaxBackups == nil || *lr.MaxBackups != 5 {
			t.Errorf("%s: MaxBackups = %v, want 5", name, lr.MaxBackups)
		}
		if lr.MaxAge == nil || *lr.MaxAge != 7*24*time.Hour {
			t.Errorf("%s: MaxAge = %v, want 7d", name, lr.MaxAge)
		}
	}

	// Off mode in both front-ends
	dsOff, _ := Parse("log_rotate off; http { server { listen 80; } }")
	ncOff, err := Load(dsOff)
	if err != nil || ncOff.LogRotate == nil || !ncOff.LogRotate.Off {
		t.Fatalf("nginx log_rotate off: %+v, %v", ncOff, err)
	}
	ycOff, err := LoadYAML([]byte("log_rotate:\n  off: true\nhttp:\n  servers:\n    - listen: [80]\n"))
	if err != nil || ycOff.LogRotate == nil || !ycOff.LogRotate.Off {
		t.Fatalf("yaml log_rotate off: %+v, %v", ycOff, err)
	}

	// looksLikeYAML detects top-level log_rotate: and ui:
	if !looksLikeYAML([]byte("log_rotate:\n  off: true\nhttp:\n  servers: []\n")) {
		t.Error("looksLikeYAML should detect log_rotate:")
	}
	if !looksLikeYAML([]byte("ui:\n  listen: 127.0.0.1:8899\nhttp:\n  servers: []\n")) {
		t.Error("looksLikeYAML should detect ui:")
	}
}

func TestIncludeNestedScopesDiamondAndStream(t *testing.T) {
	dir := t.TempDir()

	// 3-level nested include: main -> sites/site.conf -> common/loc.conf -> common/headers.conf
	// Relative paths inside nested files must resolve against main config's directory (nginx conf_prefix).
	writeFile(t, filepath.Join(dir, "common", "headers.conf"), `
add_header X-Depth "3";
`)
	writeFile(t, filepath.Join(dir, "common", "loc.conf"), `
location /nested {
    include common/headers.conf;
    return 200 "ok";
}
`)
	writeFile(t, filepath.Join(dir, "sites", "site.conf"), `
server {
    listen 18080;
    include common/loc.conf;
}
`)
	// Diamond include: both branch_a and branch_b include common/shared_hdr.conf (must NOT be flagged as a cycle).
	writeFile(t, filepath.Join(dir, "common", "shared_hdr.conf"), `
add_header X-Shared "yes";
`)
	writeFile(t, filepath.Join(dir, "sites", "branch_a.conf"), `
location /a {
    include common/shared_hdr.conf;
    return 200 "a";
}
`)
	writeFile(t, filepath.Join(dir, "sites", "branch_b.conf"), `
location /b {
    include common/shared_hdr.conf;
    return 200 "b";
}
`)
	// Stream upstream + server included inside stream block.
	writeFile(t, filepath.Join(dir, "stream.d", "up.conf"), `
server 127.0.0.1:5432;
`)
	writeFile(t, filepath.Join(dir, "stream.d", "srv.conf"), `
server {
    listen 15433;
    proxy_pass db_pool;
}
`)

	mainPath := filepath.Join(dir, "nginx.conf")
	writeFile(t, mainPath, `
http {
    include nonexistent_dir/*.conf;
    include sites/site?.conf;
    include sites/site.conf;
    server {
        listen 18081;
        include sites/branch_a.conf;
        include sites/branch_b.conf;
    }
}
stream {
    upstream db_pool {
        include stream.d/up.conf;
    }
    include stream.d/srv.conf;
}
`)

	cfg, err := LoadFile(mainPath)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if len(cfg.HTTP.Servers) != 2 {
		t.Fatalf("servers len = %d, want 2", len(cfg.HTTP.Servers))
	}
	if len(cfg.HTTP.Servers[0].Locations) != 1 || len(cfg.HTTP.Servers[0].Locations[0].AddHeaders) != 1 {
		t.Fatalf("3-level nested include headers missing: %+v", cfg.HTTP.Servers[0].Locations)
	}
	if len(cfg.HTTP.Servers[1].Locations) != 2 {
		t.Fatalf("diamond include locations = %d, want 2", len(cfg.HTTP.Servers[1].Locations))
	}
	if cfg.Stream == nil || cfg.Stream.Upstreams["db_pool"] == nil || len(cfg.Stream.Upstreams["db_pool"].Servers) != 1 || len(cfg.Stream.Servers) != 1 {
		t.Fatalf("stream nested include failed: %+v", cfg.Stream)
	}
	// Includes should be deduplicated (common/shared_hdr.conf included twice -> listed once) and sorted.
	seen := map[string]bool{}
	for i, p := range cfg.Includes {
		if seen[p] {
			t.Errorf("duplicate entry in cfg.Includes: %s", p)
		}
		seen[p] = true
		if i > 0 && cfg.Includes[i-1] > p {
			t.Errorf("cfg.Includes not sorted: %v", cfg.Includes)
		}
	}
	if len(cfg.Includes) != 8 {
		t.Errorf("cfg.Includes len = %d (%v), want 8 unique files", len(cfg.Includes), cfg.Includes)
	}
}

func TestIncludeCyclesDepthAndEdgeErrors(t *testing.T) {
	t.Run("3-hop cycle not involving main", func(t *testing.T) {
		dir := t.TempDir()
		mainC := filepath.Join(dir, "main.conf")
		writeFile(t, mainC, "http { include a.conf; }")
		writeFile(t, filepath.Join(dir, "a.conf"), "include b.conf;")
		writeFile(t, filepath.Join(dir, "b.conf"), "include c.conf;")
		writeFile(t, filepath.Join(dir, "c.conf"), "include b.conf;")

		_, err := LoadFile(mainC)
		if err == nil || !strings.Contains(err.Error(), "include cycle") {
			t.Fatalf("expected 3-hop cycle error, got %v", err)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("symlink directory cycle", func(t *testing.T) {
			dir := t.TempDir()
			sub := filepath.Join(dir, "sub")
			writeFile(t, filepath.Join(sub, "a.conf"), "include linkdir/a.conf;")
			if err := os.Symlink(sub, filepath.Join(dir, "linkdir")); err != nil {
				t.Fatal(err)
			}
			mainC := filepath.Join(dir, "main.conf")
			writeFile(t, mainC, "http { include sub/a.conf; }")

			_, err := LoadFile(mainC)
			if err == nil || !strings.Contains(err.Error(), "include cycle") {
				t.Fatalf("expected symlink dir cycle error, got %v", err)
			}
		})
	}

	t.Run("depth limit exceeded", func(t *testing.T) {
		dir := t.TempDir()
		// main (depth 1) -> f01 -> ... -> f32 (exceeds maxIncludeDepth=32).
		writeFile(t, filepath.Join(dir, "main.conf"), "http { include f01.conf; }")
		for i := 1; i <= maxIncludeDepth+1; i++ {
			name := filepath.Join(dir, "f"+string(rune('0'+i/10))+string(rune('0'+i%10))+".conf")
			if i <= maxIncludeDepth {
				next := "f" + string(rune('0'+(i+1)/10)) + string(rune('0'+(i+1)%10)) + ".conf"
				writeFile(t, name, "include "+next+";")
			} else {
				writeFile(t, name, "server { listen 80; }")
			}
		}
		_, err := LoadFile(filepath.Join(dir, "main.conf"))
		if err == nil || !strings.Contains(err.Error(), "nesting exceeds limit") {
			t.Fatalf("expected depth limit error, got %v", err)
		}
	})

	t.Run("syntax and arg validation errors", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "adir"), 0755); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name    string
			content string
			want    string
		}{
			{"zero args", "http { include; }", "needs exactly one"},
			{"two args", "http { include a.conf b.conf; }", "needs exactly one"},
			{"block form", "http { include a.conf { } }", "needs exactly one"},
			{"bad glob", "http { include conf.d/[bad.conf; }", "invalid glob"},
			{"literal dir", "http { include adir; }", "adir"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := LoadBytes(filepath.Join(dir, "main.conf"), []byte(tc.content))
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want substring %q", err, tc.want)
				}
			})
		}
	})

	t.Run("direct Load warns on top-level include", func(t *testing.T) {
		ds, err := Parse("include foo.conf; http { server { listen 80; } }")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(ds)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Warnings) == 0 || !strings.Contains(cfg.Warnings[0], "requires loading from a file path") {
			t.Fatalf("expected warning for unexpanded include, got %v", cfg.Warnings)
		}
	})
}

func TestIncludeErrorAndWarningLocations(t *testing.T) {
	t.Run("syntax error in included file reports file and line", func(t *testing.T) {
		dir := t.TempDir()
		badSyntax := filepath.Join(dir, "conf.d", "syntax.conf")
		writeFile(t, badSyntax, "server {\n    listen 80;\n    return 200 ok\n}\n")
		mainPath := filepath.Join(dir, "nginx.conf")
		writeFile(t, mainPath, "http { include conf.d/syntax.conf; }")

		_, err := LoadFile(mainPath)
		if err == nil || !strings.Contains(err.Error(), badSyntax) || !strings.Contains(err.Error(), "line 4") {
			t.Fatalf("expected included file and line 4 in syntax error, got: %v", err)
		}
	})

	t.Run("missing literal include inside child reports child file and line", func(t *testing.T) {
		dir := t.TempDir()
		childPath := filepath.Join(dir, "conf.d", "child.conf")
		writeFile(t, childPath, "server {\n    listen 80;\n    include missing_leaf.conf;\n}\n")
		mainPath := filepath.Join(dir, "nginx.conf")
		writeFile(t, mainPath, "http { include conf.d/child.conf; }")

		_, err := LoadFile(mainPath)
		if err == nil || !strings.Contains(err.Error(), childPath) || !strings.Contains(err.Error(), ":3:") {
			t.Fatalf("expected child file and line 3, got: %v", err)
		}
	})

	t.Run("unknown directive warning in included file reports file and line", func(t *testing.T) {
		dir := t.TempDir()
		warnPath := filepath.Join(dir, "conf.d", "warn.conf")
		writeFile(t, warnPath, "server {\n    listen 80;\n    totally_unknown_directive 123;\n}\n")
		mainPath := filepath.Join(dir, "nginx.conf")
		writeFile(t, mainPath, "http { include conf.d/warn.conf; }")

		cfg, err := LoadFile(mainPath)
		if err != nil {
			t.Fatalf("LoadFile failed: %v", err)
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], warnPath+":3:") {
			t.Fatalf("warnings = %v, want %s:3:", cfg.Warnings, warnPath)
		}
	})
}

func TestLogRotateZeroPartialAndErrorsParity(t *testing.T) {
	// Zero values (disable size / unlimited backups / unlimited age) match across nginx and YAML.
	ncZero, err := LoadBytes("test.conf", []byte(`
log_rotate max_size=0 max_backups=0 max_age=0;
http { server { listen 80; } }
`))
	if err != nil {
		t.Fatalf("nginx zero log_rotate failed: %v", err)
	}
	ycZero, err := LoadYAML([]byte(`
log_rotate:
  max_size: 0
  max_backups: 0
  max_age: 0
http:
  servers:
    - listen: [80]
`))
	if err != nil {
		t.Fatalf("yaml zero log_rotate failed: %v", err)
	}
	for name, lr := range map[string]*LogRotate{"nginx": ncZero.LogRotate, "yaml": ycZero.LogRotate} {
		if lr == nil || lr.Off {
			t.Fatalf("%s: unexpected LogRotate %+v", name, lr)
		}
		if lr.MaxSize == nil || *lr.MaxSize != 0 {
			t.Errorf("%s: MaxSize = %v, want 0", name, lr.MaxSize)
		}
		if lr.MaxBackups == nil || *lr.MaxBackups != 0 {
			t.Errorf("%s: MaxBackups = %v, want 0", name, lr.MaxBackups)
		}
		if lr.MaxAge == nil || *lr.MaxAge != 0 {
			t.Errorf("%s: MaxAge = %v, want 0", name, lr.MaxAge)
		}
	}

	// Partial override: only max_size set; MaxBackups and MaxAge remain nil (inherit defaults).
	ncPart, err := LoadBytes("test.conf", []byte(`
log_rotate max_size=512k;
http { server { listen 80; } }
`))
	if err != nil {
		t.Fatal(err)
	}
	ycPart, err := LoadYAML([]byte(`
log_rotate:
  max_size: 512k
http:
  servers:
    - listen: [80]
`))
	if err != nil {
		t.Fatal(err)
	}
	for name, lr := range map[string]*LogRotate{"nginx": ncPart.LogRotate, "yaml": ycPart.LogRotate} {
		if lr == nil || lr.MaxSize == nil || *lr.MaxSize != 512<<10 || lr.MaxBackups != nil || lr.MaxAge != nil {
			t.Errorf("%s partial override mismatch: %+v", name, lr)
		}
	}

	// Invalid nginx log_rotate cases.
	nginxBad := []string{
		`log_rotate; http { server { listen 80; } }`,
		`log_rotate off max_size=1m; http { server { listen 80; } }`,
		`log_rotate max_size=abc; http { server { listen 80; } }`,
		`log_rotate max_backups=-1; http { server { listen 80; } }`,
		`log_rotate max_age=forever; http { server { listen 80; } }`,
		`log_rotate bogus=1; http { server { listen 80; } }`,
	}
	for _, src := range nginxBad {
		if _, err := LoadBytes("bad.conf", []byte(src)); err == nil {
			t.Errorf("expected nginx error for %q, got nil", src)
		}
	}

	// Block forms of log_rotate must be rejected rather than silently ignoring the block.
	for _, src := range []string{
		`log_rotate { } http { server { listen 80; } }`,
		`log_rotate off { } http { server { listen 80; } }`,
		`log_rotate max_size=10m { } http { server { listen 80; } }`,
		`log_rotate max_size=10m { max_backups 5; } http { server { listen 80; } }`,
	} {
		_, err := LoadBytes("bad.conf", []byte(src))
		if err == nil || !strings.Contains(err.Error(), "does not take a block") {
			t.Errorf("for %q: got err=%v, want 'does not take a block'", src, err)
		}
	}

	// Invalid YAML log_rotate cases.
	yamlBad := []string{
		"log_rotate:\n  max_size: abc\nhttp:\n  servers:\n    - listen: [80]\n",
		"log_rotate:\n  max_backups: -1\nhttp:\n  servers:\n    - listen: [80]\n",
		"log_rotate:\n  max_age: bad\nhttp:\n  servers:\n    - listen: [80]\n",
		"log_rotate:\n  unknown_key: 1\nhttp:\n  servers:\n    - listen: [80]\n",
	}
	for _, src := range yamlBad {
		if _, err := LoadYAML([]byte(src)); err == nil {
			t.Errorf("expected YAML error for %q, got nil", src)
		}
	}
}

func TestIncludeBaseDirWithGlobMetachars(t *testing.T) {
	subDirs := []string{
		"crest[1]",
		filepath.Join("[prod]", "crest"),
		"crest-[draft",
	}
	if runtime.GOOS != "windows" {
		subDirs = append(subDirs, `crest-*?`, `crest-\dir`)
	}

	for _, rel := range subDirs {
		rel := rel
		t.Run(rel, func(t *testing.T) {
			base := filepath.Join(t.TempDir(), rel)
			if err := os.MkdirAll(filepath.Join(base, "empty_dir"), 0755); err != nil {
				t.Fatalf("MkdirAll(%q): %v", base, err)
			}

			writeFile(t, filepath.Join(base, "mime.types"), `
types {
    text/html html;
}
`)
			writeFile(t, filepath.Join(base, "snippets", "proxy_params"), `
add_header X-From-Literal "yes";
`)
			writeFile(t, filepath.Join(base, "conf.d", "01-a.conf"), `
server {
    listen 18081;
    server_name a.example.com;
    location / {
        include snippets/proxy_params;
        return 200 "a";
    }
}
`)
			writeFile(t, filepath.Join(base, "conf.d", "02-b.conf"), `
server {
    listen 18082;
    server_name b.example.com;
    location / {
        return 200 "b";
    }
}
`)
			mainPath := filepath.Join(base, "nginx.conf")
			writeFile(t, mainPath, `
http {
    include mime.types;
    include empty_dir/*.conf;
    include nonexistent_dir/*.conf;
    include conf.d/*.conf;
}
`)

			cfg, err := LoadFile(mainPath)
			if err != nil {
				t.Fatalf("LoadFile(%q) failed: %v", mainPath, err)
			}
			if cfg.HTTP == nil || len(cfg.HTTP.Servers) != 2 {
				t.Fatalf("servers = %+v, want 2 servers from conf.d/*.conf", cfg.HTTP)
			}
			if got := cfg.HTTP.Servers[0].Locations[0].AddHeaders; len(got) != 1 || got[0].Name != "X-From-Literal" {
				t.Fatalf("literal nested include lost: %+v", got)
			}
			if len(cfg.Includes) != 4 {
				t.Fatalf("Includes len = %d (%v), want 4", len(cfg.Includes), cfg.Includes)
			}
			for _, inc := range cfg.Includes {
				if strings.Contains(inc, "[[]") || strings.Contains(inc, "[*]") || strings.Contains(inc, "[?]") {
					t.Errorf("escaped pattern leaked into cfg.Includes: %q", inc)
				}
			}

			// Missing literal include must return a file error (neither silently skipped nor "invalid glob").
			_, err = LoadBytes(mainPath, []byte(`
http {
    include missing-literal.conf;
    server { listen 80; }
}
`))
			if err == nil {
				t.Fatal("missing literal include was silently ignored")
			}
			if !strings.Contains(err.Error(), "missing-literal.conf") || strings.Contains(err.Error(), "invalid glob") {
				t.Fatalf("unexpected error for missing literal include: %v", err)
			}

			// Malformed user glob pattern must still report invalid glob.
			_, err = LoadBytes(mainPath, []byte(`
http {
    include conf.d/[unclosed.conf;
    server { listen 80; }
}
`))
			if err == nil || !strings.Contains(err.Error(), "invalid glob") {
				t.Fatalf("expected invalid glob error, got: %v", err)
			}
		})
	}

	// Cross-OS unit check for escapeGlobMetaForOS (verifies Windows backslash preservation on non-Windows hosts too).
	escapeCases := []struct {
		in, goos, want string
	}{
		{`C:\Users\foo\Downloads\crest[1]`, "windows", `C:\Users\foo\Downloads\crest[[]1]`},
		{`D:\[prod]\crest-[draft`, "windows", `D:\[[]prod]\crest-[[]draft`},
		{`/opt/crest-[v1.4]/a*b?c\d`, "linux", `/opt/crest-[[]v1.4]/a[*]b[?]c\\d`},
	}
	for _, tc := range escapeCases {
		if got := escapeGlobMetaForOS(tc.in, tc.goos); got != tc.want {
			t.Errorf("escapeGlobMetaForOS(%q, %q) = %q, want %q", tc.in, tc.goos, got, tc.want)
		}
	}
}
