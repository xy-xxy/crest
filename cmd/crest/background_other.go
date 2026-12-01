//go:build !windows

package main

// 只有 Windows 的双击启动会转入后台运行，见 background_windows.go。

func runInBackground() (handled bool, code int) { return false, 0 }

func backgroundChild() *serviceLifecycle { return nil }
