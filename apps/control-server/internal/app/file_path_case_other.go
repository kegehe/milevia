//go:build !windows

package app

func directoryIgnoresPathCase(string) bool { return false }
