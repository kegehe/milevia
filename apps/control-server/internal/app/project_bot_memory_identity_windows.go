package app

import (
	"fmt"
	"os"
	"syscall"
)

func projectMemoryDirectoryIdentity(info os.FileInfo) string {
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return fmt.Sprint(data.CreationTime.Nanoseconds())
	}
	return ""
}
