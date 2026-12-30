package app

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

//go:embed github-cli-release.json
var githubCLIReleaseJSON []byte

type githubCLIArchive struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

var githubCLIRelease = func() (release struct {
	Version      string           `json:"version"`
	Mirror       string           `json:"mirror"`
	WindowsAMD64 githubCLIArchive `json:"windowsAmd64"`
}) {
	if err := json.Unmarshal(githubCLIReleaseJSON, &release); err != nil {
		panic(err)
	}
	return release
}()

func (s *Server) managedGitHubCLIEnabled() bool {
	return runtime.GOOS == "windows" && runtime.GOARCH == "amd64" &&
		s.config.Mode == "desktop-api" && filepath.IsAbs(s.config.DataDir)
}

func (s *Server) canInstallGitHubCLI(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback() &&
		s.managedGitHubCLIEnabled() && s.validDesktopSession(r)
}

func (s *Server) managedGitHubCLIPath() string {
	return filepath.Join(s.config.DataDir, "tools", "gh", githubCLIRelease.Version, "gh.exe")
}

func githubCLIFileExists(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func (s *Server) managedGitHubCLINeedsRepair(path string, err error) bool {
	const (
		badWindowsExecutable = syscall.Errno(193) // ERROR_BAD_EXE_FORMAT
		wrongWindowsMachine  = syscall.Errno(216) // ERROR_EXE_MACHINE_TYPE_MISMATCH
	)
	return s.managedGitHubCLIEnabled() && strings.EqualFold(path, s.managedGitHubCLIPath()) &&
		(errors.Is(err, os.ErrNotExist) || errors.Is(err, badWindowsExecutable) || errors.Is(err, wrongWindowsMachine))
}

var errGitHubCLIIntegrity = errors.New("GitHub CLI 下载包校验失败")

type githubCLIProgress func(phase string, downloaded, total int64)

func (s *Server) installGitHubCLI(ctx context.Context, progress githubCLIProgress) error {
	target := filepath.Dir(s.managedGitHubCLIPath())
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	name := "gh_" + githubCLIRelease.Version + "_windows_amd64.zip"
	sources := []string{
		githubCLIRelease.Mirror + "/" + name,
		"https://github.com/cli/cli/releases/download/v" + githubCLIRelease.Version + "/" + name,
	}
	archive := filepath.Join(stage, "gh.zip")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = 15 * time.Second
	client := &http.Client{
		Transport: transport,
		Timeout:   3 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			switch req.URL.Host {
			case "keyanjia.info:8443", "github.com", "release-assets.githubusercontent.com":
				if req.URL.Scheme == "https" && req.URL.User == nil && len(via) < 5 {
					return nil
				}
			}
			return errors.New("GitHub CLI 下载跳转到了意外的地址")
		},
	}
	if err := downloadGitHubCLI(ctx, client, sources, archive, githubCLIRelease.WindowsAMD64, progress); err != nil {
		return err
	}
	bin := filepath.Join(stage, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		return err
	}
	if err := extractGitHubCLI(archive, bin); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, filepath.Join(bin, "gh.exe"), "--version")
	configureGitHubCommand(cmd)
	output, err := cmd.Output()
	if err != nil || !strings.HasPrefix(string(output), "gh version "+githubCLIRelease.Version+" ") {
		return errors.New("下载的 GitHub CLI 无法运行")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publishGitHubCLIFiles(bin, target)
}

func publishGitHubCLIFiles(staged, target string) error {
	// Publish the executable last. A previous installation may have left
	// the directory and license behind after its executable was removed.
	if err := os.MkdirAll(target, 0o700); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(staged, "LICENSE"), filepath.Join(target, "LICENSE")); err != nil {
		return err
	}
	return os.Rename(filepath.Join(staged, "gh.exe"), filepath.Join(target, "gh.exe"))
}

func downloadGitHubCLI(ctx context.Context, client *http.Client, sources []string, path string, archive githubCLIArchive, progress githubCLIProgress) error {
	var lastErr error
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress("downloading", 0, archive.Size)
		err := downloadGitHubCLIArchive(ctx, client, source, path, archive, progress)
		if err == nil {
			return nil
		}
		// Preserve an integrity failure if the alternate source is unavailable.
		if !errors.Is(lastErr, errGitHubCLIIntegrity) {
			lastErr = err
		}
	}
	return lastErr
}

func downloadGitHubCLIArchive(ctx context.Context, client *http.Client, source, path string, archive githubCLIArchive, progress githubCLIProgress) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub CLI 下载返回 HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != archive.Size {
		return errGitHubCLIIntegrity
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	written := int64(0)
	report := func(chunk []byte) (int, error) {
		written += int64(len(chunk))
		progress("downloading", min(written, archive.Size), archive.Size)
		return len(chunk), nil
	}
	_, copyErr := io.Copy(io.MultiWriter(file, hash, githubCLIProgressWriter(report)), io.LimitReader(resp.Body, archive.Size+1))
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	progress("verifying", 0, 0)
	if written != archive.Size || hex.EncodeToString(hash.Sum(nil)) != archive.SHA256 {
		return errGitHubCLIIntegrity
	}
	return nil
}

type githubCLIProgressWriter func([]byte) (int, error)

func (write githubCLIProgressWriter) Write(data []byte) (int, error) { return write(data) }

func extractGitHubCLI(path, dest string) error {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer reader.Close()
	if len(reader.File) != 2 {
		return errors.New("GitHub CLI 压缩包结构异常")
	}
	for _, file := range reader.File {
		var maxSize int64
		switch file.Name {
		case "LICENSE":
			maxSize = 8 << 10
		case "bin/gh.exe":
			maxSize = 64 << 20
		default:
			return errors.New("GitHub CLI 压缩包包含未知文件")
		}
		if !file.Mode().IsRegular() || file.UncompressedSize64 > uint64(maxSize) || file.UncompressedSize64 == 0 {
			return errors.New("GitHub CLI 压缩包文件无效")
		}
		if err := extractGitHubCLIFile(file, filepath.Join(dest, filepath.Base(file.Name)), maxSize); err != nil {
			return err
		}
	}
	return nil
}

func extractGitHubCLIFile(file *zip.File, dest string, maxSize int64) error {
	input, err := file.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	size, copyErr := io.Copy(output, io.LimitReader(input, maxSize+1))
	if size != int64(file.UncompressedSize64) {
		copyErr = errors.Join(copyErr, errors.New("GitHub CLI 解压文件大小不符"))
	}
	return errors.Join(copyErr, output.Close())
}
