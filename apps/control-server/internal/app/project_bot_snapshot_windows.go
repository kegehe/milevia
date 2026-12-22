package app

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func projectBotSnapshotReparsePoint(info os.FileInfo) bool {
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func projectBotSnapshotCheckHandle(file *os.File) error {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	if err != nil {
		return err
	}
	if info.NumberOfLinks > 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("快照只接受普通文件，不能复制硬链接或重解析点")
	}
	return nil
}
