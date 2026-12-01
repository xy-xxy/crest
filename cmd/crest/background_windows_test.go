//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// bgHelperEnv 让测试二进制以后台子进程的身份重新运行 TestBackgroundChildHelper。
const bgHelperEnv = "CREST_TEST_BACKGROUND_HELPER"

// TestBackgroundChildHelper 不是真正的测试，而是 startBackground 拉起的子进程。
func TestBackgroundChildHelper(t *testing.T) {
	mode := os.Getenv(bgHelperEnv)
	if mode == "" {
		t.Skip("helper process for TestStartBackground")
	}
	lc := backgroundChild()
	if lc == nil || !lc.background {
		fmt.Fprintln(os.Stderr, "no background lifecycle")
		os.Exit(2)
	}
	if os.Getenv(readyEnv) != "" {
		fmt.Fprintln(os.Stderr, "ready handle leaked to grandchildren")
		os.Exit(2)
	}
	fmt.Fprintln(os.Stderr, "helper starting")
	switch mode {
	case "ready":
		lc.started(nil) // 测试里不能 os.Exit(0)，正常返回即可
	case "fail":
		lc.started(errors.New("bind failed"))
		os.Exit(3)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func runHelper(t *testing.T, mode string, out *lockedBuffer) (int, error) {
	t.Helper()
	t.Setenv(bgHelperEnv, mode)
	return startBackground(os.Args[0], []string{"-test.run=^TestBackgroundChildHelper$"}, out)
}

func TestStartBackgroundReady(t *testing.T) {
	var out lockedBuffer
	pid, err := runHelper(t, "ready", &out)
	if err != nil || pid == 0 {
		t.Fatalf("startBackground = %d, %v; output:\n%s", pid, err, out.String())
	}
	// 就绪前写的输出可能还在管道里，转写是异步的；runInBackground 靠停留时间等它
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "helper starting") {
		if time.Now().After(deadline) {
			t.Fatalf("startup output not relayed:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartBackgroundFailure(t *testing.T) {
	var out lockedBuffer
	_, err := runHelper(t, "fail", &out)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("startBackground err = %v; want exit status 3; output:\n%s", err, out.String())
	}
	// 失败时输出必须已全部转写，窗口里的报错才完整
	if !strings.Contains(out.String(), "helper starting") {
		t.Fatalf("failure output not relayed:\n%s", out.String())
	}
}

func TestBackgroundChildIgnoresForeground(t *testing.T) {
	t.Setenv(readyEnv, "")
	if lc := backgroundChild(); lc != nil {
		t.Fatalf("backgroundChild without %s = %+v", readyEnv, lc)
	}
}
