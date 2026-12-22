//go:build windows

package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func projectBotCargoPreflight(ctx context.Context) error {
	if _, err := projectBotCargoVendor(); err != nil {
		return errors.Join(errProjectBotPreflight, err)
	}
	if _, err := projectBotRustToolchain(ctx, os.TempDir()); err != nil {
		return errors.Join(errProjectBotPreflight, err)
	}
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if _, _, _, err := projectBotWindowsRustSDK(ctx, os.TempDir(), arch); err != nil {
		return errors.Join(errProjectBotPreflight, err)
	}
	return nil
}

func prepareBotWindowsCargo(ctx context.Context, stage, temp string, args, env []string) (string, []string, []string, error) {
	source, err := projectBotCargoVendor()
	if err != nil {
		return "", nil, nil, err
	}
	rust, err := projectBotRustToolchain(ctx, temp)
	if err != nil {
		return "", nil, nil, err
	}
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if arch == "" {
		return "", nil, nil, errors.New("Bot 的 Cargo 验证需要 x64 或 ARM64 的 Windows MSVC 工具链")
	}
	platform := map[string]string{"x64": "x86_64-pc-windows-msvc", "arm64": "aarch64-pc-windows-msvc"}[arch]
	vc, sdk, sdkVersion, err := projectBotWindowsRustSDK(ctx, temp, arch)
	if err != nil {
		return "", nil, nil, err
	}
	bin := filepath.Join(stage, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		return "", nil, nil, err
	}
	entries, err := os.ReadDir(filepath.Join(rust, "bin"))
	if err != nil {
		return "", nil, nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "cargo.exe" || name == "rustc.exe" || name == "rustdoc.exe" || strings.HasSuffix(name, ".dll") {
			if err := ctx.Err(); err != nil {
				return "", nil, nil, err
			}
			if err := copyProjectBotToolFileWithin(filepath.Join(rust, "bin", name), filepath.Join(bin, name), 384<<20); err != nil {
				return "", nil, nil, err
			}
		}
	}
	vcBin := filepath.Join(stage, "msvc", "bin")
	vcLib := filepath.Join(stage, "msvc", "lib")
	vcInclude := filepath.Join(stage, "msvc", "include")
	sdkLib := filepath.Join(stage, "sdk", "lib")
	sdkInclude := filepath.Join(stage, "sdk", "include")
	trees := [][2]string{
		{filepath.Join(rust, "lib", "rustlib", platform), filepath.Join(stage, "lib", "rustlib", platform)},
		{filepath.Join(vc, "bin", "Host"+arch, arch), vcBin},
		{filepath.Join(vc, "lib", arch), vcLib},
		{filepath.Join(vc, "include"), vcInclude},
		{filepath.Join(sdk, "Lib", sdkVersion, "um", arch), filepath.Join(sdkLib, "um")},
		{filepath.Join(sdk, "Lib", sdkVersion, "ucrt", arch), filepath.Join(sdkLib, "ucrt")},
		{filepath.Join(sdk, "Include", sdkVersion, "ucrt"), filepath.Join(sdkInclude, "ucrt")},
		{filepath.Join(sdk, "Include", sdkVersion, "shared"), filepath.Join(sdkInclude, "shared")},
		{filepath.Join(sdk, "Include", sdkVersion, "um"), filepath.Join(sdkInclude, "um")},
	}
	for _, tree := range trees {
		if err := copyProjectBotToolTree(ctx, tree[0], tree[1], func(name string, entry fs.DirEntry) bool {
			return entry.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".pdb")
		}); err != nil {
			return "", nil, nil, fmt.Errorf("无法准备 Cargo 隔离工具链: %w", err)
		}
	}
	cargoArgs := []string{"--offline", "--locked"}
	if source != "" {
		vendor := filepath.Join(stage, "vendor")
		if err := copyProjectBotToolTreeWithin(ctx, source, vendor, nil, 2<<30); err != nil {
			return "", nil, nil, fmt.Errorf("无法准备 Cargo 离线依赖: %w", err)
		}
		cargoArgs = append(cargoArgs, "--config", `source.crates-io.replace-with="milevia-bot-vendor"`,
			"--config", "source.milevia-bot-vendor.directory="+strconv.Quote(filepath.ToSlash(vendor)))
	}
	cargoArgs = append(cargoArgs, args[0], "--jobs", "2")
	cargoArgs = append(cargoArgs, args[1:]...)
	link := filepath.Join(vcBin, "link.exe")
	env = managedCLIEnvironment(nil, env, "Path="+strings.Join([]string{bin, vcBin, filepath.Join(os.Getenv("SystemRoot"), "System32")}, ";"),
		"LIB="+strings.Join([]string{vcLib, filepath.Join(sdkLib, "ucrt"), filepath.Join(sdkLib, "um")}, ";"),
		"INCLUDE="+strings.Join([]string{vcInclude, filepath.Join(sdkInclude, "ucrt"), filepath.Join(sdkInclude, "shared"), filepath.Join(sdkInclude, "um")}, ";"),
		"CC="+filepath.Join(vcBin, "cl.exe"), "CXX="+filepath.Join(vcBin, "cl.exe"), "AR="+filepath.Join(vcBin, "lib.exe"),
		"RUSTC="+filepath.Join(bin, "rustc.exe"), "CARGO_HOME="+filepath.Join(temp, "cargo-home"), "CARGO_TARGET_DIR="+filepath.Join(temp, "cargo-target"),
		"CARGO_NET_OFFLINE=true", "CARGO_INCREMENTAL=0", "CARGO_TARGET_"+strings.ToUpper(strings.ReplaceAll(platform, "-", "_"))+"_LINKER="+link)
	return filepath.Join(bin, "cargo.exe"), cargoArgs, env, nil
}

