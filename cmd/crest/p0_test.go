package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"crest/internal/config"
	"crest/internal/logging"
	"crest/internal/server"
)

func TestSaveConfigAtomicallyBackupsAndMode(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "crest.yml")
	if err := os.WriteFile(conf, []byte("v0"), 0600); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	for i := 1; i <= 5; i++ {
		bak, err := saveConfigAtomicallyAt(conf, []byte(strings.Repeat("x", i)), base.Add(time.Duration(i)*time.Second), 3)
		if err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
		if !strings.HasPrefix(bak, "crest.yml.bak.") {
			t.Fatalf("unexpected backup name: %q", bak)
		}
	}

	got, err := os.ReadFile(conf)
	if err != nil || string(got) != "xxxxx" {
		t.Fatalf("saved content = %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(conf)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0600 {
			t.Errorf("mode = %o, want 0600", fi.Mode().Perm())
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var baks []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".crest-tmp-") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
		if strings.HasPrefix(e.Name(), "crest.yml.bak.") {
			baks = append(baks, e.Name())
		}
	}
	if len(baks) != 3 {
		t.Fatalf("backup count = %d (%v), want 3", len(baks), baks)
	}
	// Newest backup should hold the pre-5th-save content ("xxxx").
	newest, err := os.ReadFile(filepath.Join(dir, baks[len(baks)-1]))
	if err != nil || string(newest) != "xxxx" {
		t.Fatalf("newest backup content = %q, %v; want %q", newest, err, "xxxx")
	}
}

func TestAPIConfigSameDirValidationAndBuildChecks(t *testing.T) {
	dir := t.TempDir()
	// Included site snippet + htpasswd file in same dir
	if err := os.MkdirAll(filepath.Join(dir, "conf.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "conf.d", "extra.conf"), []byte(`
server {
    listen 127.0.0.1:18091;
    location / { return 200 "included"; }
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "htpasswd"), []byte("admin:secret\n"), 0600); err != nil {
		t.Fatal(err)
	}

	confPath := filepath.Join(dir, "crest.conf")
	initial := `
http {
    access_log off;
    error_log stderr crit;
    include conf.d/*.conf;
    server {
        listen 127.0.0.1:18090;
        auth_basic "Area";
        auth_basic_user_file htpasswd;
        location / { return 200 "v1"; }
    }
}
`
	if err := os.WriteFile(confPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := server.NewWithOptions(cfg, server.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	ru := &runner{confPath: confPath, inst: inst, console: io.Discard}
	token := "tok"
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !tokenOK(r, token) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			h(w, r)
		}
	}
	mux := newControlMux(ru, token, auth)

	// GET /api/config should expose includes list
	req := httptest.NewRequest(http.MethodGet, "http://control.test/api/config", nil)
	req.Header.Set("X-Crest-Token", token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d", rec.Code)
	}
	var gotCfg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &gotCfg); err != nil {
		t.Fatal(err)
	}
	incs, _ := gotCfg["includes"].([]any)
	if len(incs) != 1 {
		t.Fatalf("GET /api/config includes = %#v, want 1", gotCfg["includes"])
	}

	// POST with build-time error (unknown limit_req zone) must be rejected without touching file or creating cache dir
	badBody := `
http {
    proxy_cache_path never-created-cache keys_zone=c:1m;
    server {
        listen 127.0.0.1:18090;
        location / { limit_req zone=does_not_exist; return 200 ok; }
    }
}
`
	req = httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(badBody))
	req.Header.Set("X-Crest-Token", token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown limit_req zone") {
		t.Fatalf("bad config POST = %d %q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "never-created-cache")); !os.IsNotExist(err) {
		t.Errorf("validation created cache dir on disk")
	}

	// POST with bad ui.allow CIDR must also be rejected
	badUI := `
ui:
  allow: [not-a-cidr]
http:
  servers:
    - listen: [18090]
      locations:
        - path: /
          return: {code: 200, body: ok}
`
	req = httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(badUI))
	req.Header.Set("X-Crest-Token", token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ui.allow") {
		t.Fatalf("bad ui.allow POST = %d %q", rec.Code, rec.Body.String())
	}

	// POST valid edit using relative htpasswd + relative include must succeed and create timestamped backup
	updated := strings.Replace(initial, `"v1"`, `"v2"`, 1)
	req = httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(updated))
	req.Header.Set("X-Crest-Token", token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "crest.conf.bak.") {
		t.Fatalf("valid POST = %d %q", rec.Code, rec.Body.String())
	}
	saved, _ := os.ReadFile(confPath)
	if !strings.Contains(string(saved), `"v2"`) {
		t.Fatalf("saved file missing v2: %q", saved)
	}
}

func TestReopenIncludesConsoleLog(t *testing.T) {
	dir := t.TempDir()
	consolePath := filepath.Join(dir, "console.log")
	cf, err := logging.OpenRotatingFile(consolePath, logging.DefaultRotateOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()

	if _, err := cf.Write([]byte("before-reopen\n")); err != nil {
		t.Fatal(err)
	}
	ru := &runner{inst: &server.Instance{}, console: cf, consoleFile: cf}
	token := "tok"
	auth := func(h http.HandlerFunc) http.HandlerFunc { return h }
	mux := newControlMux(ru, token, auth)

	// Close handle before rename for Windows compatibility in test, then trigger /reopen.
	moved := filepath.Join(dir, "console.log.old")
	if err := cf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(consolePath, moved); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://control.test/reopen", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/reopen = %d %q", rec.Code, rec.Body.String())
	}
	if _, err := cf.Write([]byte("after-reopen\n")); err != nil {
		t.Fatal(err)
	}
	oldBytes, _ := os.ReadFile(moved)
	newBytes, _ := os.ReadFile(consolePath)
	if string(oldBytes) != "before-reopen\n" || string(newBytes) != "after-reopen\n" {
		t.Fatalf("console.log reopen mismatch: old=%q new=%q", oldBytes, newBytes)
	}
}

