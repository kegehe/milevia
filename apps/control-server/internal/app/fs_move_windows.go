package app

import (
	"fmt"
	"io/fs"
	"strings"

	"golang.org/x/sys/windows"
)

func localFileMoveVersion(path string, info fs.FileInfo) string {
	version := fileMoveVersion(info)
	name, err := windows.UTF16PtrFromString(moveWin32Path(path))
	if err != nil {
		return version
	}
	file, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return version
	}
	defer windows.CloseHandle(file)
	var metadata windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(file, &metadata); err != nil || metadata.FileIndexHigh == 0 && metadata.FileIndexLow == 0 {
		return version
	}
	return fmt.Sprintf("%s:%d:%d:%d", version, metadata.VolumeSerialNumber, metadata.FileIndexHigh, metadata.FileIndexLow)
}

func moveLocalNoReplace(source, target string) error {
	from, err := windows.UTF16PtrFromString(moveWin32Path(source))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(moveWin32Path(target))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, 0)
}

func moveWin32Path(path string) string {
	if len(path) < 248 || strings.HasPrefix(path, `\\?\`) {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
