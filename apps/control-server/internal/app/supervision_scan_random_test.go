package app

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 随机树上的确定性检查：同一棵树、同样的忽略/粘性范围，两次采集必须
// 完全一致；清单里不能有重复路径；粘性路径要么有一条缺口，要么被已排除/已忽略的
// 祖先覆盖。预判开启与关闭（退回运行计数）各跑一半。
func TestSupervisionSnapshotIsDeterministicOnRandomTrees(t *testing.T) {
	names := []string{"a", "B", "c.txt", "d.go", "e.pyc", "f-wal", "AGENTS.md", "claude.md", "Agents.MD", ".env", "id_rsa", "secrets.json", "dist", "__pycache__", "node_modules", "data", "sub", "thumb"}
	ignoreNames := []string{"data", "sub", "thumb"}
	previous := supervisionMeasureProbeLimit
	defer func() { supervisionMeasureProbeLimit = previous }()
	for iteration := 0; iteration < 150; iteration++ {
		rng := rand.New(rand.NewSource(int64(20261211 + iteration)))
		if iteration%2 == 1 {
			supervisionMeasureProbeLimit = -1
		} else {
			supervisionMeasureProbeLimit = previous
		}
		root := t.TempDir()
		var dirs []string
		var build func(rel string, depth int)
		build = func(rel string, depth int) {
			for i := rng.Intn(6); i > 0; i-- {
				name := names[rng.Intn(len(names))]
				makeDir := depth < 4 && rng.Intn(3) == 0
				if makeDir && (supervisionIsRule(name) || supervisionSnapshotExclusion(name, true) != "") {
					makeDir = false // 目录不能叫规则名/敏感名：那是既有的硬失败场景。
				}
				child := path.Join(rel, name)
				full := filepath.Join(root, filepath.FromSlash(child))
				if _, err := os.Lstat(full); err == nil {
					continue
				}
				if makeDir {
					if err := os.MkdirAll(full, 0755); err != nil {
						t.Fatal(err)
					}
					dirs = append(dirs, child)
					build(child, depth+1)
					continue
				}
				if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(fmt.Sprintf("content-%d", rng.Intn(3))), 0644); err != nil {
					t.Fatal(err)
				}
			}
		}
		build(".", 0)
		ignores := []string{}
		for _, name := range ignoreNames {
			if rng.Intn(3) == 0 {
				ignores = append(ignores, name)
			}
		}
		sticky := []string{}
		for i := rng.Intn(4); i > 0; i-- {
			switch rng.Intn(4) {
			case 0:
				if len(dirs) > 0 {
					sticky = append(sticky, dirs[rng.Intn(len(dirs))])
				}
			case 1:
				sticky = append(sticky, "ghost")
			case 2:
				sticky = append(sticky, "data/ghost")
			default:
				if len(dirs) > 0 {
					sticky = append(sticky, path.Join(dirs[rng.Intn(len(dirs))], "ghost"))
				}
			}
		}
		a := snapshotAdmissionForTest(t, root)
		storage := t.TempDir()
		ctx := context.Background()
		one, err := collectSupervisionWorkspaceSticky(ctx, a, storage, ignores, sticky)
		if err != nil {
			t.Fatalf("iteration %d: collect: %v (ignores=%v sticky=%v)", iteration, err, ignores, sticky)
		}
		two, err := collectSupervisionWorkspaceSticky(ctx, a, storage, ignores, sticky)
		if err != nil {
			t.Fatalf("iteration %d: second collect: %v (ignores=%v sticky=%v)", iteration, err, ignores, sticky)
		}
		if one.RevisionID != two.RevisionID || one.RulesHash != two.RulesHash {
			t.Fatalf("iteration %d: non-deterministic (ignores=%v sticky=%v)", iteration, ignores, sticky)
		}
		seen := map[string]bool{}
		excluded := []string{}
		for _, entry := range one.Manifest.Entries {
			key := entry.Path
			if runtime.GOOS == "windows" {
				key = strings.ToLower(key)
			}
			if seen[key] {
				t.Fatalf("iteration %d: duplicate entry %q (ignores=%v sticky=%v)", iteration, entry.Path, ignores, sticky)
			}
			seen[key] = true
			if entry.Kind == "excluded" {
				excluded = append(excluded, entry.Path)
			}
		}
		for _, name := range sticky {
			windows := supervisionManifestWindows(one.Manifest)
			covered := supervisionSnapshotIgnored(name, excluded, windows) || supervisionSnapshotIgnored(name, ignores, windows)
			for parent := path.Dir(name); !covered && parent != "."; parent = path.Dir(parent) {
				covered = supervisionSnapshotIgnored(parent, ignores, windows) || supervisionSnapshotIgnored(parent, sticky, windows) || supervisionGeneratedPath(parent, true) || supervisionSnapshotExclusion(parent, true) != ""
			}
			if !covered {
				// 仍存在但不再是被排除的目录（被换成文件、生成产物目录）：按实际类型处理，
				// 本来就没有缺口条目；与原基线不同会如实产生漂移。
				if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); err == nil {
					covered = true
				}
			}
			if !covered {
				t.Fatalf("iteration %d: sticky %q has no gap entry (ignores=%v sticky=%v entries=%v)", iteration, name, ignores, sticky, excluded)
			}
		}
		if len(one.Blobs) != countGapFreeFiles(one.Manifest) {
			// 正文表只保留被引用的文件；重复内容只存一份，所以这里只要求不超。
			if len(one.Blobs) > countGapFreeFiles(one.Manifest) {
				t.Fatalf("iteration %d: %d blobs for %d files", iteration, len(one.Blobs), countGapFreeFiles(one.Manifest))
			}
		}
	}
}

func countGapFreeFiles(manifest supervisionWorkspaceManifest) int {
	count := 0
	for _, entry := range manifest.Entries {
		if entry.Kind == "file" && entry.Gap == "" {
			count++
		}
	}
	return count
}
