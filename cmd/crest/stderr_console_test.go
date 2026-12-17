package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestCertificate(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "test.crt")
	keyPath = filepath.Join(dir, "test.key")
	certFile, err := os.Create(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := pem.Encode(certFile, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		certFile.Close()
		t.Fatal(err)
	}
	if err := certFile.Close(); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyFile, err := os.Create(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := pem.Encode(keyFile, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}); err != nil {
		keyFile.Close()
		t.Fatal(err)
	}
	if err := keyFile.Close(); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// crestProc 是一个真实编译、独立运行的 crest 进程，stdout / stderr 由测试给定。
type crestProc struct {
	t       *testing.T
	exe     string
	conf    string
	console string // <exe_dir>/log/console.log
	exited  chan error
	stopped bool
}

// startCrestProc 以 out 作为 fd 1 和 fd 2 启动 crest 并等到就绪。out 由本函数
// 关闭，写端只留在子进程手里。
func startCrestProc(t *testing.T, exe, conf string, out *os.File) *crestProc {
	t.Helper()
	p := &crestProc{t: t, exe: exe, conf: conf, exited: make(chan error, 1),
		console: filepath.Join(filepath.Dir(exe), "log", "console.log")}
	cmd := exec.Command(exe, "-c", conf)
	cmd.Dir = filepath.Dir(conf)
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Start()
	out.Close()
	if err != nil {
		t.Fatal(err)
	}
	go func() { p.exited <- cmd.Wait() }()
	t.Cleanup(func() {
		if !p.stopped {
			cmd.Process.Kill()
			<-p.exited
		}
	})
	p.waitFor("startup", func() bool { return strings.Contains(p.read(p.console), "/ui?token=") })
	return p
}

func (p *crestProc) read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func (p *crestProc) waitFor(stage string, ok func() bool) {
	p.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		select {
		case err := <-p.exited:
			p.stopped = true
			p.t.Fatalf("%s: crest exited (%v)\nconsole.log:\n%s", stage, err, p.read(p.console))
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: timed out\nconsole.log:\n%s", stage, p.read(p.console))
		}
	}
}

func (p *crestProc) signal(action, want string) {
	p.t.Helper()
	out, err := exec.Command(p.exe, "-s", action, "-c", p.conf).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != want {
		p.t.Fatalf("crest -s %s = %q, %v; want %q\nconsole.log:\n%s", action, out, err, want, p.read(p.console))
	}
}

func (p *crestProc) stop() {
	p.t.Helper()
	p.signal("stop", "stopping")
	select {
	case err := <-p.exited:
		p.stopped = true
		if err != nil {
			p.t.Fatalf("crest did not stop cleanly: %v\nconsole.log:\n%s", err, p.read(p.console))
		}
	case <-time.After(20 * time.Second):
		p.t.Fatalf("crest did not exit after -s stop\nconsole.log:\n%s", p.read(p.console))
	}
}

func openLog(t *testing.T, path string) *os.File {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// 配置了独立的 error_log 时，标准库 http.Server / httputil.ReverseProxy 自己报
// 的错误只进该文件，不出现在进程真正的 stderr（fd 2）里。
func TestStdlibErrorsStayOffProcessStderr(t *testing.T) {
	root := t.TempDir()
	exe := buildCrestExe(t, filepath.Join(root, "bin"))
	certPath, keyPath := writeTestCertificate(t, root)
	gate := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")
		select {
		case <-gate:
		case <-time.After(10 * time.Second):
		}
		io.WriteString(c, "ff\r\npartial")
		c.(*net.TCPConn).SetLinger(0) // 关闭时发 RST
	}))
	defer up.Close()

	sslAddr, siteAddr := freeTCPAddr(t), freeTCPAddr(t)
	conf := filepath.Join(root, "crest.conf")
	writeConf(t, conf, fmt.Sprintf(`http {
    access_log off;
    error_log logs/custom_err.log;
    server { listen %s ssl; ssl_certificate "%s"; ssl_certificate_key "%s"; location / { return 200 "tls"; } }
    server { listen %s; location / { proxy_pass %s; } }
}
`, sslAddr, filepath.ToSlash(certPath), filepath.ToSlash(keyPath), siteAddr, up.URL))
	stderrPath := filepath.Join(root, "stderr.txt")
	p := startCrestProc(t, exe, conf, openLog(t, stderrPath))

	bad, err := net.DialTimeout("tcp", sslAddr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	bad.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(bad, "not a TLS handshake")
	io.Copy(io.Discard, bad)
	bad.Close()

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + siteAddr + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	head := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, head); err != nil || resp.StatusCode != http.StatusOK || string(head) != "hello" {
		t.Fatalf("stream start = %d %q, %v", resp.StatusCode, head, err)
	}
	close(gate)
	if _, err := io.ReadAll(resp.Body); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected an aborted stream, got %v", err)
	}

	errLog := filepath.Join(root, "logs", "custom_err.log")
	lines := []string{" [error] http: TLS handshake error from ", " [error] httputil: ReverseProxy read error during body copy: "}
	for _, want := range lines {
		p.waitFor("error_log", func() bool { return strings.Contains(p.read(errLog), want) })
	}
	p.stop()
	for _, path := range []string{stderrPath, p.console} {
		if got := p.read(path); strings.Contains(got, "TLS handshake") || strings.Contains(got, "httputil:") {
			t.Fatalf("%s received stdlib errors that belong to error_log:\n%s", filepath.Base(path), got)
		}
	}
	// stderr 不是 console.log 时，console 两路都写的行为不变
	for _, path := range []string{stderrPath, p.console} {
		if n := strings.Count(p.read(path), "/ui?token="); n != 1 {
			t.Fatalf("%s has the startup line %d times, want once:\n%s", filepath.Base(path), n, p.read(path))
		}
	}
}

