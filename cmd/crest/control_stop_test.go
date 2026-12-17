package main

import (
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// expectNoCtlFile：控制通道清理完成后 .ctl 必须已删除，否则后续 -s 命令会
// 连向一个已经不存在的端口。
func expectNoCtlFile(t *testing.T, conf string) {
	t.Helper()
	if _, err := os.Stat(conf + ".ctl"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("control file still present after shutdown (stat err = %v)", err)
	}
}

// TestControlStopAlwaysReplies 走 -s stop 的完整路径：空闲实例会在 /stop 处理器
// 返回之前就完成关闭，客户端仍必须收到完整响应，而不是 EOF。
func TestControlStopAlwaysReplies(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "crest.conf")
	for i := 0; i < 25; i++ {
		writeConf(t, conf, `http { access_log off; error_log stderr crit; server { listen `+freeTCPAddr(t)+`; location / { return 200 "ok"; } } }`)
		ready := make(chan error, 1)
		done := make(chan error, 1)
		go func() {
			done <- runServer(conf, false, nil, &serviceLifecycle{background: true, started: func(err error) { ready <- err }})
		}()
		select {
		case err := <-ready:
			if err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: startup not reported", i)
		}
		if err := sendSignal("stop", conf); err != nil {
			t.Fatalf("round %d: stop was not answered: %v", i, err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("round %d: stop did not end the server", i)
		}
		expectNoCtlFile(t, conf)
	}
}

// TestControlStopReplyClosesConnection：/stop 的响应之后不再复用连接，关闭时
// 不会留下等待下一个请求的 keep-alive 连接。
func TestControlStopReplyClosesConnection(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "crest.conf")
	writeConf(t, conf, `http { access_log off; error_log stderr crit; server { listen `+freeTCPAddr(t)+`; location / { return 200 "ok"; } } }`)
	ru := startRunner(t, conf)
	stopCtl, err := startControl(ru, conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stopCtl()
	addr, token := readCtl(t, conf)
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/stop", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Crest-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !resp.Close {
		t.Fatalf("status = %d, connection close = %v; want 200 and true", resp.StatusCode, resp.Close)
	}
	select {
	case <-ru.quit:
	default:
		t.Fatal("/stop did not request a shutdown")
	}
}

// gateWriter 在写入第一条 [warn] 时停住，用来把一个控制请求确定地留在处理中。
// 之后的 [warn] 直接放行。
type gateWriter struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gateWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "[warn]") {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return len(p), nil
}

// TestControlStopWaitsForInflightReply 把关闭与未完成响应的先后顺序固定下来，
// 不依赖调度时机：清理必须等处理中的请求把响应发完，再断开连接。
func TestControlStopWaitsForInflightReply(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "crest.conf")
	// 未知指令让 reload 输出且仅输出一条 [warn]，处理器停在 gateWriter 里
	writeConf(t, conf, `http { access_log off; error_log stderr crit; crest_test_unknown on; server { listen `+freeTCPAddr(t)+`; location / { return 200 "ok"; } } }`)
	ru := startRunner(t, conf)
	gate := &gateWriter{entered: make(chan struct{}), release: make(chan struct{})}
	// 中途 t.Fatal 也要放行，否则 /reload 处理器会一直卡在 gateWriter 里
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
	defer releaseGate()
	ru.console = gate
	stopCtl, err := startControl(ru, conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := readCtl(t, conf)

	reply := make(chan error, 1)
	go func() { reply <- sendSignal("reload", conf) }()
	select {
	case <-gate.entered:
	case err := <-reply:
		t.Fatalf("reload returned before reaching the gate: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not reach the gate")
	}

	stopped := make(chan struct{})
	go func() {
		stopCtl()
		close(stopped)
	}()
	// 端口拒绝新连接说明关闭已经开始，此时放行处理器。Windows 连接已关闭的回环
	// 端口会重试 SYN 而不是立即报错，探测超时要远小于 controlShutdownTimeout，
	// 给 reload 留出发完响应的时间
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 80*time.Millisecond)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("control listener stayed open during shutdown")
		}
		time.Sleep(time.Millisecond)
	}
	releaseGate()

	if err := <-reply; err != nil {
		t.Fatalf("in-flight control request lost its reply: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("control channel did not finish shutting down")
	}
	expectNoCtlFile(t, conf)
}

// TestControlStopIsBounded：一条从不发请求的连接（浏览器预连接就是这样）不能
// 拖住退出，超时后强制断开，.ctl 照常删除。
func TestControlStopIsBounded(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "crest.conf")
	writeConf(t, conf, `http { access_log off; error_log stderr crit; server { listen `+freeTCPAddr(t)+`; location / { return 200 "ok"; } } }`)
	ru := startRunner(t, conf)
	stopCtl, err := startControl(ru, conf, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := readCtl(t, conf)
	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	// 完成一次请求，确保更早建立的 silent 已被服务端接受
	if err := sendSignal("status", conf); err != nil {
		t.Fatal(err)
	}

	stopped := make(chan struct{})
	go func() {
		stopCtl()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(4 * time.Second):
		t.Fatal("a silent connection held up the control channel shutdown")
	}
	silent.SetReadDeadline(time.Now().Add(time.Second))
	var ne net.Error
	if _, err := silent.Read(make([]byte, 1)); err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("silent connection was not closed (read err = %v)", err)
	}
	expectNoCtlFile(t, conf)
}

func readCtl(t *testing.T, conf string) (addr, token string) {
	t.Helper()
	b, err := os.ReadFile(conf + ".ctl")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		t.Fatalf("malformed control file %q", b)
	}
	return f[0], f[1]
}
