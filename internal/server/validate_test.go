package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crest/internal/config"
	"crest/internal/logging"
)

func TestValidateNoFilesystemSideEffects(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "should-not-exist-logs")
	cacheDir := filepath.Join(dir, "should-not-exist-cache")

	confPath := filepath.Join(dir, "crest.conf")
	src := `
http {
    error_log should-not-exist-logs/err.log warn;
    access_log should-not-exist-logs/acc.log combined;
    proxy_cache_path should-not-exist-cache keys_zone=api:1m;
    limit_req_zone $remote_addr zone=rl:1m rate=10r/s;
    limit_conn_zone $remote_addr zone=cl:1m;
    server {
        listen 127.0.0.1:18080;
        access_log should-not-exist-logs/site.log combined;
        location /api/ {
            limit_req zone=rl burst=5;
            limit_conn cl 5;
            proxy_cache api;
            proxy_pass http://127.0.0.1:19999;
        }
    }
}
`
	if err := os.WriteFile(confPath, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("Validate failed on valid config: %v", err)
	}
	if _, err := os.Stat(logDir); !os.IsNotExist(err) {
		t.Errorf("Validate created log directory %s", logDir)
	}
	if _, err := os.Stat(cacheDir); !os.IsNotExist(err) {
		t.Errorf("Validate created cache directory %s", cacheDir)
	}
}

