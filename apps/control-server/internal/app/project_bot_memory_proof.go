package app

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const projectMemoryNodeProtocol = "windows-appcontainer-node-tap-v1"

type projectMemoryScope struct {
	Path    string `json:"path,omitempty"`
	Runtime string `json:"runtime,omitempty"`
	Files   string `json:"files,omitempty"`
}

func parseProjectMemoryScope(raw string) (scope projectMemoryScope) {
	_ = json.Unmarshal([]byte(raw), &scope)
	return
}

func projectMemoryDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func projectMemoryWorkspace(project Project) string {
	if project.Path == "" {
		return ""
	}
	root, err := filepath.Abs(project.Path)
	if err != nil {
		return ""
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return ""
	}
	if runtime.GOOS == "windows" {
		root = strings.ToLower(root)
	}
	return projectMemoryKey(project.ID, project.Runner, root, projectMemoryDirectoryIdentity(info))
}

func projectMemoryNodePath(command projectBotCheckCommand) string {
	if command.Program != "node" || len(command.Args) < 2 || len(command.Args) > 4 || command.Args[0] != "--test" {
		return ""
	}
	for _, flag := range command.Args[1 : len(command.Args)-1] {
		switch flag {
		case "--test-isolation=none", "--experimental-test-isolation=none", "--test-reporter=tap":
		default:
			return ""
		}
	}
	file := strings.TrimPrefix(filepath.ToSlash(command.Args[len(command.Args)-1]), "./")
	if file == "" || strings.HasPrefix(file, "-") || strings.ContainsAny(file, ":*?[]\r\n") || strings.HasPrefix(file, "/") || path.Clean(file) != file || file == ".." || strings.HasPrefix(file, "../") {
		return ""
	}
	switch strings.ToLower(path.Ext(file)) {
	case ".js", ".cjs", ".mjs":
	default:
		return ""
	}
	dir := filepath.ToSlash(command.Directory)
	if dir == "" {
		dir = "."
	}
	if path.Clean(dir) != dir || strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, ":\r\n") || dir == ".." || strings.HasPrefix(dir, "../") {
		return ""
	}
	entry := path.Join(dir, file)
	if !projectBotMaterialPath(entry) || projectMemoryText(entry) != entry {
		return ""
	}
	return entry
}

func projectMemoryFileDigest(root *os.Root, name string, limit int64) (string, bool) {
	file, err := root.Open(filepath.FromSlash(name))
	if os.IsNotExist(err) {
		return "missing", true
	}
	if err != nil {
		return "", false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return "", false
	}
	hash := sha256.New()
	count, err := io.Copy(hash, io.LimitReader(file, limit+1))
	return hex.EncodeToString(hash.Sum(nil)), err == nil && count == info.Size()
}

type projectMemoryScopeFile struct {
	name  string
	limit int64
}

func projectMemoryScopeFiles(entry string) []projectMemoryScopeFile {
	if !projectBotMaterialPath(entry) {
		return nil
	}
	files := []projectMemoryScopeFile{{entry, 1 << 20}}
	for directory, depth := path.Dir(entry), 0; ; directory, depth = path.Dir(directory), depth+1 {
		if depth > 12 {
			return nil
		}
		for _, config := range []string{"package.json", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", ".npmrc", "tsconfig.json", "jsconfig.json"} {
			files = append(files, projectMemoryScopeFile{path.Join(directory, config), 4 << 20})
		}
		if directory == "." {
			return files
		}
	}
}

func projectMemoryFingerprint(files []projectMemoryScopeFile, hashes map[string]string) string {
	if len(files) == 0 || hashes[files[0].name] == "" || hashes[files[0].name] == "missing" {
		return ""
	}
	parts := []string{files[0].name, hashes[files[0].name]}
	for _, file := range files[1:] {
		digest := hashes[file.name]
		if digest == "" {
			digest = "missing"
		}
		parts = append(parts, file.name, digest)
	}
	return projectMemoryKey(parts...)
}

func projectMemoryFiles(root, entry string) string {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer dir.Close()
	files := projectMemoryScopeFiles(entry)
	hashes := make(map[string]string, len(files))
	for _, file := range files {
		digest, ok := projectMemoryFileDigest(dir, file.name, file.limit)
		if !ok {
			return ""
		}
		hashes[file.name] = digest
	}
	return projectMemoryFingerprint(files, hashes)
}

