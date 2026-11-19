//go:build !windows && !linux && !darwin

package app

import (
	"errors"
	"io/fs"
)

func localFileMoveVersion(_ string, info fs.FileInfo) string {
	return fileMoveVersion(info)
}

func moveLocalNoReplace(source, target string) error {
	return errors.New("当前系统不支持无覆盖移动")
}
