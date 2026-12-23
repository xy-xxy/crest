//go:build windows

package main

import (
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func windowsMajorVersion() uint32 { return windows.RtlGetVersion().MajorVersion }

// retryBriefly: right after a program was written or has exited, antivirus
// software and the system can still hold its file open for a moment.
func retryBriefly(op func() error) error {
	err := op()
	for i := 0; err != nil && !os.IsNotExist(err) && i < 10; i++ {
		time.Sleep(200 * time.Millisecond)
		err = op()
	}
	return err
}

func renameExecutable(oldPath, newPath string) error {
	return retryBriefly(func() error { return os.Rename(oldPath, newPath) })
}

func removeExecutable(path string) error {
	return retryBriefly(func() error { return os.Remove(path) })
}

// preserveOwner: a new file inherits its access rights from the directory.
func preserveOwner(string, os.FileInfo) {}