// Snapshot checks use the same pinned revision and visible candidate as
// read_file. The on-disk working tree can differ from both.
func (b *projectBotBridge) projectMemorySnapshot(ctx context.Context) func(string) string {
	baseline := b.baseline()
	var overlay map[string]projectBotFile
	var loadErr error
	checked := make(map[string]string)
	overlayLoaded := !b.turn.Assignment.Code
	return func(entry string) string {
		if value, ok := checked[entry]; ok {
			return value
		}
		if !overlayLoaded {
			overlayLoaded = true
			var candidate projectBotCandidate
			candidate, loadErr = b.readCandidate(ctx, "")
			if loadErr == nil {
				overlay, loadErr = projectBotOverlay(ctx, b.server.db, b.turn.Assignment.ID, candidate.Parent, candidate.ID)
			}
		}
		if loadErr != nil || ctx.Err() != nil {
			return ""
		}
		value := projectMemorySnapshotFingerprint(ctx, baseline, overlay, entry)
		checked[entry] = value
		return value
	}
}

func projectMemorySnapshotFingerprint(ctx context.Context, baseline projectBotBaseline, overlay map[string]projectBotFile, entry string) string {
	files := projectMemoryScopeFiles(entry)
	if len(files) == 0 {
		return ""
	}
	hashes := make(map[string]string, len(files))
	unresolved := make([]projectMemoryScopeFile, 0, len(files))
	for _, file := range files {
		if fromOverlay, ok := overlay[strings.ToLower(file.name)]; ok {
			if fromOverlay.Path != file.name || int64(len(fromOverlay.Data)) > file.limit {
				return ""
			}
			hashes[file.name] = fromOverlay.hash()
		} else {
			unresolved = append(unresolved, file)
		}
	}
	if id := baseline.folderID(); id != "" {
		for _, file := range unresolved {
			stored, err := baseline.folderFile(ctx, id, file.name, int(file.limit))
			if err != nil {
				return ""
			}
			hashes[file.name] = stored.hash()
		}
	} else if len(unresolved) > 0 && !projectMemoryGitHashes(ctx, baseline, unresolved, hashes) {
		return ""
	}
	return projectMemoryFingerprint(files, hashes)
}

