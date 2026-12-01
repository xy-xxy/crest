package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBackgroundRuntimeStaysInPlace 覆盖双击转入后台的子进程与服务模式的区别：
// 不切换工作目录，就绪照常上报，而且能经管理通道停止（它没有窗口可关）。
func TestBackgroundRuntimeStaysInPlace(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(cwd)
	conf := filepath.Join(t.TempDir(), "crest.conf")
	if err = os.WriteFile(conf, []byte(`http { access_log off; error_log stderr crit; server { listen `+freeTCPAddr(t)+`; location / { return 200 "bg"; } } }`), 0600); err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		done <- runServer(conf, false, nil, &serviceLifecycle{background: true, started: func(err error) { ready <- err }})
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("exited before startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup not reported")
	}
	if wd, _ := os.Getwd(); wd != cwd {
		t.Errorf("background runtime changed the working directory to %s", wd)
	}
	if err := sendSignal("stop", conf); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("stop via control channel did not end the background runtime")
	}
}

// TestBackgroundRuntimeNeedsControlChannel：管理通道起不来时前台只是警告，
// 后台必须算启动失败——否则父进程关掉窗口，留下一个没法正常停止的进程。
func TestBackgroundRuntimeNeedsControlChannel(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(cwd)
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	conf := filepath.Join(t.TempDir(), "crest.conf")
	if err = os.WriteFile(conf, []byte(`ui { listen `+taken.Addr().String()+`; } http { access_log off; error_log stderr crit; server { listen `+freeTCPAddr(t)+`; location / { return 200 "bg"; } } }`), 0600); err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	err = runServer(conf, false, nil, &serviceLifecycle{background: true, started: func(err error) { ready <- err }})
	if err == nil {
		t.Fatal("background runtime started without a control channel")
	}
	if got := <-ready; got == nil {
		t.Fatal("startup reported success; the parent would close the window")
	}
}
