//go:build !windows

package app

import "os"

func projectMemoryDirectoryIdentity(os.FileInfo) string { return "" }
