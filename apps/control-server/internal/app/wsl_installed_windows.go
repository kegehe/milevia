//go:build windows

package app

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func wslInstalled() bool {
	_, err := wslExePath()
	return err == nil
}

// System32 包含会提示安装的存根，卸载后也可能保留发行版目录和注册项。
// 先确认运行时和对应服务，再使用明确的启动器路径，全程不执行探测命令。
func wslExePath() (string, error) {
	if wslServiceEnabled("WslService") {
		for _, env := range []string{"ProgramW6432", "ProgramFiles"} {
			dir := os.Getenv(env)
			if filepath.IsAbs(dir) {
				exe := filepath.Join(dir, "WSL", "wsl.exe")
				if wslRuntimeFileExists(exe) {
					return exe, nil
				}
			}
		}
	}
	if wslServiceEnabled("LxssManager") && wslInboxServiceDLLExists() {
		dir, err := windows.GetSystemDirectory()
		if err != nil {
			return "", err
		}
		exe := filepath.Join(dir, "wsl.exe")
		if wslRuntimeFileExists(exe) {
			return exe, nil
		}
	}
	return "", errWSLNotInstalled
}

func wslRuntimeFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func wslInboxServiceDLLExists() bool {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\LxssManager\Parameters`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	dll, valueType, err := key.GetStringValue("ServiceDll")
	if err != nil {
		return false
	}
	if valueType == registry.EXPAND_SZ {
		dll, err = registry.ExpandString(dll)
		if err != nil {
			return false
		}
	}
	return filepath.IsAbs(dll) && wslRuntimeFileExists(dll)
}

func wslServiceEnabled(name string) bool {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+name, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	start, _, err := key.GetIntegerValue("Start")
	return err == nil && (start == windows.SERVICE_AUTO_START || start == windows.SERVICE_DEMAND_START)
}