func projectBotRustToolchain(ctx context.Context, dir string) (string, error) {
	cargo, _ := exec.LookPath("cargo.exe")
	if rustup, err := exec.LookPath("rustup.exe"); err == nil {
		cmd := exec.CommandContext(ctx, rustup, "which", "cargo")
		cmd.Dir = dir // Discover from the host, outside the candidate's rust-toolchain configuration.
		if output, err := cmd.Output(); err == nil {
			cargo = strings.TrimSpace(string(output))
		}
	}
	if !filepath.IsAbs(cargo) || !fileExists(filepath.Join(filepath.Dir(cargo), "rustc.exe")) {
		return "", errors.New("Cargo 验证环境未就绪：需要本机 Rust 和 Cargo 工具链")
	}
	return filepath.Dir(filepath.Dir(cargo)), nil
}

func projectBotWindowsRustSDK(ctx context.Context, dir, arch string) (string, string, string, error) {
	programFiles := os.Getenv("ProgramFiles(x86)")
	if programFiles == "" {
		programFiles = os.Getenv("ProgramFiles")
	}
	vc := strings.TrimSpace(os.Getenv("VCToolsInstallDir"))
	if vc == "" {
		vswhere := filepath.Join(programFiles, "Microsoft Visual Studio", "Installer", "vswhere.exe")
		cmd := exec.CommandContext(ctx, vswhere, "-latest", "-products", "*", "-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "-property", "installationPath", "-utf8")
		cmd.Dir = dir
		if output, err := cmd.Output(); err == nil {
			install := strings.TrimSpace(string(output))
			if filepath.IsAbs(install) {
				if version, err := os.ReadFile(filepath.Join(install, "VC", "Auxiliary", "Build", "Microsoft.VCToolsVersion.default.txt")); err == nil {
					vc = filepath.Join(install, "VC", "Tools", "MSVC", strings.TrimSpace(string(version)))
				}
			}
		}
	}
	if !filepath.IsAbs(vc) || !fileExists(filepath.Join(vc, "bin", "Host"+arch, arch, "link.exe")) {
		return "", "", "", errors.New("Cargo 验证环境未就绪：找不到 Visual Studio C++ Build Tools")
	}
	sdk := strings.TrimSpace(os.Getenv("WindowsSdkDir"))
	if sdk == "" {
		sdk = filepath.Join(programFiles, "Windows Kits", "10")
	}
	versions, _ := os.ReadDir(filepath.Join(sdk, "Lib"))
	for i := len(versions) - 1; i >= 0; i-- {
		version := versions[i].Name()
		if filepath.IsAbs(sdk) && fileExists(filepath.Join(sdk, "Lib", version, "um", arch, "kernel32.lib")) &&
			fileExists(filepath.Join(sdk, "Lib", version, "ucrt", arch, "ucrt.lib")) {
			return vc, sdk, version, nil
		}
	}
	return "", "", "", errors.New("Cargo 验证环境未就绪：找不到 Windows SDK 的链接库")
}