func TestTestConfigFileCLI(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "conf.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "conf.d", "site.conf"), []byte(`
server {
    listen 127.0.0.1:18099;
    location / { return 200 "hi"; }
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "good.conf")
	if err := os.WriteFile(good, []byte(`
http {
    error_log logs-not-created/err.log warn;
    access_log logs-not-created/acc.log combined;
    proxy_cache_path cache-not-created keys_zone=z:1m;
    include conf.d/*.conf;
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if err := testConfigFile(good, &out, &errOut); err != nil {
		t.Fatalf("testConfigFile(good) failed: %v\nstderr: %s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "syntax is ok") || !strings.Contains(out.String(), "test is successful") {
		t.Errorf("unexpected stdout: %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "logs-not-created")); !os.IsNotExist(err) {
		t.Errorf("-t created log dir")
	}
	if _, err := os.Stat(filepath.Join(dir, "cache-not-created")); !os.IsNotExist(err) {
		t.Errorf("-t created cache dir")
	}

	// Syntax OK, but build-time error (invalid regex) must fail -t
	bad := filepath.Join(dir, "bad.conf")
	if err := os.WriteFile(bad, []byte(`
http {
    server {
        listen 127.0.0.1:18099;
        location ~ "[unclosed" { return 200 "nope"; }
    }
}
`), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := testConfigFile(bad, &out, &errOut); err == nil {
		t.Fatal("testConfigFile(bad) should fail on build-time regex error")
	}
	if !strings.Contains(out.String(), "syntax is ok") {
		t.Errorf("expected syntax is ok before build failure, got stdout=%q", out.String())
	}
	if !strings.Contains(errOut.String(), "test failed") {
		t.Errorf("expected test failed on stderr, got %q", errOut.String())
	}
}

func TestTestConfigFileDynamicProxyPass(t *testing.T) {
	for _, c := range []struct {
		url string
		ok  bool
	}{
		{"https://node$1.example.com$2", true}, {"http://$backend", true},
		{"ftp://$1", false}, {"$1.example.com", false}, {"http://$1/%zz", false},
	} {
		for name, conf := range map[string]string{
			"c.conf": "http { server { listen 127.0.0.1:18099; location ~ ^/svc([1-8])(/.*)?$ { proxy_pass " + c.url + "; } } }",
			"c.yml": "http:\n  servers:\n    - listen: [\"127.0.0.1:18099\"]\n      locations:\n" +
				"        - {path: '^/svc([1-8])(/.*)?$', match: regex, proxy_pass: '" + c.url + "'}\n",
		} {
			file := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(file, []byte(conf), 0644); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			if err := testConfigFile(file, &out, &errOut); (err == nil) != c.ok {
				t.Errorf("%s with %s: %v %s", name, c.url, err, errOut.String())
			}
		}
	}
}

func TestTestConfigFileSubFilter(t *testing.T) {
	for _, c := range []struct{ nginx, yaml, want string }{
		{`sub_filter a b; subs_filter '(?<n>x+)' '$n' r;`, `[{from: a, to: b}, {from: '(?<n>x+)', to: $n, regex: true}]`, ""},
		{`sub_filter '(x' b regex;`, `[{from: '(x', to: b, regex: true}]`, "invalid regex"},
		{`sub_filter '' b;`, `[{from: '', to: b}]`, "empty"},
		{`sub_filter a b nocase;`, `[{from: a, to: b, match: nocase}]`, "unknown"},
	} {
		for name, conf := range map[string]string{
			"c.conf": "http { server { listen 127.0.0.1:18099; location / { return 204; " + c.nginx + " } } }",
			"c.yml": "http:\n  servers:\n    - listen: [\"127.0.0.1:18099\"]\n      locations:\n" +
				"        - {path: /, return: {code: 204}, sub_filters: " + c.yaml + "}\n",
		} {
			file := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(file, []byte(conf), 0644); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			err := testConfigFile(file, &out, &errOut)
			msg := fmt.Sprint(err, errOut.String())
			if (err == nil) != (c.want == "") || !strings.Contains(msg, c.want) {
				t.Errorf("%s with %s: %s", name, c.nginx, msg)
			}
		}
	}
}

func makeTestAuth(token string) func(http.HandlerFunc) http.HandlerFunc {
	return func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !tokenOK(r, token) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			h(w, r)
		}
	}
}

func TestAPIConfigOversizeRejectedAndExactLimitAccepted(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "crest.conf")
	initial := "http {\n    access_log off;\n    server { listen 127.0.0.1:18090; location / { return 200 v0; } }\n}\n"
	if err := os.WriteFile(confPath, []byte(initial), 0640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	ru := &runner{confPath: confPath, inst: inst, console: io.Discard}
	mux := newControlMux(ru, "tok", makeTestAuth("tok"))

	// 1 MiB + 1 byte must be rejected with 413 without modifying file or creating backups/temp files.
	oversize := initial + "#" + strings.Repeat("a", maxConfigBodyBytes-len(initial))
	if len(oversize) != maxConfigBodyBytes+1 {
		t.Fatalf("oversize len = %d, want %d", len(oversize), maxConfigBodyBytes+1)
	}
	req := httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(oversize))
	req.Header.Set("X-Crest-Token", "tok")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize POST = %d %q, want 413", rec.Code, rec.Body.String())
	}
	if cur, _ := os.ReadFile(confPath); string(cur) != initial {
		t.Fatalf("oversize POST modified config file")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "crest.conf.bak.") || strings.HasPrefix(e.Name(), ".crest-tmp-") {
			t.Errorf("oversize POST left file behind: %s", e.Name())
		}
	}

	// Exact 1 MiB valid config must succeed and preserve original 0640 mode (and backup mode).
	exact := initial + "#" + strings.Repeat("b", maxConfigBodyBytes-len(initial)-1)
	if len(exact) != maxConfigBodyBytes {
		t.Fatalf("exact len = %d, want %d", len(exact), maxConfigBodyBytes)
	}
	req = httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(exact))
	req.Header.Set("X-Crest-Token", "tok")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("exact 1MB POST = %d %q, want 200", rec.Code, rec.Body.String())
	}
	if cur, _ := os.ReadFile(confPath); len(cur) != maxConfigBodyBytes {
		t.Fatalf("saved len = %d, want %d", len(cur), maxConfigBodyBytes)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(confPath); err != nil || fi.Mode().Perm() != 0640 {
			t.Errorf("config mode = %v (err=%v), want 0640", fi.Mode().Perm(), err)
		}
		entries, _ = os.ReadDir(dir)
		foundBak := false
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "crest.conf.bak.") {
				foundBak = true
				if fi, err := os.Stat(filepath.Join(dir, e.Name())); err != nil || fi.Mode().Perm() != 0640 {
					t.Errorf("backup %s mode = %v (err=%v), want 0640", e.Name(), fi.Mode().Perm(), err)
				}
			}
		}
		if !foundBak {
			t.Error("expected backup file to be created")
		}
	}
}

func TestAPIConfigFailureLeavesDiskUntouchedAndWarningsReturned(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "users.htpasswd"), []byte("u:p\n"), 0600); err != nil {
		t.Fatal(err)
	}
	confPath := filepath.Join(dir, "crest.yml")
	initial := "http:\n  access_log:\n    off: true\n  servers:\n    - listen: [127.0.0.1:18090]\n      locations:\n        - path: /\n          return: {code: 200, body: v1}\n"
	if err := os.WriteFile(confPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	ru := &runner{confPath: confPath, inst: inst, console: io.Discard}
	mux := newControlMux(ru, "tok", makeTestAuth("tok"))

	// Syntax error and build error must not touch confPath or create any backups/dirs.
	badInputs := []string{
		"http: [not valid yaml",
		"http:\n  cache_paths:\n    c: should_not_create\n  servers:\n    - listen: [127.0.0.1:18090]\n      auth_basic:\n        realm: Admin\n        user_file: missing.htpasswd\n",
	}
	for i, bad := range badInputs {
		req := httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(bad))
		req.Header.Set("X-Crest-Token", "tok")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad[%d] status = %d %q, want 400", i, rec.Code, rec.Body.String())
		}
		if got, _ := os.ReadFile(confPath); string(got) != initial {
			t.Fatalf("bad[%d] modified confPath on disk", i)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "crest.yml.bak.") || strings.HasPrefix(e.Name(), ".crest-tmp-") || e.Name() == "should_not_create" {
			t.Errorf("failed validation left unexpected artifact: %s", e.Name())
		}
	}

	// Valid YAML referencing relative auth_basic.user_file in confPath's dir + missing root (warning).
	withWarn := `
log_rotate:
  max_size: 10m
http:
  access_log:
    off: true
  servers:
    - listen: [127.0.0.1:18090]
      root: non_existent_www
      auth_basic:
        realm: Area
        user_file: users.htpasswd
      locations:
        - path: /
          return: {code: 200, body: v2}
`
	req := httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(withWarn))
	req.Header.Set("X-Crest-Token", "tok")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid YAML with warning POST = %d %q, want 200", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "crest.yml.bak.") || !strings.Contains(rec.Body.String(), "non_existent_www") {
		t.Fatalf("expected backup name and missing-root warning in body, got: %q", rec.Body.String())
	}

	// Concurrent valid POSTs under -race must leave a valid file and zero temp files.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				r := httptest.NewRequest(http.MethodPost, "http://control.test/api/config", strings.NewReader(initial))
				r.Header.Set("X-Crest-Token", "tok")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Errorf("concurrent POST = %d %q", w.Code, w.Body.String())
				}
			}
		}()
	}
	wg.Wait()
	entries, _ = os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".crest-tmp-") {
			t.Errorf("leftover temp file after concurrent saves: %s", e.Name())
		}
	}
}

func TestSaveConfigAtomicallyPreservesUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "crest.yml")
	if err := os.WriteFile(conf, []byte("v0"), 0600); err != nil {
		t.Fatal(err)
	}
	unrelated := []string{
		filepath.Join(dir, "crest.yml.bak"),
		filepath.Join(dir, "crest.yml.bak.manual"),
		filepath.Join(dir, "crest.yml.bak.20261203-120000.000-abc"),
	}
	for _, p := range unrelated {
		if err := os.WriteFile(p, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	for i := 1; i <= 4; i++ {
		if _, err := saveConfigAtomicallyAt(conf, []byte("v"), base.Add(time.Duration(i)*time.Second), 2); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range unrelated {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unrelated file %s was pruned: %v", p, err)
		}
	}
}

// TestSaveConfigAtomicallySameMillisecondPruningPreservesLatestBackup verifies
// that multiple saves within the same millisecond (triggering collision suffixes
// -1, -2, ...) do not reuse a pruned lowest suffix and immediately delete the
// backup that was just created.
func TestSaveConfigAtomicallySameMillisecondPruningPreservesLatestBackup(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "crest.yml")
	if err := os.WriteFile(conf, []byte("v0"), 0600); err != nil {
		t.Fatal(err)
	}

	fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	versions := []string{"v1", "v2", "v3", "v4", "v5"}
	var lastBak string
	for _, v := range versions {
		bak, err := saveConfigAtomicallyAt(conf, []byte(v), fixed, 3)
		if err != nil {
			t.Fatalf("save %s: %v", v, err)
		}
		lastBak = bak
	}

	// The backup returned by the final save ("v4") MUST exist on disk and hold "v4".
	gotLast, err := os.ReadFile(filepath.Join(dir, lastBak))
	if err != nil {
		t.Fatalf("returned backup %s does not exist on disk: %v", lastBak, err)
	}
	if string(gotLast) != "v4" {
		t.Fatalf("returned backup %s content = %q, want %q", lastBak, string(gotLast), "v4")
	}

	// The 3 surviving backups must be v2, v3, v4 (the 3 most recent pre-save versions).
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string]bool{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "crest.yml.bak.") {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			contents[string(b)] = true
		}
	}
	for _, want := range []string{"v2", "v3", "v4"} {
		if !contents[want] {
			t.Fatalf("surviving backup contents = %v, missing %q", contents, want)
		}
	}
}

func TestSaveConfigAtomicallySameMillisecondMultiDigitSeqOrdering(t *testing.T) {
	for _, tc := range []struct {
		name     string
		confBase string
		saves    int
		keep     int
	}{
		{name: "keep10_15saves_compares_10_vs_2", confBase: "crest.yml", saves: 15, keep: 10},
		{name: "keep3_15saves_skips_pruned_holes", confBase: "crest.yml", saves: 15, keep: 3},
		{name: "no_extension_keep3_15saves", confBase: "crest", saves: 15, keep: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			conf := filepath.Join(dir, tc.confBase)
			if err := os.WriteFile(conf, []byte("v0"), 0600); err != nil {
				t.Fatal(err)
			}

			fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
			tsStr := fixed.Format(configBackupTimeFmt)
			tsPrefix := tc.confBase + ".bak." + tsStr

			// Non-conforming suffixes (-0, leading zero -01, empty -, extra ext)
			// and sibling config backups must not be parsed as valid backups or pruned.
			invalidBaks := []string{
				tsPrefix + "-0",
				tsPrefix + "-01",
				tsPrefix + "-",
				tsPrefix + ".extra",
			}
			if tc.confBase == "crest" {
				invalidBaks = append(invalidBaks, "crest.yml.bak."+tsStr)
			}
			for _, inv := range invalidBaks {
				if err := os.WriteFile(filepath.Join(dir, inv), []byte("unrelated"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			for i := 1; i <= tc.saves; i++ {
				// Vary sub-millisecond nanoseconds while staying in the same .000 ms.
				now := fixed.Add(time.Duration(i) * 10 * time.Microsecond)
				bak, err := saveConfigAtomicallyAt(conf, []byte(fmt.Sprintf("v%d", i)), now, tc.keep)
				if err != nil {
					t.Fatalf("save %d: %v", i, err)
				}
				wantBak := tsPrefix
				if i > 1 {
					wantBak = fmt.Sprintf("%s-%d", tsPrefix, i-1)
				}
				if bak != wantBak {
					t.Fatalf("save %d: returned backup = %q, want %q", i, bak, wantBak)
				}
				gotBak, err := os.ReadFile(filepath.Join(dir, bak))
				if err != nil {
					t.Fatalf("save %d: returned backup %s missing on disk: %v", i, bak, err)
				}
				wantPrev := fmt.Sprintf("v%d", i-1)
				if string(gotBak) != wantPrev {
					t.Fatalf("save %d: backup %s content = %q, want %q", i, bak, gotBak, wantPrev)
				}
			}

			gotConf, err := os.ReadFile(conf)
			if err != nil || string(gotConf) != fmt.Sprintf("v%d", tc.saves) {
				t.Fatalf("final config = %q, %v; want v%d", gotConf, err, tc.saves)
			}

			for _, inv := range invalidBaks {
				b, err := os.ReadFile(filepath.Join(dir, inv))
				if err != nil || string(b) != "unrelated" {
					t.Fatalf("invalid-suffix file %s disturbed: %q, %v", inv, b, err)
				}
			}

			invalidSet := map[string]bool{}
			for _, inv := range invalidBaks {
				invalidSet[inv] = true
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			gotBackups := map[string]string{}
			for _, e := range entries {
				name := e.Name()
				if name == tc.confBase || invalidSet[name] {
					continue
				}
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				gotBackups[name] = string(b)
			}

			if len(gotBackups) != tc.keep {
				t.Fatalf("surviving backup count = %d (%v), want %d", len(gotBackups), gotBackups, tc.keep)
			}
			firstSurvivingSeq := tc.saves - tc.keep
			for seq := firstSurvivingSeq; seq < tc.saves; seq++ {
				wantName := tsPrefix
				if seq > 0 {
					wantName = fmt.Sprintf("%s-%d", tsPrefix, seq)
				}
				wantBody := fmt.Sprintf("v%d", seq)
				if gotBackups[wantName] != wantBody {
					t.Fatalf("backup %s content = %q (all=%v), want %q", wantName, gotBackups[wantName], gotBackups, wantBody)
				}
			}
		})
	}
}

func TestAPILogsClearPreventsSpuriousRotation(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "log")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}

	rot := logging.RotateOptions{MaxSize: 100, MaxBackups: 3}
	cf, err := logging.OpenRotatingFile(filepath.Join(logDir, "console.log"), rot)
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	console := &lockedMultiWriter{ws: []io.Writer{cf}}

	cfg, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(`
http {
    log_format short "$request $status";
    access_log "" short;
    server {
        listen 127.0.0.1:18090;
        location /ok { return 200 "ok"; }
        location /err { return 500 "fail"; }
    }
}
`))
	if err != nil {
		t.Fatal(err)
	}
	// Clear explicit access_log so server uses LogDir split (success.log / error.log).
	cfg.HTTP.AccessLog = ""
	opts := server.Options{LogDir: logDir, Console: console, LogRotate: &rot}
	inst, err := server.NewWithOptions(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	ru := &runner{inst: inst, opts: opts, console: console, consoleFile: cf}
	mux := newControlMux(ru, "tok", makeTestAuth("tok"))

	// Write ~80 bytes to each of console.log, success.log, error.log (below 100B threshold).
	if _, err := cf.Write([]byte(strings.Repeat("c", 79) + "\n")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/ok/1234567890", nil))
		inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/err/1234567890", nil))
	}
	// Verify no rotation happened before clear.
	if entries, err := os.ReadDir(logDir); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range entries {
			switch e.Name() {
			case "console.log", "success.log", "error.log":
			default:
				t.Fatalf("unexpected pre-clear rotation: %s", e.Name())
			}
		}
	}

	// Clear all three via /api/logs/clear.
	for _, name := range []string{"console", "success", "error"} {
		req := httptest.NewRequest(http.MethodPost, "http://control.test/api/logs/clear?name="+name, nil)
		req.Header.Set("X-Crest-Token", "tok")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("clear %s = %d %q", name, rec.Code, rec.Body.String())
		}
	}

	// Method and name guard checks.
	getReq := httptest.NewRequest(http.MethodGet, "http://control.test/api/logs/clear?name=console", nil)
	getReq.Header.Set("X-Crest-Token", "tok")
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/logs/clear = %d, want 405", getRec.Code)
	}
	badNameReq := httptest.NewRequest(http.MethodPost, "http://control.test/api/logs/clear?name=other", nil)
	badNameReq.Header.Set("X-Crest-Token", "tok")
	badNameRec := httptest.NewRecorder()
	mux.ServeHTTP(badNameRec, badNameReq)
	if badNameRec.Code != http.StatusBadRequest {
		t.Fatalf("bad name /api/logs/clear = %d, want 400", badNameRec.Code)
	}

	// Write ~30 bytes to each: would exceed 100B if the size counter wasn't reset on clear!
	if _, err := cf.Write([]byte("after-clear-console-entry-30b\n")); err != nil {
		t.Fatal(err)
	}
	inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/ok", nil))
	inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/err", nil))

	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch e.Name() {
		case "console.log", "success.log", "error.log":
		default:
			t.Fatalf("spurious rotated backup after /api/logs/clear: %s", e.Name())
		}
	}
	if b, _ := os.ReadFile(filepath.Join(logDir, "console.log")); string(b) != "after-clear-console-entry-30b\n" {
		t.Errorf("console.log = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(logDir, "success.log")); !strings.Contains(string(b), "/ok HTTP/1.1 200") || strings.Contains(string(b), "1234567890") {
		t.Errorf("success.log = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(logDir, "error.log")); !strings.Contains(string(b), "/err HTTP/1.1 500") || strings.Contains(string(b), "1234567890") {
		t.Errorf("error.log = %q", b)
	}
}

func TestReopenAllLogsSimultaneously(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("renaming open log files while held open is unix-specific; basic reopen covered in TestReopenIncludesConsoleLog")
	}
	dir := t.TempDir()
	consolePath := filepath.Join(dir, "console.log")
	accPath := filepath.Join(dir, "access.log")
	errPath := filepath.Join(dir, "error.log")

	cf, err := logging.OpenRotatingFile(consolePath, logging.DefaultRotateOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	console := &lockedMultiWriter{ws: []io.Writer{cf}}

	// Static location with no root triggers a deterministic LevelWarn error_log entry on every request.
	cfg, err := config.LoadBytes(filepath.Join(dir, "crest.conf"), []byte(`
http {
    error_log error.log warn;
    access_log access.log combined;
    server {
        listen 127.0.0.1:18090;
        location / { }
    }
}
`))
	if err != nil {
		t.Fatal(err)
	}
	inst, err := server.NewWithOptions(cfg, server.Options{Console: console})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Shutdown(nil)

	ru := &runner{inst: inst, console: console, consoleFile: cf}
	mux := newControlMux(ru, "tok", makeTestAuth("tok"))

	// Pre-reopen writes to console.log, access.log, and error.log.
	if _, err := console.Write([]byte("console-before\n")); err != nil {
		t.Fatal(err)
	}
	inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/before", nil))

	// Move all three active files aside WITHOUT closing them (real external logrotate flow).
	for _, p := range []string{consolePath, accPath, errPath} {
		if err := os.Rename(p, p+".old"); err != nil {
			t.Fatalf("rename %s: %v", p, err)
		}
	}

	// Single /reopen call must reopen console.log, access.log, and error.log together.
	req := httptest.NewRequest(http.MethodPost, "http://control.test/reopen", nil)
	req.Header.Set("X-Crest-Token", "tok")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/reopen = %d %q", rec.Code, rec.Body.String())
	}

	// Post-reopen writes must land in freshly created files, not the .old files.
	if _, err := console.Write([]byte("console-after\n")); err != nil {
		t.Fatal(err)
	}
	inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/after", nil))

	checkSplit := func(name, p, beforeSub, afterSub string) {
		t.Helper()
		oldB, err := os.ReadFile(p + ".old")
		if err != nil {
			t.Fatalf("%s.old read: %v", name, err)
		}
		newB, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s new read: %v", name, err)
		}
		if !strings.Contains(string(oldB), beforeSub) || strings.Contains(string(oldB), afterSub) {
			t.Errorf("%s.old = %q, want only %q", name, oldB, beforeSub)
		}
		if !strings.Contains(string(newB), afterSub) || strings.Contains(string(newB), beforeSub) {
			t.Errorf("%s new = %q, want only %q", name, newB, afterSub)
		}
	}
	checkSplit("console.log", consolePath, "console-before", "console-after")
	checkSplit("access.log", accPath, "/before", "/after")
	checkSplit("error.log", errPath, "/before", "/after")

	// Concurrent requests + console writes + /reopen must be race-free.
	var wg sync.WaitGroup
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				_, _ = console.Write([]byte("concurrent-console\n"))
				inst.Addrs[0].ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://t/race", nil))
				if i%5 == 0 {
					r := httptest.NewRequest(http.MethodPost, "http://control.test/reopen", nil)
					r.Header.Set("X-Crest-Token", "tok")
					mux.ServeHTTP(httptest.NewRecorder(), r)
				}
			}
		}()
	}
	wg.Wait()
}

func TestReloadUpdatesConsoleLogRotateOptions(t *testing.T) {
	dir := t.TempDir()
	consolePath := filepath.Join(dir, "console.log")
	cf, err := logging.OpenRotatingFile(consolePath, logging.RotateOptions{}) // initially off
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	console := &lockedMultiWriter{ws: []io.Writer{cf}}

	// Pick an unused ephemeral address by binding and releasing briefly.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	confPath := filepath.Join(dir, "crest.conf")
	v1 := "log_rotate off;\nhttp {\n    access_log off;\n    server { listen " + addr + "; location / { return 200 v1; } }\n}\n"
	if err := os.WriteFile(confPath, []byte(v1), 0600); err != nil {
		t.Fatal(err)
	}
	cfg1, err := config.LoadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	inst1, err := server.NewWithOptions(cfg1, server.Options{Console: console})
	if err != nil {
		t.Fatal(err)
	}
	errc := inst1.Start()
	ru := &runner{
		confPath:    confPath,
		inst:        inst1,
		opts:        server.Options{Console: console},
		console:     console,
		consoleFile: cf,
		errs:        make(chan error, 8),
		quit:        make(chan struct{}),
	}
	ru.watch(errc)
	defer func() {
		ru.requestStop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = ru.shutdown(ctx)
	}()

	// Reload with small max_size so consoleFile rotates on next writes.
	v2 := "log_rotate max_size=30 max_backups=2;\nhttp {\n    access_log off;\n    server { listen " + addr + "; location / { return 200 v2; } }\n}\n"
	if err := os.WriteFile(confPath, []byte(v2), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ru.reload(); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := cf.Write([]byte("01234567890123456789\n")); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	rotated := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "console-") && strings.HasSuffix(e.Name(), ".log") {
			rotated++
		}
	}
	if rotated == 0 || rotated > 2 {
		t.Fatalf("expected console.log to rotate after reload enabled log_rotate, got %d backups", rotated)
	}
}

func TestTestConfigFileNoPortOrFilesystemSideEffects(t *testing.T) {
	// Occupy a real TCP port; crest -t must pass without trying to bind it or creating any files/dirs.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	occupied := ln.Addr().String()

	dir := t.TempDir()
	confPath := filepath.Join(dir, "crest.yml")
	yamlSrc := `
ui:
  listen: ` + occupied + `
  allow: [127.0.0.1/32]
error_log:
  path: logs-nope/err.log
  level: warn
http:
  access_log:
    path: logs-nope/acc.log
  cache_paths:
    c: cache-nope
  servers:
    - listen: [` + occupied + `]
      root: missing-www-for-warn
      locations:
        - path: /
          return: {code: 200, body: ok}
`
	if err := os.WriteFile(confPath, []byte(yamlSrc), 0644); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	if err := testConfigFile(confPath, &out, &errOut); err != nil {
		t.Fatalf("testConfigFile failed: %v\nstderr: %s", err, errOut.String())
	}
	if !strings.Contains(out.String(), "test is successful") {
		t.Errorf("stdout = %q", out.String())
	}
	if !strings.Contains(errOut.String(), "[warn]") || !strings.Contains(errOut.String(), "missing-www-for-warn") {
		t.Errorf("expected warning on stderr, got %q", errOut.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "crest.yml" {
		t.Fatalf("testConfigFile created unexpected entries in %s: %v", dir, entries)
	}

	// Bad ui.allow must fail testConfigFile.
	badUIPath := filepath.Join(dir, "bad_ui.yml")
	if err := os.WriteFile(badUIPath, []byte(`
ui:
  allow: [bad-cidr]
http:
  servers:
    - listen: [18099]
`), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := testConfigFile(badUIPath, &out, &errOut); err == nil {
		t.Fatal("expected testConfigFile to fail on invalid ui.allow")
	}
	if !strings.Contains(errOut.String(), "ui.allow") || !strings.Contains(errOut.String(), "test failed") {
		t.Errorf("stderr = %q, want ui.allow and test failed", errOut.String())
	}
}

// testGoBin is the go command of the toolchain that built this test.
func testGoBin() string {
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if runtime.GOOS == "windows" {
		goBin += ".exe"
	}
	if _, err := os.Stat(goBin); err != nil {
		goBin = "go"
	}
	return goBin
}

// buildCrestExe compiles the current package with the test toolchain.
func buildCrestExe(t *testing.T, exeDir string) string {
	t.Helper()
	if err := os.MkdirAll(exeDir, 0755); err != nil {
		t.Fatal(err)
	}
	exeName := "crest"
	if runtime.GOOS == "windows" {
		exeName = "crest.exe"
	}
	exePath := filepath.Join(exeDir, exeName)

	buildCmd := exec.Command(testGoBin(), "build", "-o", exePath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build crest failed: %v\n%s", err, out)
	}

	return exePath
}

// TestCrestDashTSubprocessBlackBox compiles a real crest executable in
// t.TempDir() and runs "crest -t" as a child process to verify main() exits
// before setupLogging() / startControl(), producing no log/ directory next to
// the executable (or in cwd), no .ctl file, and no cache/log directories.
func TestCrestDashTSubprocessBlackBox(t *testing.T) {
	rootTmp := t.TempDir()
	exeDir := filepath.Join(rootTmp, "bin")
	exePath := buildCrestExe(t, exeDir)
	exeName := filepath.Base(exePath)

	assertOnlyEntries := func(dir string, want ...string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		got := make([]string, 0, len(entries))
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if len(got) != len(want) {
			t.Fatalf("dir %s entries = %v, want %v", dir, got, want)
		}
		wantSet := make(map[string]bool, len(want))
		for _, w := range want {
			wantSet[w] = true
		}
		for _, g := range got {
			if !wantSet[g] {
				t.Fatalf("dir %s unexpected entry %q (all=%v, want=%v)", dir, g, got, want)
			}
		}
	}

	runDashT := func(workDir string, args ...string) (string, string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(exePath, args...)
		cmd.Dir = workDir
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// -v is a short command handled before config resolution and runServer.
	versionStdout, versionStderr, versionErr := runDashT(rootTmp, "-v")
	if versionErr != nil || versionStdout != "crest version: crest/"+version+"\n" || versionStderr != "" {
		t.Fatalf("crest -v = stdout %q, stderr %q, err %v", versionStdout, versionStderr, versionErr)
	}
	assertOnlyEntries(exeDir, exeName)

	// Hold an occupied port in parent process to verify child process does not bind.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	occupied := ln.Addr().String()

	// 1. Valid config via -t -c <confPath> from an empty working directory.
	confDir := filepath.Join(rootTmp, "conf")
	workDir := filepath.Join(rootTmp, "work")
	if err := os.MkdirAll(confDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	goodConf := filepath.Join(confDir, "crest.yml")
	validYAML := `
ui:
  listen: ` + occupied + `
  allow: [127.0.0.1/32]
error_log:
  path: logs-subproc-nope/err.log
  level: warn
http:
  access_log:
    path: logs-subproc-nope/acc.log
  cache_paths:
    c: cache-subproc-nope
  servers:
    - listen: [` + occupied + `]
      root: missing-www-subproc
      locations:
        - path: /
          return: {code: 200, body: ok}
`
	if err := os.WriteFile(goodConf, []byte(validYAML), 0600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runDashT(workDir, "-t", "-c", goodConf)
	if err != nil {
		t.Fatalf("crest -t -c goodConf failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "syntax is ok") || !strings.Contains(stdout, "test is successful") {
		t.Fatalf("unexpected stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "[warn]") || !strings.Contains(stderr, "missing-www-subproc") {
		t.Fatalf("expected warning on stderr, got: %q", stderr)
	}
	assertOnlyEntries(exeDir, exeName)      // no <exe_dir>/log created
	assertOnlyEntries(workDir)              // no ./log or temp files in cwd
	assertOnlyEntries(confDir, "crest.yml") // no crest.yml.ctl, logs-subproc-nope, or cache-subproc-nope

	// 2. Auto-detected config via "crest -t" (no -c) in working directory.
	autoDir := filepath.Join(rootTmp, "autowork")
	if err := os.MkdirAll(autoDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(autoDir, "crest.yml"), []byte(validYAML), 0600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = runDashT(autoDir, "-t")
	if err != nil {
		t.Fatalf("crest -t (auto-detect) failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "test is successful") {
		t.Fatalf("unexpected stdout: %q", stdout)
	}
	assertOnlyEntries(exeDir, exeName)
	assertOnlyEntries(autoDir, "crest.yml")

	// 3. Invalid build-time config via "crest -t -c <badConf>" exits 1 without side effects.
	badDir := filepath.Join(rootTmp, "badconf")
	if err := os.MkdirAll(badDir, 0755); err != nil {
		t.Fatal(err)
	}
	badConf := filepath.Join(badDir, "bad.conf")
	if err := os.WriteFile(badConf, []byte(`
http {
    server {
        listen 127.0.0.1:18099;
        location / { limit_req zone=missing_zone; return 200 nope; }
    }
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = runDashT(workDir, "-t", "-c", badConf)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("crest -t badConf err = %v, want exit code 1\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "syntax is ok") || !strings.Contains(stderr, "test failed") {
		t.Fatalf("unexpected output on badConf:\nstdout: %q\nstderr: %q", stdout, stderr)
	}
	assertOnlyEntries(exeDir, exeName)
	assertOnlyEntries(workDir)
	assertOnlyEntries(badDir, "bad.conf")

	// 4. Missing config via "crest -t" in empty cwd exits 1 before setupLogging().
	stdout, stderr, err = runDashT(workDir, "-t")
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("crest -t (missing config) err = %v, want exit code 1\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	if !strings.Contains(stderr, "no configuration file found") {
		t.Fatalf("expected missing-config message on stderr, got: %q", stderr)
	}
	assertOnlyEntries(exeDir, exeName)
	assertOnlyEntries(workDir)
}

func TestSaveConfigAtomicallyFailurePreservesBackupsAndCleansUp(t *testing.T) {
	fixed := time.Date(2026, 12, 3, 12, 10, 0, 0, time.Local)
	seedHistory := func(t *testing.T, dir string) map[string]string {
		t.Helper()
		hist := map[string]string{
			"crest.yml.bak.20261203-120001.000": "hist1",
			"crest.yml.bak.20261203-120002.000": "hist2",
		}
		for name, body := range hist {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return hist
	}
	assertBackupsAndNoArtifacts := func(t *testing.T, dir string, wantHist map[string]string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		gotBaks := map[string]string{}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".crest-tmp-") {
				t.Fatalf("leftover temp file: %s", name)
			}
			if strings.HasPrefix(name, "crest.yml.bak.") {
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				gotBaks[name] = string(b)
			}
		}
		if len(gotBaks) != len(wantHist) {
			t.Fatalf("backups on disk = %v, want %v", gotBaks, wantHist)
		}
		for k, v := range wantHist {
			if gotBaks[k] != v {
				t.Fatalf("backup %s = %q, want %q", k, gotBaks[k], v)
			}
		}
	}

	t.Run("target_is_directory", func(t *testing.T) {
		dir := t.TempDir()
		conf := filepath.Join(dir, "crest.yml")
		if err := os.MkdirAll(conf, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(conf, "keep"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		hist := seedHistory(t, dir)

		bak, err := saveConfigAtomicallyAt(conf, []byte("new"), fixed, 2)
		if err == nil || bak != "" {
			t.Fatalf("expected error saving over directory, got bak=%q err=%v", bak, err)
		}
		assertBackupsAndNoArtifacts(t, dir, hist)
	})

	t.Run("unreadable_original_file", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("0000 read-permission denial requires non-root unix")
		}
		dir := t.TempDir()
		conf := filepath.Join(dir, "crest.yml")
		if err := os.WriteFile(conf, []byte("orig"), 0600); err != nil {
			t.Fatal(err)
		}
		hist := seedHistory(t, dir)

		if err := os.Chmod(conf, 0000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(conf, 0600)

		bak, err := saveConfigAtomicallyAt(conf, []byte("new"), fixed, 2)
		if err == nil || bak != "" {
			t.Fatalf("expected error when original file is unreadable, got bak=%q err=%v", bak, err)
		}
		if err := os.Chmod(conf, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(conf)
		if err != nil || string(got) != "orig" {
			t.Fatalf("original config = %q, %v; want %q", got, err, "orig")
		}
		assertBackupsAndNoArtifacts(t, dir, hist)
	})

	t.Run("main_replace_failure_rolls_back_new_backup_without_pruning_history", func(t *testing.T) {
		dir := t.TempDir()
		conf := filepath.Join(dir, "crest.yml")
		if err := os.WriteFile(conf, []byte("orig"), 0600); err != nil {
			t.Fatal(err)
		}
		hist := seedHistory(t, dir)

		origRename := renameFile
		renameFile = func(oldpath, newpath string) error {
			if newpath == conf {
				return errors.New("simulated EBUSY replacing confPath")
			}
			return origRename(oldpath, newpath)
		}
		defer func() { renameFile = origRename }()

		// Retry 4 times (> keep=2): neither historical backups nor uncommitted
		// new backups may be lost or leaked.
		for attempt := 1; attempt <= 4; attempt++ {
			bak, err := saveConfigAtomicallyAt(conf, []byte("new"), fixed.Add(time.Duration(attempt)*time.Second), 2)
			if err == nil || bak != "" {
				t.Fatalf("attempt %d: expected error, got bak=%q err=%v", attempt, bak, err)
			}
			assertBackupsAndNoArtifacts(t, dir, hist)
		}
		got, err := os.ReadFile(conf)
		if err != nil || string(got) != "orig" {
			t.Fatalf("config after failed saves = %q, %v; want %q", got, err, "orig")
		}
	})
}

func TestConsoleLogDeferredRotationUntilSetOptions(t *testing.T) {
	dir := t.TempDir()
	logDir := filepath.Join(dir, "log")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	consolePath := filepath.Join(logDir, "console.log")
	if err := os.WriteFile(consolePath, []byte("header\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// Exceed DefaultMaxSize (50 MiB) so an accidental DefaultRotateOptions() in
	// setupLogging() would immediately rotate and prune on the very first write.
	const preSize = logging.DefaultMaxSize + 1024
	if err := os.Truncate(consolePath, preSize); err != nil {
		t.Fatal(err)
	}

	nowStr := time.Now().In(time.Local)
	preBackups := []string{
		"console-20200101-000000.000.log",
		"console-" + nowStr.Add(-3*time.Hour).Format("20060102-150405.000") + ".log",
		"console-" + nowStr.Add(-2*time.Hour).Format("20060102-150405.000") + ".log",
		"console-" + nowStr.Add(-1*time.Hour).Format("20060102-150405.000") + ".log",
	}
	for _, name := range preBackups {
		if err := os.WriteFile(filepath.Join(logDir, name), []byte("old-backup"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	_, _, consoleFile, closeConsole := setupLoggingIn(logDir, os.Stderr)
	if consoleFile == nil {
		t.Fatal("setupLoggingIn returned nil consoleFile")
	}
	defer closeConsole()

	// 1. Early writes before loadConfig/SetOptions must NOT rotate or prune backups.
	earlyLine := "crest: using configuration file crest.yml\n"
	if _, err := consoleFile.Write([]byte(earlyLine)); err != nil {
		t.Fatal(err)
	}
	for _, name := range preBackups {
		if _, err := os.Stat(filepath.Join(logDir, name)); err != nil {
			t.Fatalf("pre-SetOptions write pruned backup %s: %v", name, err)
		}
	}
	if fi, err := os.Stat(consolePath); err != nil {
		t.Fatal(err)
	} else if fi.Size() != preSize+int64(len(earlyLine)) {
		t.Fatalf("console.log size before SetOptions = %d, want %d", fi.Size(), preSize+int64(len(earlyLine)))
	}

	// 2. Injecting log_rotate off keeps rotation and pruning disabled across writes.
	consoleFile.SetOptions(server.ResolveLogRotate(&config.LogRotate{Off: true}))
	offLine := "crest: [warn] with log_rotate off\n"
	if _, err := consoleFile.Write([]byte(offLine)); err != nil {
		t.Fatal(err)
	}
	for _, name := range preBackups {
		if _, err := os.Stat(filepath.Join(logDir, name)); err != nil {
			t.Fatalf("log_rotate off write pruned backup %s: %v", name, err)
		}
	}
	if fi, err := os.Stat(consolePath); err != nil {
		t.Fatal(err)
	} else if fi.Size() != preSize+int64(len(earlyLine)+len(offLine)) {
		t.Fatalf("console.log size with log_rotate off = %d, want %d", fi.Size(), preSize+int64(len(earlyLine)+len(offLine)))
	}

	// 3. Injecting active policy (MaxSize=100, MaxBackups=2, MaxAge=30d) rotates and prunes on next write.
	maxSz := int64(100)
	maxBak := 2
	maxAge := 30 * 24 * time.Hour
	consoleFile.SetOptions(server.ResolveLogRotate(&config.LogRotate{
		MaxSize:    &maxSz,
		MaxBackups: &maxBak,
		MaxAge:     &maxAge,
	}))
	postLine := "crest: ready after SetOptions\n"
	if _, err := consoleFile.Write([]byte(postLine)); err != nil {
		t.Fatal(err)
	}

	if b, err := os.ReadFile(consolePath); err != nil || string(b) != postLine {
		t.Fatalf("active console.log after rotation = %q (err=%v), want %q", b, err, postLine)
	}
	if _, err := os.Stat(filepath.Join(logDir, "console-20200101-000000.000.log")); !os.IsNotExist(err) {
		t.Fatalf("expired 2020 backup should have been pruned once policy was active, stat err=%v", err)
	}
	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatal(err)
	}
	rotated := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "console-") && strings.HasSuffix(e.Name(), ".log") {
			rotated++
		}
	}
	if rotated != 2 {
		t.Fatalf("surviving rotated console backups = %d (entries=%v), want 2", rotated, entries)
	}
}