// 回归：systemd 的 StandardOutput/StandardError=append:<exe_dir>/log/console.log
// 或运维 Agent 把 crest 的 fd 1 / fd 2 直接绑到 console.log。此前 console 仍同时
// 写文件和 stderr，每行在同一个文件里出现两遍；轮转改名后 stderr 还握着旧
// inode，继续往 console-<ts>.log 里写。
func startRedirectedConsole(t *testing.T) (*crestProc, string) {
	t.Helper()
	root := t.TempDir()
	exe := buildCrestExe(t, filepath.Join(root, "bin"))
	logDir := filepath.Join(root, "bin", "log")
	siteAddr, deadAddr := freeTCPAddr(t), freeTCPAddr(t)
	conf := filepath.Join(root, "crest.yml")
	writeConf(t, conf, fmt.Sprintf(`log_rotate:
  max_size: 2k
http:
  servers:
    - listen: ["%s"]
      root: "%s"
      locations:
        - path: /api/
          proxy_pass: http://%s/
        - path: /
          return: {code: 200, body: ok}
`, siteAddr, filepath.ToSlash(filepath.Join(root, "missing-root")), deadAddr))

	p := startCrestProc(t, exe, conf, openLog(t, filepath.Join(logDir, "console.log")))
	p.wantConsoleOnce("startup", "crest: [warn] root ")
	p.signal("reload", "reloaded")
	triggerProxyError(t, siteAddr, "before-rotation")
	p.wantConsoleOnce("after reload", "/ui?token=")
	p.wantConsoleOnce("after reload", "crest: configuration reloaded\n")
	p.wantConsoleOnce("after a proxy error", "[error] proxy error for GET /before-rotation: ")
	if b := p.consoleBackups(); len(b) != 0 {
		t.Fatalf("console.log rotated too early: %v", b)
	}
	return p, siteAddr
}

func (p *crestProc) wantConsoleOnce(stage, text string) {
	p.t.Helper()
	if n := strings.Count(p.read(p.console), text); n != 1 {
		p.t.Fatalf("%s: console.log has %q %d times, want exactly once:\n%s", stage, text, n, p.read(p.console))
	}
}

func triggerProxyError(t *testing.T, siteAddr, name string) { // 一行 error 级别的 error_log，请求返回前已写出
	t.Helper()
	if got, err := fetchFresh(siteAddr, "/api/"+name); !strings.HasPrefix(got, "502 ") {
		t.Fatalf("GET /api/%s = %q, %v; want 502", name, got, err)
	}
}

func (p *crestProc) consoleBackups() []string {
	p.t.Helper()
	logDir := filepath.Dir(p.console)
	m, err := filepath.Glob(filepath.Join(logDir, "console-*.log"))
	if err != nil {
		p.t.Fatal(err)
	}
	return m
}

// 使用真实子进程的 stderr 验证启动、reload 和代理报错在各平台上都只写一次。
func TestConsoleLogWhenStderrIsConsoleLog(t *testing.T) {
	p, _ := startRedirectedConsole(t)
	p.stop()
	p.wantConsoleOnce("after stop", "stop requested via control channel")
}
