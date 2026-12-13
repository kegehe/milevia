//go:build windows

package app

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows/registry"
)

// wslInstalled 判断本机是否**真正安装**了 WSL，而不是只看 System32 里那个常驻的 wsl.exe 存根。
//
// 背景：现代 Windows 的 C:\Windows\System32\wsl.exe 是个存根，即使 WSL 完全没装也存在。
// 未安装时执行它会弹出交互式“按任意键安装适用于 Linux 的 Windows 子系统…（60s 超时）”。
// 对不使用 WSL 的机器，这是纯骚扰；所以拉起 wsl.exe 之前必须先过这道检查。
//
// 判定为“已安装”的廉价本地证据（任一成立即可，均无需提权）：
//   - Store/MSIX 版 WSL 的实装位置 %ProgramFiles%\WSL\wsl.exe 存在；
//   - 当前用户已注册至少一个 WSL 发行版（HKCU\...\Lxss 下有子键，覆盖 inbox 可选功能版）。
//
// WSL 已装但尚无发行版时，Program Files 检查仍为真；此时 `wsl.exe --list` 只返回空列表、
// 不会弹安装提示，属正常路径。
func wslInstalled() bool {
	for _, env := range []string{"ProgramFiles", "ProgramW6432"} {
		if dir := os.Getenv(env); dir != "" {
			if info, err := os.Stat(filepath.Join(dir, "WSL", "wsl.exe")); err == nil && !info.IsDir() {
				return true
			}
		}
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Lxss`, registry.READ)
	if err != nil {
		return false
	}
	defer key.Close()
	names, err := key.ReadSubKeyNames(0)
	if err != nil {
		return false
	}
	for _, name := range names {
		distro, err := registry.OpenKey(key, name, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		distroName, _, err := distro.GetStringValue("DistributionName")
		distro.Close()
		if err == nil && distroName != "" {
			return true
		}
	}
	return false
}
