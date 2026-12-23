//go:build !windows

package main

import (
	"os"
	"syscall"
)

func windowsMajorVersion() uint32 { return 0 }

func renameExecutable(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }

func removeExecutable(path string) error { return os.Remove(path) }

// preserveOwner gives path the owner of the original file. It only matters,
// and only works, when root upgrades a binary owned by another user.
func preserveOwner(path string, original os.FileInfo) {
	if st, ok := original.Sys().(*syscall.Stat_t); ok {
		_ = os.Chown(path, int(st.Uid), int(st.Gid))
	}
}
