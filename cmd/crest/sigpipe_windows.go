//go:build windows

package main

// Windows 没有 SIGPIPE：向已关闭的管道写入只返回错误，见 sigpipe_other.go。
func ignoreSIGPIPE() {}
