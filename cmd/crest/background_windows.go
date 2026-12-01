//go:build windows

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// readyEnv 把"启动成功"事件的句柄交给后台子进程，它的存在本身也表明当前进程
// 就是那个子进程。
const readyEnv = "CREST_BACKGROUND_READY"

// backgroundLinger 是子进程就绪后窗口多停留的时间：让启动信息（含管理页面地址）
// 来得及显示，也够人看一眼，然后窗口自动关闭。
const backgroundLinger = 3 * time.Second

var procGetConsoleProcessList = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

// ownsConsole 报告控制台窗口里是否只有本进程：双击 exe（或快捷方式）时资源管理器
// 为它新开一个窗口，里面只有它自己；从 cmd / PowerShell 运行时窗口里至少还有那个
// shell。没有控制台（服务、已转入后台的子进程）时返回 false。
func ownsConsole() bool {
	var pids [2]uint32
	n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n == 1
}

// runInBackground 在双击启动时把服务器交给一个不带控制台的子进程：子进程的启动
// 输出照常显示在当前窗口，它就绪后本进程退出，窗口随之关闭。启动失败则保留窗口，
// 等用户看完报错按回车再关。handled 为 true 时调用方应以 code 退出；子进程根本
// 起不来时返回 false，退回到原来的前台运行。
func runInBackground() (handled bool, code int) {
	if os.Getenv(readyEnv) != "" || !ownsConsole() {
		return false, 0
	}
	exe, err := os.Executable()
	if err == nil {
		_, err = startBackground(exe, os.Args[1:], os.Stderr)
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		time.Sleep(backgroundLinger)
		return true, 0
	case errors.As(err, &exit):
		code = exit.ExitCode()
		if code <= 0 {
			code = 1
		}
		fmt.Fprintf(os.Stderr, "\ncrest: 启动失败（退出码 %d），原因见上方或 log/console.log。按回车键关闭窗口……", code)
		bufio.NewReader(os.Stdin).ReadString('\n')
		return true, code
	default:
		fmt.Fprintf(os.Stderr, "crest: [warn] 无法转入后台运行，改为在本窗口中运行：%v\n", err)
		return false, 0
	}
}

// startBackground 以 args 启动 exe 的后台副本，把它的 stdout/stderr 转写到 out，
// 直到它报告就绪（返回 PID）或先行退出（返回 *exec.ExitError，此时它的输出已全部
// 写进 out）。其他错误表示子进程没能启动。就绪之后转写仍在继续，直到本进程退出；
// 之后子进程写 stderr 会失败，而 console 先写 log/console.log，日志不受影响。
func startBackground(exe string, args []string, out io.Writer) (int, error) {
	sa := windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(sa))
	ready, err := windows.CreateEvent(&sa, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ready)
	pr, pw, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), readyEnv+"="+strconv.FormatUint(uint64(ready), 10))
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags:              windows.DETACHED_PROCESS,
		AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(ready)},
	}
	err = cmd.Start()
	pw.Close()
	if err != nil {
		pr.Close()
		return 0, err
	}
	copied := make(chan struct{})
	go func() {
		io.Copy(out, pr)
		close(copied)
	}()
	proc, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return 0, err
	}
	defer windows.CloseHandle(proc)
	// 两者同时置位时取下标小的：子进程就绪后马上退出也算启动成功。
	which, err := windows.WaitForMultipleObjects([]windows.Handle{ready, proc}, false, windows.INFINITE)
	if err != nil {
		// 调用方会退回前台运行，不能再留一个后台副本抢端口
		cmd.Process.Kill()
		cmd.Wait()
		return 0, err
	}
	if which == windows.WAIT_OBJECT_0 {
		return cmd.Process.Pid, nil
	}
	err = cmd.Wait()
	<-copied
	if err == nil {
		err = errors.New("exited before startup completed")
	}
	return 0, err
}

// backgroundChild 在本进程是 runInBackground 启动的子进程时返回它的生命周期：
// 启动成功时置位父进程等待的事件。其余情况返回 nil，即普通的前台运行。
func backgroundChild() *serviceLifecycle {
	v := os.Getenv(readyEnv)
	if v == "" {
		return nil
	}
	os.Unsetenv(readyEnv) // 别让之后启动的程序（打开浏览器等）继承它
	h, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return nil
	}
	ready := windows.Handle(h)
	return &serviceLifecycle{background: true, started: func(err error) {
		if err == nil {
			windows.SetEvent(ready)
		}
		windows.CloseHandle(ready)
	}}
}
