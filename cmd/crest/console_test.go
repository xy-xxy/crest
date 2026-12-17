package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"crest/internal/logging"
	"crest/internal/server"
)

// brokenSink 模拟读端已经消失的 stderr：每次写入都是 EPIPE。
type brokenSink struct{ writes atomic.Int32 }

func (b *brokenSink) Write(p []byte) (int, error) {
	b.writes.Add(1)
	return 0, &os.PathError{Op: "write", Path: "/dev/stderr", Err: syscall.EPIPE}
}

// console 的某一路写失败，不能拖累其余各路，也不能把错误交给调用方 ——
// v1.3.0 用的 io.MultiWriter 遇错即停，只是碰巧 console.log 排在 stderr 前面。
func TestConsoleWriterSurvivesFailingSink(t *testing.T) {
	var before, after bytes.Buffer
	broken := &brokenSink{}
	w := &lockedMultiWriter{ws: []io.Writer{&before, broken, &after}}
	const line = "crest: configuration reloaded\n"
	for i := 0; i < 2; i++ {
		if n, err := io.WriteString(w, line); err != nil || n != len(line) {
			t.Fatalf("write %d = %d, %v; want %d, <nil>", i, n, err, len(line))
		}
	}
	if before.String() != line+line || after.String() != line+line {
		t.Fatalf("sinks around the broken one got %q and %q", before.String(), after.String())
	}
	if n := broken.writes.Load(); n != 2 {
		t.Fatalf("broken sink saw %d writes, want 2 (it must keep being tried)", n)
	}
}

// 与 TestServerSurvivesClosedStdoutStderrPipe 同一场景的进程内版本（各平台都
// 跑）：stderr 那一路已坏时，/reload 仍要把 "reloaded" 写回客户端，reload 这
// 一行与 error_log 都照常进 console.log，也不产生让进程退出的错误。
func TestReloadEndpointRespondsWhenStderrIsBroken(t *testing.T) {
	dir := t.TempDir()
	consolePath := filepath.Join(dir, "console.log")
	cf, err := logging.OpenRotatingFile(consolePath, logging.RotateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cf.Close() })
	broken := &brokenSink{}
	console := &lockedMultiWriter{ws: []io.Writer{cf, broken}}
	opts := server.Options{Console: console}

	addr, dead := freeTCPAddr(t), freeTCPAddr(t)
	conf := filepath.Join(dir, "crest.conf")
	site := func(body, extra string) string {
		// error_log 不设：走 opts.Console，即 console.log + stderr 的 tee
		return fmt.Sprintf("http { access_log off;\n server { listen %s;\n  location /api/ { proxy_pass http://%s/; }\n  location / { return 200 %q; }\n%s }\n}\n",
			addr, dead, body, extra)
	}
	writeConf(t, conf, site("old", ""))
	cfg, err := loadConfig(conf)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := server.NewWithOptions(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ru := &runner{confPath: conf, inst: inst, opts: opts, console: console, consoleFile: cf, ui: cfg.UI, errs: make(chan error, 8), quit: make(chan struct{})}
	errc := inst.Start()
	select {
	case err := <-errc:
		t.Fatal(err)
	default:
	}
	ru.watch(errc)
	t.Cleanup(func() {
		ru.requestStop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ru.shutdown(ctx)
	})

	const token = "test-token"
	mux := newControlMux(ru, token, func(h http.HandlerFunc) http.HandlerFunc { return h })
	reload := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://control.test/reload", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "reloaded\n" {
			t.Fatalf("POST /reload = %d %q, want 200 %q", rec.Code, rec.Body.String(), "reloaded\n")
		}
	}

	writeConf(t, conf, site("new", `  location /download/ { return 200 "dl"; }`))
	reload()
	if got, err := fetchFresh(addr, "/download/pkg"); got != "200 dl" {
		t.Fatalf("after reload: %q, %v", got, err)
	}
	if got, err := fetchFresh(addr, "/api/ping"); !strings.HasPrefix(got, "502 ") {
		t.Fatalf("proxy to a dead upstream: %q, %v", got, err)
	}
	reload()
	expectNoFatal(t, ru, 100*time.Millisecond)

	b, err := os.ReadFile(consolePath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	if n := strings.Count(log, "crest: configuration reloaded\n"); n != 2 {
		t.Fatalf("console.log has %d reload lines, want 2:\n%s", n, log)
	}
	if !strings.Contains(log, "[error] proxy error for GET /ping") {
		t.Fatalf("console.log lacks the error_log line:\n%s", log)
	}
	if n := broken.writes.Load(); n < 3 {
		t.Fatalf("stderr sink saw %d writes; the scenario did not exercise it", n)
	}
}
