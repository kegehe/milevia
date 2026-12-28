//go:build !windows

package app

import "os/exec"

// wslInstalled 在非 Windows 平台恒为 true，保留既有行为：由 wslExePath() 的
// exec.LookPath("wsl.exe") 失败给出“未找到 wsl.exe”的错误（WSL 只存在于 Windows）。
func wslInstalled() bool { return true }

func wslExePath() (string, error) { return exec.LookPath("wsl.exe") }
