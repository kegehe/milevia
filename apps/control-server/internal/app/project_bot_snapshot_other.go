//go:build !windows

package app

import "os"

func projectBotSnapshotCheckHandle(_ *os.File) error { return nil }

func projectBotSnapshotReparsePoint(_ os.FileInfo) bool { return false }
