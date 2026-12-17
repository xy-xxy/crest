//go:build !windows

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildCrestExe 把当前源码编译成真实的 crest 可执行文件。信号处置只有在独立
// 进程里才测得准（测试进程自己的 fd 1/2 不能拿来做实验），所以不走进程内的
// runServer。
func buildCrestExe(t *testing.T, dir string) string {
	t.Helper()
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goBin); err != nil {
		goBin = "go"
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "crest")
	if out, err := exec.Command(goBin, "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build crest failed: %v\n%s", err, out)
	}
	return exe
}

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

// 回归：线上两台 Linux 机器（crest/1.3.0）执行 -s reload 后，console.log 落下
// "crest: configuration reloaded" 进程随即消失，客户端只得到
//
//	crest: Post "http://127.0.0.1:8899/reload": EOF
//
// 进程是从远程命令通道启动的，stdout/stderr 接在管道上；会话结束后管道没有了
// 读端。console 先写 console.log、再写 stderr，后一步的 EPIPE 被 Go 运行时
// 按 SIGPIPE 处理，进程在 /reload 写回响应之前就被杀掉。
//
// 这里照原样复现：真实编译的子进程，stdout/stderr 接 os.Pipe，就绪后关掉读端，
// 再依次触发各条写 fd 1 / fd 2 的路径。
func TestServerSurvivesClosedStdoutStderrPipe(t *testing.T) {
	root := t.TempDir()
	exeDir := filepath.Join(root, "bin")
	exe := buildCrestExe(t, exeDir)
	consoleLog := filepath.Join(exeDir, "log", "console.log")

	www := filepath.Join(root, "www")
	download := filepath.Join(root, "download")
	work := filepath.Join(root, "work")
	for _, d := range []string{www, download, work} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeConf(t, filepath.Join(www, "index.html"), "home")
	writeConf(t, filepath.Join(download, "pkg.txt"), "payload")

	uiAddr, siteAddr, stdoutAddr, deadAddr, sslAddr := freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t), freeTCPAddr(t)
	certPath, keyPath := writeTestCertificate(t, root)
	warningRoot := filepath.Join(root, "missing-reload-root")
	conf := filepath.Join(root, "crest.yml")
	// 与线上配置同形：固定的 ui.listen，静态 root + try_files，外加反向代理。
	// error_log 不设，于是走 console（console.log + stderr 的 tee）；第二个
	// server 把访问日志指向 stdout，覆盖 fd 1。
	render := func(extraLocation string) string {
		return fmt.Sprintf(`ui:
  listen: %s
http:
  servers:
    - listen: ["%s"]
      root: "%s"
      locations:
        - path: /
          root: "%s"
          try_files: [$uri, $uri/, /index.html]
        - path: /api/
          proxy_pass: http://%s/
%s
    - listen: ["%s"]
      access_log:
        path: stdout
      locations:
        - path: /
          return: {code: 200, body: plain}
    - listen: ["%s ssl"]
      ssl_certificate: "%s"
      ssl_certificate_key: "%s"
      locations:
        - path: /
          return: {code: 200, body: tls}
`, uiAddr, siteAddr, warningRoot, www, deadAddr, extraLocation, stdoutAddr, sslAddr, filepath.ToSlash(certPath), filepath.ToSlash(keyPath))
	}
	writeConf(t, conf, render(""))

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	srv := exec.Command(exe, "-c", conf)
	srv.Dir = work
	srv.Stdout = pw
	srv.Stderr = pw
	if err := srv.Start(); err != nil {
		pw.Close()
		t.Fatal(err)
	}
	pw.Close() // 写端只留在子进程手里
	exited := make(chan error, 1)
	go func() { exited <- srv.Wait() }()
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			srv.Process.Kill()
			<-exited
		}
	})

	console := func() string {
		b, _ := os.ReadFile(consoleLog)
		return string(b)
	}
	// alive 断言服务进程还在；被 SIGPIPE 杀掉时 err 是 "signal: broken pipe"。
	alive := func(stage string) {
		t.Helper()
		select {
		case err := <-exited:
			stopped = true
			t.Fatalf("%s: crest exited (%v)\nconsole.log:\n%s", stage, err, console())
		case <-time.After(150 * time.Millisecond):
		}
	}
	ctl := func(args ...string) (string, error) {
		out, err := exec.Command(exe, append(args, "-c", conf)...).CombinedOutput()
		return string(out), err
	}
	get := func(stage, addr, path string, wantCode int, wantBody string) {
		t.Helper()
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := c.Get("http://" + addr + path)
		if err != nil {
			alive(stage)
			t.Fatalf("%s: GET %s: %v", stage, path, err)
		}
		defer resp.Body.Close()
		var body bytes.Buffer
		body.ReadFrom(resp.Body)
		if resp.StatusCode != wantCode || (wantBody != "" && body.String() != wantBody) {
			t.Fatalf("%s: GET %s = %d %q, want %d %q", stage, path, resp.StatusCode, body.String(), wantCode, wantBody)
		}
	}
	malformedTLS := func(stage string) {
		t.Helper()
		badTLS, err := net.DialTimeout("tcp", sslAddr, 5*time.Second)
		if err != nil {
			t.Fatalf("%s: dial HTTPS listener: %v", stage, err)
		}
		badTLS.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := badTLS.Write([]byte("not a TLS handshake")); err != nil {
			badTLS.Close()
			t.Fatalf("%s: write malformed TLS handshake: %v", stage, err)
		}
		badTLS.Close()
	}

	// 就绪标志：管理页面这一行在监听与控制通道都起来之后才写出
	pr.SetReadDeadline(time.Now().Add(30 * time.Second))
	var started bytes.Buffer
	buf := make([]byte, 4096)
	for !strings.Contains(started.String(), "/ui?token=") {
		n, err := pr.Read(buf)
		started.Write(buf[:n])
		if err != nil {
			alive("startup")
			t.Fatalf("crest did not become ready: %v\noutput so far:\n%s", err, started.String())
		}
	}
	warningsBeforePipeClose := strings.Count(console(), "crest: [warn] root ")
	if warningsBeforePipeClose == 0 {
		t.Fatalf("startup did not report the intentionally missing root:\n%s", console())
	}
	get("before the pipe closes", siteAddr, "/", 200, "home")
	get("before the pipe closes", siteAddr, "/download/pkg.txt", 200, "home") // 尚无该 location：try_files 回落到首页

	// Confirm the malformed handshake reaches net/http's standard logger. Its
	// destination is os.Stderr, rather than crest's ErrorLog/console writer.
	malformedTLS("with pipe open")
	pr.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !strings.Contains(started.String(), "http: TLS handshake error") {
		n, err := pr.Read(buf)
		started.Write(buf[:n])
		if err != nil {
			t.Fatalf("net/http did not report malformed TLS handshake: %v\noutput so far:\n%s", err, started.String())
		}
	}
	alive("after malformed TLS handshake with pipe open")

	// 远程会话结束：管道失去读端。此后子进程写 fd 1 / fd 2 一律 EPIPE。
	if err := pr.Close(); err != nil {
		t.Fatal(err)
	}
	alive("after the pipe closed")

	// net/http's ServeTLS uses its default ErrorLog, which writes directly to
	// os.Stderr. A malformed handshake after the pipe reader is gone exercises
	// that path independently of crest's ErrorLog/console tee.
	malformedTLS("with pipe closed")
	alive("after malformed TLS handshake")
	get("HTTP after malformed TLS", siteAddr, "/", 200, "home")

	// 线上的操作顺序：加一条静态下载 location，-t 通过，然后 -s reload。
	writeConf(t, conf, render(fmt.Sprintf(`        - path: /download/
          alias: "%s/"`, download)))
	if out, err := ctl("-t"); err != nil {
		t.Fatalf("crest -t: %v\n%s", err, out)
	}
	out, err := ctl("-s", "reload")
	if err != nil || strings.TrimSpace(out) != "reloaded" {
		state := "still running"
		select {
		case werr := <-exited:
			stopped = true
			state = fmt.Sprintf("exited (%v)", werr)
		case <-time.After(time.Second):
		}
		t.Fatalf("crest -s reload: err = %v, output = %q; server %s\nconsole.log:\n%s", err, out, state, console())
	}
	alive("after reload")
	if !strings.Contains(console(), "crest: configuration reloaded\n") {
		t.Fatalf("console.log lacks the reload line:\n%s", console())
	}
	if warnings := strings.Count(console(), "crest: [warn] root "); warnings <= warningsBeforePipeClose {
		t.Fatalf("reload did not report the intentionally missing root after the pipe closed: before=%d after=%d\n%s", warningsBeforePipeClose, warnings, console())
	}
	get("after reload", siteAddr, "/", 200, "home")
	get("after reload", siteAddr, "/download/pkg.txt", 200, "payload") // 新配置确已生效

	// ErrorLog 经 console 写 stderr：上游连不上，error 级别
	get("proxy error", siteAddr, "/api/ping", http.StatusBadGateway, "")
	alive("after an error_log line")
	if !strings.Contains(console(), "[error] proxy error for GET /ping") { // proxy_pass 带 URI，前缀已替换
		t.Fatalf("console.log lacks the proxy error:\n%s", console())
	}

	// 访问日志写 stdout
	get("stdout access log", stdoutAddr, "/", 200, "plain")
	alive("after an access_log line on stdout")

	// 再来一次 reload，以及其余走控制通道的命令
	if out, err := ctl("-s", "reload"); err != nil || strings.TrimSpace(out) != "reloaded" {
		t.Fatalf("second crest -s reload: err = %v, output = %q\nconsole.log:\n%s", err, out, console())
	}
	if n := strings.Count(console(), "crest: configuration reloaded\n"); n != 2 {
		t.Fatalf("console.log has %d reload lines, want 2:\n%s", n, console())
	}
	if out, err := ctl("-s", "status"); err != nil || !strings.Contains(out, fmt.Sprintf("pid=%d", srv.Process.Pid)) {
		t.Fatalf("crest -s status: err = %v, output = %q", err, out)
	}
	get("after second reload", siteAddr, "/download/pkg.txt", 200, "payload")
	alive("after second reload")

	// 正常停止：走完 defer，退出码 0，而不是被信号杀掉
	if out, err := ctl("-s", "stop"); err != nil {
		t.Fatalf("crest -s stop: %v\n%s", err, out)
	}
	select {
	case err := <-exited:
		stopped = true
		if err != nil {
			t.Fatalf("crest did not stop cleanly: %v\nconsole.log:\n%s", err, console())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("crest did not exit after -s stop\nconsole.log:\n%s", console())
	}
	if !strings.Contains(console(), "stop requested via control channel, shutting down gracefully") {
		t.Fatalf("console.log lacks the shutdown line:\n%s", console())
	}
}
