package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// stderr 已经就是 log/console.log 时（systemd append:、运维 Agent 重定向），
// console 只写文件一路；指向别处时仍然两路都写；stderr 不可用时照常写文件。
func TestSetupLoggingStderrTarget(t *testing.T) {
	const line = "crest: configuration reloaded\n"
	openAppend := func(t *testing.T, path string) *os.File {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	for _, tc := range []struct {
		name       string
		stderr     func(t *testing.T, logDir string) *os.File
		wantStderr string // stderr.log 的内容
	}{
		{"stderr is console.log", func(t *testing.T, logDir string) *os.File {
			return openAppend(t, filepath.Join(logDir, "console.log"))
		}, ""},
		{"stderr is a hard link to console.log", func(t *testing.T, logDir string) *os.File {
			// 不同路径也可能指向同一个文件，直接比较文件名会漏掉这种情况。
			alias := filepath.Join(logDir, "stderr.log")
			if err := os.WriteFile(alias, nil, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(alias, filepath.Join(logDir, "console.log")); err != nil {
				t.Fatal(err)
			}
			return openAppend(t, alias)
		}, line},
		{"stderr is another file", func(t *testing.T, logDir string) *os.File {
			return openAppend(t, filepath.Join(logDir, "stderr.log"))
		}, line},
		{"stderr is closed", func(t *testing.T, logDir string) *os.File {
			f := openAppend(t, filepath.Join(logDir, "stderr.log"))
			f.Close()
			return f
		}, ""},
		{"no stderr", func(*testing.T, string) *os.File { return nil }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logDir := t.TempDir()
			opts, console, rf, closeConsole := setupLoggingIn(logDir, tc.stderr(t, logDir))
			defer closeConsole()
			if rf == nil || opts.Console != console || opts.LogDir != logDir {
				t.Fatalf("setupLoggingIn = %+v, console %v, file %v", opts, console, rf)
			}
			if _, err := io.WriteString(console, line); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(logDir, "console.log")); err != nil || string(b) != line {
				t.Fatalf("console.log = %q, %v; want the line exactly once", b, err)
			}
			if b, _ := os.ReadFile(filepath.Join(logDir, "stderr.log")); string(b) != tc.wantStderr {
				t.Fatalf("stderr.log = %q, want %q", b, tc.wantStderr)
			}
		})
	}
}

func TestSetupLoggingStderrPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	dir := t.TempDir()
	_, console, _, closeConsole := setupLoggingIn(dir, w)
	defer closeConsole()
	const line = "crest: configuration reloaded\n"
	_, err = io.WriteString(console, line)
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != line {
		t.Fatalf("stderr pipe = %q, %v; want the line exactly once", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "console.log")); err != nil || string(b) != line {
		t.Fatalf("console.log = %q, %v; want the line exactly once", b, err)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// 控制通道自己的 http.Server 出错（这里用 handler panic 触发）要进 console，
// 不能经标准库默认 logger 直写 stderr。
func TestControlChannelErrorsGoToConsole(t *testing.T) {
	std, console := &syncBuffer{}, &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(std) // ErrorLog 为 nil 时 net/http 写到这里
	defer log.SetOutput(prev)

	dir := t.TempDir()
	conf := filepath.Join(dir, "crest.yml")
	stderr := openLog(t, filepath.Join(dir, "stderr.log"))
	defer stderr.Close()
	_, tee, _, closeConsole := setupLoggingIn(dir, stderr)
	defer closeConsole()
	// 没有 inst：/status 会 panic。保留一份完整输出，与实际落盘内容对照。
	ru := &runner{confPath: conf, console: io.MultiWriter(tee, console)}
	stop, err := startControl(ru, conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := sendSignal("status", conf); err == nil {
		t.Fatal("status succeeded without an instance; the scenario did not exercise a panic")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(console.String(), "[error] http: panic serving ") {
		if time.Now().After(deadline) {
			t.Fatalf("console lacks the control channel error:\n%s\nstd logger:\n%s", console.String(), std.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(console.String(), "\ngoroutine ") {
		t.Fatalf("the panic's stack trace was lost:\n%s", console.String())
	}
	for _, name := range []string{"console.log", "stderr.log"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != console.String() {
			t.Fatalf("%s = %q, %v; want exactly the console output %q", name, b, err, console.String())
		}
	}
	if s := std.String(); s != "" {
		t.Fatalf("control channel error bypassed the console:\n%s", s)
	}
}