// Use the same tree as the Windows verifier so a differently cased path
// cannot be mistaken for a missing configuration file. Read the matching
// blobs in one process, independently of checkout filters.
func projectMemoryGitHashes(ctx context.Context, baseline projectBotBaseline, files []projectMemoryScopeFile, hashes map[string]string) bool {
	tree, err := projectBotTree(ctx, baseline.path, baseline.revision)
	if err != nil {
		return false
	}
	wanted := make(map[string]projectMemoryScopeFile, len(files))
	for _, file := range files {
		wanted[strings.ToLower(file.name)] = file
	}
	type blob struct {
		projectMemoryScopeFile
		oid string
	}
	var blobs []blob
	var input strings.Builder
	for _, entry := range tree {
		file, ok := wanted[strings.ToLower(entry.name)]
		if !ok {
			continue
		}
		if entry.name != file.name {
			return false
		}
		blobs = append(blobs, blob{file, entry.oid})
		input.WriteString(entry.oid + "\n")
	}
	if len(blobs) == 0 {
		return true
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "cat-file", "--batch")
	cmd.Dir, cmd.Env, cmd.Stdin = baseline.path, projectBotGitEnv(), strings.NewReader(input.String())
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	if err = cmd.Start(); err != nil {
		return false
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	}()
	reader := bufio.NewReader(out)
	for _, blob := range blobs {
		line, err := reader.ReadString('\n')
		fields := strings.Fields(line)
		if err != nil || len(fields) != 3 || fields[0] != blob.oid || fields[1] != "blob" {
			return false
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > blob.limit {
			return false
		}
		digest := sha256.New()
		if _, err = io.CopyN(digest, reader, size); err != nil {
			return false
		}
		if end, err := reader.ReadByte(); err != nil || end != '\n' {
			return false
		}
		hashes[blob.name] = hex.EncodeToString(digest.Sum(nil))
	}
	if _, err = reader.ReadByte(); err != io.EOF {
		return false
	}
	err = cmd.Wait()
	waited = true
	return err == nil
}

// The sandbox hashes the bytes it stages. Compare that observation with the
// host executable selected by the same PATH resolver.
func projectMemoryExecutable(file string) string {
	root, err := os.OpenRoot(filepath.Dir(file))
	if err != nil {
		return ""
	}
	defer root.Close()
	digest, ok := projectMemoryFileDigest(root, filepath.Base(file), 160<<20)
	if !ok || digest == "missing" {
		return ""
	}
	return projectMemoryRuntimeID(digest)
}

func projectMemoryRuntimeID(digest string) string {
	return projectMemoryKey(projectMemoryNodeProtocol, runtime.GOARCH, digest)
}

var projectMemoryHostNode struct {
	sync.Mutex
	path   string
	info   os.FileInfo
	digest string
}

func readProjectMemoryHostNode() string   { return projectMemoryHostRuntime(true) }
func cachedProjectMemoryHostNode() string { return projectMemoryHostRuntime(false) }

func projectMemoryHostRuntime(refresh bool) string {
	binary, err := exec.LookPath("node.exe")
	if err != nil {
		return ""
	}
	info, err := os.Stat(binary)
	if err != nil {
		return ""
	}
	projectMemoryHostNode.Lock()
	cached := projectMemoryHostNode.info
	if cached != nil && projectMemoryHostNode.path == binary && os.SameFile(info, cached) && info.Size() == cached.Size() && info.ModTime().Equal(cached.ModTime()) {
		digest := projectMemoryHostNode.digest
		projectMemoryHostNode.Unlock()
		return digest
	}
	projectMemoryHostNode.Unlock()
	if !refresh {
		return ""
	}
	digest := projectMemoryExecutable(binary)
	projectMemoryHostNode.Lock()
	projectMemoryHostNode.info, projectMemoryHostNode.path, projectMemoryHostNode.digest = info, binary, digest
	projectMemoryHostNode.Unlock()
	return digest
}

var projectMemoryTAP = regexp.MustCompile(`(?m)^TAP version 13\r?$`)
var projectMemoryTAPFooter = regexp.MustCompile(`(?:^|\n)# tests ([0-9]+)\r?\n# suites [0-9]+\r?\n# pass ([0-9]+)\r?\n# fail ([0-9]+)\r?\n# cancelled [0-9]+\r?\n# skipped [0-9]+\r?\n# todo [0-9]+\r?\n# duration_ms [0-9.]+\s*$`)
var projectMemorySpecFooter = regexp.MustCompile(`(?:^|\n)ℹ tests ([0-9]+)\r?\nℹ suites [0-9]+\r?\nℹ pass ([0-9]+)\r?\nℹ fail ([0-9]+)\r?\nℹ cancelled [0-9]+\r?\nℹ skipped [0-9]+\r?\nℹ todo [0-9]+\r?\nℹ duration_ms [0-9.]+\s*$`)

func projectMemoryNodeVerdict(state, stdout string) string {
	count := projectMemorySpecFooter.FindStringSubmatch(stdout)
	if count == nil && projectMemoryTAP.MatchString(stdout) {
		count = projectMemoryTAPFooter.FindStringSubmatch(stdout)
	}
	if count == nil {
		return ""
	}
	total, totalErr := strconv.Atoi(count[1])
	passed, passErr := strconv.Atoi(count[2])
	failed, failErr := strconv.Atoi(count[3])
	if totalErr != nil || passErr != nil || failErr != nil || total <= 0 || passed > total || failed > total-passed {
		return ""
	}
	if state == "passed" && passed > 0 && failed == 0 {
		return state
	}
	if state == "failed" && failed > 0 {
		return state
	}
	return ""
}

func (b *projectBotBridge) prepareProjectMemoryProof(ctx context.Context, check, work, runtimeID string, command projectBotCheckCommand) bool {
	entry := projectMemoryNodePath(command)
	if entry == "" || b.project.ID == "" {
		return false
	}
	state, err := readProjectMemoryState(ctx, b.server.db, b.project.ID)
	if err != nil || !state.Enabled || state.Workspace == "" || state.Workspace != projectMemoryWorkspace(b.project) {
		return false
	}
	scope := projectMemoryScope{Path: entry, Runtime: runtimeID, Files: projectMemoryFiles(work, entry)}
	if scope.Runtime == "" || scope.Files == "" {
		log.Printf("[project bot memory] cannot fingerprint sandbox runtime=%t files=%t", scope.Runtime != "", scope.Files != "")
		return false
	}
	result, err := b.server.db.ExecContext(ctx, `insert into project_bot_memory_proofs(check_id,project_id,epoch,workspace,snapshot,scope,topic,created_at)
select k.id,m.project_id,m.epoch,m.workspace,?, ?, ?, ?
from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
join project_bot_assignments a on a.id=c.assignment_id join project_bot_memory_state m on m.project_id=a.project_id
join project_bot_settings s on s.project_id=a.project_id
where k.id=? and m.project_id=? and m.enabled=1 and m.epoch=? and k.created_at>=m.since and s.enabled=1
on conflict(check_id) do nothing`,
		b.revision, projectMemoryJSON(scope), projectMemoryKey("node", entry), time.Now().UTC(), check, b.project.ID, state.Epoch)
	if err != nil {
		log.Printf("[project bot memory] record proof: %v", err)
		return false
	}
	count, _ := result.RowsAffected()

	return count == 1
}

func (b *projectBotBridge) settleProjectMemoryProof(ctx context.Context, check, state, stdout string) {
	verdict := projectMemoryNodeVerdict(state, stdout)
	if verdict == "" {
		return
	}
	_, _ = b.server.db.ExecContext(ctx, `update project_bot_memory_proofs set verdict=? where check_id=?`, verdict, check)
	b.server.wakeProjectMemory()
}
