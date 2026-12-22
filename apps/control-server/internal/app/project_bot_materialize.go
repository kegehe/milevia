package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const projectBotTreeLimit = 256 << 20

type projectBotTreeEntry struct {
	name       string
	oid        string
	executable bool
}

func projectBotTree(ctx context.Context, dir, revision string) ([]projectBotTreeEntry, error) {
	if !projectBotGitID.MatchString(revision) {
		return nil, errors.New("项目缺少可读取的固定基线")
	}
	data, err := projectBotGit(ctx, dir, 8<<20, "ls-tree", "-rz", "--full-tree", revision)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	entries := make([]projectBotTreeEntry, 0, 256)
	for record := range strings.SplitSeq(string(data), "\x00") {
		if record == "" {
			continue
		}
		metadata, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(metadata)
		if !ok || len(fields) != 3 || !projectBotGitID.MatchString(fields[2]) {
			return nil, errors.New("无法核对 Git 文件树")
		}
		if !botReadablePath(name) {
			continue
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			return nil, fmt.Errorf("代码验证副本暂无法复制子模块或链接：%s", name)
		}
		if !projectBotMaterialPath(name) {
			return nil, fmt.Errorf("文件不能安全复制到 Windows 验证副本：%s", name)
		}
		key := strings.ToLower(name)
		if seen[key] {
			return nil, fmt.Errorf("文件在 Windows 有大小写冲突：%s", name)
		}
		seen[key] = true
		entries = append(entries, projectBotTreeEntry{name: name, oid: fields[2], executable: fields[0] == "100755"})
		if len(entries) > 24000 {
			return nil, errors.New("项目文件数量超出验证副本上限")
		}
	}
	return entries, nil
}

func projectBotMaterialPath(name string) bool {
	// These two files are valid baseline inputs. They are not writable by the model.
	base := filepath.Base(filepath.FromSlash(name))
	if strings.EqualFold(base, ".gitmodules") || strings.EqualFold(base, ".gitattributes") {
		return projectBotEditablePath(strings.TrimSuffix(name, base) + "metadata")
	}
	return projectBotEditablePath(name)
}

// Materialize from unfiltered Git blobs. Checkout hooks, smudge commands and
// the user's uncommitted files never participate in the verification tree.
func materializeProjectBot(ctx context.Context, dir, revision string, overlay map[string]projectBotFile, destination string, executables map[string]bool) error {
	entries, err := projectBotTree(ctx, dir, revision)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "cat-file", "--batch")
	cmd.Dir, cmd.Env = dir, projectBotGitEnv()
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = input.Close()
			_ = cmd.Wait()
		}
	}()
	reader := bufio.NewReader(output)
	used := int64(0)
	directories := map[string]string{}
	for _, entry := range entries {
		key := strings.ToLower(entry.name)
		if file, ok := overlay[key]; ok {
			if file.Path != entry.name {
				return fmt.Errorf("候选文件与基线大小写冲突：%s", file.Path)
			}
			continue
		}
		if err := recordProjectBotDirectory(directories, path.Dir(entry.name)); err != nil {
			return err
		}
		if _, err := io.WriteString(input, entry.oid+"\n"); err != nil {
			return err
		}
		header, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != entry.oid || fields[1] != "blob" {
			return errors.New("Git 未返回固定提交中的文件内容")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > 64<<20 || used+size > projectBotTreeLimit {
			return errors.New("项目达到验证副本容量上限")
		}
		used += size
		if err := writeBotSnapshotFile(root, entry.name, reader, size, entry.executable); err != nil {
			return err
		}
		if footer, err := reader.ReadByte(); err != nil || footer != '\n' {
			return errors.New("Git 文件内容回执不完整")
		}
		if executables != nil && entry.executable {
			executables[entry.name] = true
		}
	}
	if err := input.Close(); err != nil {
		return err
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		return err
	}
	for _, file := range overlay {
		if file.Deleted {
			continue
		}
		size := int64(len(file.Data))
		if used+size > projectBotTreeLimit || !projectBotEditablePath(file.Path) {
			return errors.New("候选文件大小或路径无效")
		}
		if err := recordProjectBotDirectory(directories, path.Dir(file.Path)); err != nil {
			return err
		}
		used += size
		if err := writeBotSnapshotFile(root, file.Path, bytes.NewReader(file.Data), size, file.Executable); err != nil {
			return err
		}
		if executables != nil && file.Executable {
			executables[file.Path] = true
		}
	}
	return nil
}

func recordProjectBotDirectory(directories map[string]string, name string) error {
	for ; name != "."; name = path.Dir(name) {
		key := strings.ToLower(name)
		if previous, ok := directories[key]; ok {
			if previous != name {
				return fmt.Errorf("工作副本目录大小写冲突：%s 与 %s", previous, name)
			}
			return nil
		}
		directories[key] = name
	}
	return nil
}

func writeBotSnapshotFile(root *os.Root, name string, data io.Reader, size int64, executable bool) error {
	local, err := filepath.Localize(name)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(local); dir != "." {
		if err := root.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	mode := os.FileMode(0600)
	if executable {
		mode = 0700
	}
	file, err := root.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.CopyN(file, data, size)
	return errors.Join(err, file.Close())
}

func projectBotGitEnv() []string {
	return append(gitCommandEnvironment(os.Environ()), "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
}
