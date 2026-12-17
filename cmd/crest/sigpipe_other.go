//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

// ignoreSIGPIPE 让服务进程在 stdout/stderr 的读端消失后继续运行。
//
// Go 运行时对 fd 1、fd 2 特殊处理：写入返回 EPIPE 时按默认的 SIGPIPE 直接
// 终止整个进程（os.epipecheck -> runtime.sigpipe -> dieFromSignal），不执行
// defer，也不留任何日志；继承来的 SIG_IGN 同样不被理会。crest 的 console 是
// console.log 与 stderr 的 tee，于是只要启动它的远程会话 / 管道（SSH 命令、
// 运维 Agent、重启后的 journald）一断开，下一条 console 消息 —— 典型就是
// "configuration reloaded" —— 先落盘、再写 stderr，进程当场消失，-s reload
// 的客户端只收到 EOF。
//
// 显式忽略之后写入只返回 EPIPE，console.log 与各日志文件照常记录。只在服务
// 模式调用：-t / -s / -v 仍保持命令行程序在管道关闭时退出的惯例。
func ignoreSIGPIPE() { signal.Ignore(syscall.SIGPIPE) }
