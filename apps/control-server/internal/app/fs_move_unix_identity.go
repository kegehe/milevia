//go:build linux || darwin

package app

import (
	"fmt"
	"io/fs"
	"syscall"
)

func localFileMoveVersion(_ string, info fs.FileInfo) string {
	version := fileMoveVersion(info)
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%s:%d:%d", version, stat.Dev, stat.Ino)
	}
	return version
}