func TestValidateCatchesBuildTimeErrors(t *testing.T) {
	dir := t.TempDir()
	existingDir := filepath.Join(dir, "adir")
	if err := os.MkdirAll(existingDir, 0755); err != nil {
		t.Fatal(err)
	}
	existingFile := filepath.Join(dir, "afile")
	if err := os.WriteFile(existingFile, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		conf    string
		wantErr string
	}{
		{
			name:    "invalid location regex",
			conf:    `http { server { listen 80; location ~ "[unclosed" { return 200 ok; } } }`,
			wantErr: "invalid regex",
		},
		{
			name:    "invalid rewrite regex",
			conf:    `http { server { listen 80; rewrite "[bad" /x last; } }`,
			wantErr: "rewrite",
		},
		{
			name:    "invalid server_name regex",
			conf:    `http { server { listen 80; server_name ~[bad; } }`,
			wantErr: "server_name regex",
		},
		{
			name:    "invalid map regex",
			conf:    `http { map $host $dst { ~[bad 1; } server { listen 80; } }`,
			wantErr: "invalid regex",
		},
		{
			name:    "unknown limit_req zone",
			conf:    `http { server { listen 80; location / { limit_req zone=missing; return 200 ok; } } }`,
			wantErr: "unknown limit_req zone",
		},
		{
			name:    "unknown limit_conn zone",
			conf:    `http { server { listen 80; location / { limit_conn missing 2; return 200 ok; } } }`,
			wantErr: "unknown limit_conn zone",
		},
		{
			name:    "unknown proxy_cache zone",
			conf:    `http { server { listen 80; location / { proxy_cache missing; proxy_pass http://127.0.0.1:9000; } } }`,
			wantErr: "unknown proxy_cache zone",
		},
		{
			name:    "unknown log_format",
			conf:    `http { access_log stdout nope; server { listen 80; } }`,
			wantErr: "unknown log_format",
		},
		{
			name:    "invalid allow CIDR",
			conf:    `http { server { listen 80; allow not-an-ip; } }`,
			wantErr: "invalid address",
		},
		{
			name:    "missing auth user file",
			conf:    `http { server { listen 80; auth_basic "Admin"; auth_basic_user_file nope.htpasswd; } }`,
			wantErr: "auth_basic_user_file",
		},
		{
			name:    "ssl listen without cert",
			conf:    `http { server { listen 443 ssl; } }`,
			wantErr: "no ssl_certificate",
		},
		{
			name:    "plain and certless ssl listen on same port",
			conf:    `http { server { listen 8443; } server { listen 8443 ssl; } }`,
			wantErr: "no ssl_certificate",
		},
		{
			name:    "duplicate exact location",
			conf:    `http { server { listen 80; location = /a { return 200 1; } location = /a { return 200 2; } } }`,
			wantErr: "duplicate location",
		},
		{
			name:    "duplicate listen across http and stream",
			conf:    `http { server { listen 18080; } } stream { server { listen 18080; proxy_pass 127.0.0.1:9000; } }`,
			wantErr: "more than one server",
		},
		{
			name:    "invalid stream proxy_pass",
			conf:    `stream { server { listen 18080; proxy_pass unknown_pool; } }`,
			wantErr: "neither an upstream nor host:port",
		},
		{
			name:    "access_log is a directory",
			conf:    `http { access_log adir combined; server { listen 80; } }`,
			wantErr: "is a directory",
		},
		{
			name:    "proxy_cache_path is a file",
			conf:    `http { proxy_cache_path afile keys_zone=c:1m; server { listen 80; } }`,
			wantErr: "not a directory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(tc.conf))
			if err != nil {
				t.Fatalf("expected parse/load to succeed for build-time test, got: %v", err)
			}
			err = Validate(cfg)
			if err == nil {
				t.Fatalf("expected Validate error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestIncludeServesHTTPRequestsEndToEnd(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "conf.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "snippets"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "snippets", "headers.conf"), []byte(`
add_header X-From-Include yes;
`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "conf.d", "app.conf"), []byte(`
server {
    listen 8080;
    server_name app.test;
    location /hello {
        include snippets/headers.conf;
        return 200 "hello-from-include";
    }
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(mainPath, []byte(`
http {
    access_log off;
    error_log stderr crit;
    include conf.d/*.conf;
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	req := httptest.NewRequest(http.MethodGet, "http://app.test/hello", nil)
	rec := httptest.NewRecorder()
	inst.Addrs[0].ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello-from-include" {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-From-Include"); got != "yes" {
		t.Fatalf("X-From-Include = %q, want yes", got)
	}
}

func TestValidateNoPortSideEffects(t *testing.T) {
	// Occupy both a real TCP port and a real UDP port; Validate must NOT try to bind them.
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	dir := t.TempDir()
	src := `
http {
    error_log nope-logs/err.log warn;
    access_log nope-logs/acc.log combined;
    proxy_cache_path nope-cache keys_zone=c:1m;
    server {
        listen ` + tcpLn.Addr().String() + `;
        location / { return 200 ok; }
    }
}
stream {
    server {
        listen ` + udpConn.LocalAddr().String() + ` udp;
        proxy_pass 127.0.0.1:19999;
    }
}
`
	cfg, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("Validate failed when listen ports are already occupied (should be dry-run): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "nope-logs")); !os.IsNotExist(err) {
		t.Errorf("Validate created log directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "nope-cache")); !os.IsNotExist(err) {
		t.Errorf("Validate created cache directory")
	}
}

func TestValidateAdditionalBuildErrors(t *testing.T) {
	dir := t.TempDir()
	existingDir := filepath.Join(dir, "adir")
	if err := os.MkdirAll(existingDir, 0755); err != nil {
		t.Fatal(err)
	}
	badCert := filepath.Join(dir, "bad.crt")
	badKey := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(badCert, []byte("not a cert"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badKey, []byte("not a key"), 0600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		conf    string
		wantErr string
	}{
		{
			name:    "error_log is a directory",
			conf:    `http { error_log adir warn; server { listen 80; } }`,
			wantErr: "is a directory",
		},
		{
			name:    "server access_log is a directory",
			conf:    `http { access_log off; server { listen 80; access_log adir combined; } }`,
			wantErr: "is a directory",
		},
		{
			name:    "server unknown log_format",
			conf:    `http { access_log off; server { listen 80; access_log stdout nope_fmt; } }`,
			wantErr: "unknown log_format",
		},
		{
			name:    "invalid ssl cert/key pair",
			conf:    `http { server { listen 443 ssl; ssl_certificate bad.crt; ssl_certificate_key bad.key; } }`,
			wantErr: "loading ssl certificate",
		},
		{
			name:    "missing ssl_certificate_key",
			conf:    `http { server { listen 443 ssl; ssl_certificate bad.crt; } }`,
			wantErr: "both ssl_certificate and ssl_certificate_key",
		},
		{
			name:    "invalid valid_referers regex",
			conf:    `http { server { listen 80; location / { valid_referers ~[bad; return 200 ok; } } }`,
			wantErr: "valid_referers",
		},
		{
			name:    "duplicate stream listen address",
			conf:    `stream { server { listen 18080; proxy_pass 127.0.0.1:9000; } server { listen 18080; proxy_pass 127.0.0.1:9001; } }`,
			wantErr: "more than one server",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(tc.conf))
			if err != nil {
				t.Fatalf("LoadBytes failed: %v", err)
			}
			err = Validate(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolveLogRotateAndServerWiring(t *testing.T) {
	// nil -> built-in defaults
	def := ResolveLogRotate(nil)
	if def != logging.DefaultRotateOptions() {
		t.Fatalf("ResolveLogRotate(nil) = %+v, want %+v", def, logging.DefaultRotateOptions())
	}

	// Off -> all zero
	off := ResolveLogRotate(&config.LogRotate{Off: true})
	if off != (logging.RotateOptions{}) {
		t.Fatalf("ResolveLogRotate(Off) = %+v, want zero", off)
	}

	// Partial override keeps other defaults intact
	sz := int64(1024)
	part := ResolveLogRotate(&config.LogRotate{MaxSize: &sz})
	if part.MaxSize != 1024 || part.MaxBackups != logging.DefaultMaxBackups || part.MaxAge != logging.DefaultMaxAge {
		t.Fatalf("ResolveLogRotate(partial) = %+v", part)
	}

	// Explicit zeros disable individual limits
	zeroSize := int64(0)
	zeroBak := 0
	zeroAge := time.Duration(0)
	z := ResolveLogRotate(&config.LogRotate{MaxSize: &zeroSize, MaxBackups: &zeroBak, MaxAge: &zeroAge})
	if z.MaxSize != 0 || z.MaxBackups != 0 || z.MaxAge != 0 {
		t.Fatalf("ResolveLogRotate(zeros) = %+v", z)
	}

	// End-to-end YAML config with log_rotate triggers actual file rotation on access_log.
	dir := t.TempDir()
	yamlCfg := `
log_rotate:
  max_size: 40
  max_backups: 2
http:
  access_log:
    path: logs/acc.log
    format: combined
  servers:
    - listen: [18080]
      locations:
        - path: /
          return: {code: 200, body: ok}
`
	cfg, err := config.LoadBytes(filepath.Join(dir, "crest.yml"), []byte(yamlCfg))
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	for i := 0; i < 6; i++ {
		rec := httptest.NewRecorder()
		inst.Addrs[0].ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.test/rot", nil))
	}
	entries, err := os.ReadDir(filepath.Join(dir, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	var rotated int
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "acc-") && strings.HasSuffix(e.Name(), ".log") {
			rotated++
		}
	}
	if rotated == 0 || rotated > 2 {
		t.Fatalf("expected 1..2 rotated access logs via YAML log_rotate, got %d (entries: %v)", rotated, entries)
	}
}

func TestNewReplacingFailureKeepsPrevCacheAlive(t *testing.T) {
	dir := t.TempDir()
	goodConf := `
http {
    access_log off;
    error_log stderr crit;
    proxy_cache_path cache_shared keys_zone=shared:1m;
    server {
        listen 127.0.0.1:18080;
        location / {
            proxy_cache shared;
            proxy_pass http://127.0.0.1:19999;
        }
    }
}
`
	cfg1, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(goodConf))
	if err != nil {
		t.Fatal(err)
	}
	inst1, err := New(cfg1)
	if err != nil {
		t.Fatal(err)
	}
	defer inst1.Shutdown(nil)

	// New config borrows the same cache zone, then fails later on invalid regex.
	badConf := `
http {
    access_log logs/new_acc.log combined;
    error_log logs/new_err.log warn;
    proxy_cache_path cache_shared keys_zone=shared:1m;
    server {
        listen 127.0.0.1:18080;
        location ~ "[unclosed" { return 200 bad; }
    }
}
`
	cfg2, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(badConf))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewReplacing(cfg2, Options{}, inst1); err == nil {
		t.Fatal("expected NewReplacing to fail on invalid regex")
	}

	// inst1's borrowed cache must still be usable (not closed by failed NewReplacing cleanup).
	if inst1.caches["shared"] == nil {
		t.Fatal("inst1 cache disappeared")
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.test/k", nil)
	inst1.caches["shared"].Put("k", nil, req, 200, http.Header{"X-T": []string{"1"}}, []byte("hello"), time.Minute)
	rec := httptest.NewRecorder()
	if !inst1.caches["shared"].Serve(rec, req, "k") || rec.Body.String() != "hello" {
		t.Fatalf("inst1 cache should still serve after failed NewReplacing: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestValidateDualProtocolPlainAndSSL(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "dual", "secure.test")
	crtSlash := filepath.ToSlash(crt)
	keySlash := filepath.ToSlash(key)

	cases := []struct {
		name string
		ext  string
		src  string
	}{
		{
			name: "certless plain server and certified ssl server share port",
			ext:  ".conf",
			src: `http {
				server {
					listen 8443;
					server_name plain.test;
					location / { return 200 plain; }
				}
				server {
					listen 0.0.0.0:8443 ssl;
					server_name secure.test;
					ssl_certificate "` + crtSlash + `";
					ssl_certificate_key "` + keySlash + `";
					location / { return 200 ssl; }
				}
			}`,
		},
		{
			name: "single server plain and ssl on same port nginx",
			ext:  ".conf",
			src: `http {
				server {
					listen 55236;
					listen 0.0.0.0:55236 ssl;
					ssl_certificate "` + crtSlash + `";
					ssl_certificate_key "` + keySlash + `";
					location / { return 200 "$scheme"; }
				}
			}`,
		},
		{
			name: "single server plain and ssl on same port yaml",
			ext:  ".yml",
			src: `
http:
  servers:
    - listen: [55236, "0.0.0.0:55236 ssl"]
      ssl_certificate: "` + crtSlash + `"
      ssl_certificate_key: "` + keySlash + `"
      locations:
        - path: /
          return: {code: 200, body: "$scheme"}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.LoadBytes(filepath.Join(dir, "crest"+tc.ext), []byte(tc.src))
			if err != nil {
				t.Fatalf("LoadBytes failed: %v", err)
			}
			if err := Validate(cfg); err != nil {
				t.Fatalf("Validate failed: %v", err)
			}
		})
	}
}
