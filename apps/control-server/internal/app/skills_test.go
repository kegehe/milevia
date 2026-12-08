package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseSkillFrontmatter(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		wantName string
		wantDesc string
	}{
		{
			name: "normal",
			content: `---
name: frontend-design
description: Create distinctive interfaces. Use this skill when building web components.
license: Complete terms in LICENSE.txt
---

This skill guides creation of frontend interfaces.
`,
			wantName: "frontend-design",
			wantDesc: "Create distinctive interfaces. Use this skill when building web components.",
		},
		{
			name:     "multiline description with double quotes",
			content:  "---\nname: \"audit\"\ndescription: \"Audit and improve CLAUDE.md files.\"\n---\n",
			wantName: "audit",
			wantDesc: "Audit and improve CLAUDE.md files.",
		},
		{
			name:    "nested block ignored",
			content: "---\ntool:\n  name: bash\n  description: run shell\nname: bash-runner\ndescription: Run shell commands\n---\n",
			// 嵌套块后的顶层 name/description 仍需正确取到；嵌套块内 description 不应污染。
			wantName: "bash-runner",
			wantDesc: "Run shell commands",
		},
		{
			name:     "no frontmatter",
			content:  "# Just a header\nno frontmatter here\n",
			wantName: "",
			wantDesc: "",
		},
		{
			name:     "empty frontmatter, desc missing",
			content:  "---\nname: foo\n---\n",
			wantName: "foo",
			wantDesc: "",
		},
		{
			name:     "unknown key before name",
			content:  "---\nmodel: claude-4\nname: zed\ndescription: whatever\n---\n",
			wantName: "zed",
			wantDesc: "whatever",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotName, gotDesc := parseSkillFrontmatter(c.content)
			if gotName != c.wantName {
				t.Errorf("name: got %q want %q", gotName, c.wantName)
			}
			if gotDesc != c.wantDesc {
				t.Errorf("description: got %q want %q", gotDesc, c.wantDesc)
			}
		})
	}
}

// makeSkillTree 在 base 下造一个 <base>/<dir>/<name>/SKILL.md，写入合法 frontmatter。
func makeSkillTree(t *testing.T, base, parentSource, name, desc string, plugins bool) {
	t.Helper()
	dir := filepath.Join(base, parentSource)
	if plugins {
		dir = filepath.Join(base, "plugins", "marketplaces", "org", "external_plugins", "someplugin", "skills")
		// 再塞一个 .git，验证被跳过
		if err := os.MkdirAll(filepath.Join(base, "plugins", "marketplaces", "org", ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dir = filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanAndResolveLocalSkills(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}

	// 用户级：claude 一个、codex 一个。
	makeSkillTree(t, base, "user/.claude/skills", "user-skill", "Uses the user skill", false)
	makeSkillTree(t, base, "user/.codex/skills", "codex-user", "A codex user skill", false)
	// 项目级 claude，与用户级同名，应覆盖。
	makeSkillTree(t, proj, ".claude/skills", "user-skill", "PROJECT version of user-skill", false)
	makeSkillTree(t, proj, ".claude/skills", "proj-skill", "A project skill", false)
	// 插件树。
	makeSkillTree(t, base, "", "plugin-skill", "A plugin skill", true)

	roots := []skillScanRoot{}
	add := func(abs, agent, source string, plugin bool, prio int) {
		roots = append(roots, skillScanRoot{absPath: abs, agent: agent, source: source, env: "windows", pluginRoot: plugin, priority: prio})
	}
	// 优先级：user(低) < plugin(中) < project(高)。
	add(filepath.Join(base, "user/.claude/skills"), skillAgentClaude, skillSourceUser, false, 0)
	add(filepath.Join(base, "user/.codex/skills"), skillAgentCodex, skillSourceUser, false, 1)
	add(filepath.Join(base, "plugins"), skillAgentClaude, skillSourcePlugin, true, 2)
	add(filepath.Join(proj, ".claude/skills"), skillAgentClaude, skillSourceProject, false, 3)
	add(filepath.Join(proj, ".codex/skills"), skillAgentCodex, skillSourceProject, false, 4)

	scans, err := scanLocalSkills(context.Background(), roots)
	if err != nil {
		t.Fatal(err)
	}
	skills, err := resolveSkillScans(scans)
	if err != nil {
		t.Fatal(err)
	}

	// 断言：user-skill 项目版胜出；proj-skill、plugin-skill、codex-user 均在；plugin 不出现。
	byName := map[string]Skill{}
	for _, sk := range skills {
		byName[sk.Name] = sk
	}
	if got := byName["user-skill"]; got.Source != skillSourceProject || got.Description != "PROJECT version of user-skill" {
		t.Errorf("user-skill: got %+v want project source with project desc", got)
	}
	if sk, ok := byName["proj-skill"]; !ok || sk.Source != skillSourceProject {
		t.Errorf("proj-skill missing or wrong source: %+v", sk)
	}
	if sk, ok := byName["plugin-skill"]; !ok || sk.Source != skillSourcePlugin || sk.Agent != skillAgentClaude {
		t.Errorf("plugin-skill missing or wrong: %+v", sk)
	}
	if sk, ok := byName["codex-user"]; !ok || sk.Agent != skillAgentCodex || sk.Source != skillSourceUser {
		t.Errorf("codex-user missing or wrong: %+v", sk)
	}
	// 插件树不应出现 .git 目录名。
	for _, sk := range skills {
		if sk.Name == ".git" {
			t.Fatalf("plugin tree leaked .git as a skill: %+v", sk)
		}
	}
}

func TestScanSkillTreeFindsCodexSystemSkills(t *testing.T) {
	base := t.TempDir()
	makeSkillTree(t, base, ".system", "imagegen", "Create raster images", false)
	makeSkillTree(t, base, ".system", "skill-creator", "Create skills", false)

	root := skillScanRoot{absPath: base, agent: skillAgentCodex, source: skillSourceUser, env: "windows", recursive: true}
	scans, err := scanLocalSkills(context.Background(), []skillScanRoot{root})
	if err != nil {
		t.Fatal(err)
	}
	skills, err := resolveSkillScans(scans)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Skill{}
	for _, skill := range skills {
		byName[skill.Name] = skill
	}
	for _, name := range []string{"imagegen", "skill-creator"} {
		skill, ok := byName[name]
		if !ok || skill.Agent != skillAgentCodex || skill.Source != skillSourceUser {
			t.Fatalf("nested Codex skill %q missing or wrong: %+v", name, skill)
		}
	}
}

// TestDiscoverLocalSkillRootsWSL 验证 WSL 分支装配的扫描根：
// 有 wslDistro/wslHome 时包含 用户级(user) + 插件树(plugin) + 项目级(project)，
// 顺序与优先级与 windows 分支语义一致（user < plugin < project）；无 wslHome 时退化为仅项目级。
func TestDiscoverLocalSkillRootsWSL(t *testing.T) {
	// 本用例硬编码反斜杠 UNC 期望（filepath.Join 在 Windows 下保留 \\wsl$\ 前缀），
	// 仅 Windows 可跑；Linux 上 Join 用 / 会得到混合分隔符，导致断言失败。
	if runtime.GOOS != "windows" {
		t.Skip("仅验证 Windows 本机的 WSL UNC 技能根装配")
	}
	proj := `\\wsl$\Ubuntu\home\tangmaoke\work\app`
	assertRoots := func(t *testing.T, roots []skillScanRoot, want []string) {
		t.Helper()
		// 只比对 absPath，其它字段在每个分支断言。
		if len(roots) != len(want) {
			t.Fatalf("root count: got %d %v, want %d", len(roots), roots, len(want))
		}
		for i, r := range roots {
			if !strings.EqualFold(r.absPath, want[i]) {
				t.Errorf("root[%d].absPath = %q, want %q", i, r.absPath, want[i])
			}
		}
	}

	// 有 WSL home：用户级 + 插件 + 项目级。
	s := &Server{wslDistro: "Ubuntu", wslHome: "/home/tangmaoke"}
	roots := s.discoverLocalSkillRoots(agentTargetEnvWSL, proj)
	wantPaths := make([]string, 0, len(skillDirectories)+len(pluginDirectories)+len(skillDirectories))
	for _, d := range skillDirectories {
		wantPaths = append(wantPaths, filepath.Join(`\\wsl$\Ubuntu\home\tangmaoke`, filepath.FromSlash(d.user)))
	}
	for _, d := range pluginDirectories {
		wantPaths = append(wantPaths, filepath.Join(`\\wsl$\Ubuntu\home\tangmaoke`, filepath.FromSlash(d.root)))
	}
	for _, d := range skillDirectories {
		wantPaths = append(wantPaths, filepath.Join(proj, filepath.FromSlash(d.project)))
	}
	assertRoots(t, roots, wantPaths)
	// 来源 / 优先级 / 环境逐项校验。
	type wantRoot struct {
		source string
		agent  string
		plugin bool
	}
	wants := make([]wantRoot, 0, len(roots))
	for _, d := range skillDirectories {
		wants = append(wants, wantRoot{skillSourceUser, d.agent, false})
	}
	for _, d := range pluginDirectories {
		wants = append(wants, wantRoot{skillSourcePlugin, d.agent, true})
	}
	for _, d := range skillDirectories {
		wants = append(wants, wantRoot{skillSourceProject, d.agent, false})
	}
	for i, r := range roots {
		if r.source != wants[i].source || r.agent != wants[i].agent || r.pluginRoot != wants[i].plugin || r.env != "wsl" {
			t.Errorf("root[%d] meta wrong: got source=%q agent=%q plugin=%v env=%q, want source=%q agent=%q plugin=%v env=wsl",
				i, r.source, r.agent, r.pluginRoot, r.env, wants[i].source, wants[i].agent, wants[i].plugin)
		}
	}
	// 优先级严格递增，保证同名去重 project 胜出。
	for i := 1; i < len(roots); i++ {
		if roots[i].priority <= roots[i-1].priority {
			t.Errorf("priority not increasing at %d: %d <= %d", i, roots[i].priority, roots[i-1].priority)
		}
	}

	// 无 WSL home：退化为仅项目级（回归现状）。
	s0 := &Server{}
	roots0 := s0.discoverLocalSkillRoots(agentTargetEnvWSL, proj)
	if len(roots0) != len(skillDirectories) || roots0[0].source != skillSourceProject || roots0[len(roots0)-1].source != skillSourceProject {
		t.Fatalf("no-WSL-home roots: got %+v, want only project roots", roots0)
	}
}

func TestParseWSLSkillRecordsPreservesScanPriority(t *testing.T) {
	roots := []skillScanRoot{
		{absPath: wslToUncPath("/home/u/.codex/skills", "Ubuntu"), agent: skillAgentCodex, source: skillSourceUser, env: "wsl", priority: 3},
		{absPath: wslToUncPath("/home/u/project/.agents/skills", "Ubuntu"), agent: skillAgentCodex, source: skillSourceProject, env: "wsl", priority: 23},
	}
	output := strings.Join([]string{
		"1", "/home/u/project/.agents/skills/review/SKILL.md", "---\nname: review\ndescription: project\n---",
		"0", "/home/u/.codex/skills/.system/review/SKILL.md", "---\nname: review\ndescription: user\n---",
		"0", "/home/u/.codex/skills/.system/review/nested/SKILL.md", "",
		"0", "/home/u/.codex/skills/incomplete/SKILL.md", "truncated",
	}, "\x00")
	skills, err := resolveSkillScans(parseWSLSkillRecords([]byte(output), roots, "Ubuntu"))
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "review" || skills[0].Source != skillSourceProject || skills[0].Description != "project" {
		t.Fatalf("unexpected WSL skills: %+v", skills)
	}
}

func TestSkillScanOutputReportsIncompleteResults(t *testing.T) {
	record := []byte("0\x00/home/u/.codex/skills/demo/SKILL.md\x00---\nname: demo\n---\n\x00")
	complete := append(append([]byte(nil), record...), skillScanComplete...)
	if output, err := skillScanOutput(complete); err != nil || string(output) != string(record) {
		t.Fatalf("completed scan returned %q, %v", output, err)
	}
	if output, err := skillScanOutput(record); !errors.Is(err, errSkillScanIncomplete) || string(output) != string(record) {
		t.Fatalf("scan without completion token returned %q, %v", output, err)
	}
	oversized := []byte(strings.Repeat("x", nativeSkillOutputLimit) + skillScanComplete)
	if _, err := skillScanOutput(oversized); !errors.Is(err, errSkillScanIncomplete) {
		t.Fatalf("oversized scan returned %v", err)
	}
}

func TestSkillScanTransmitsFrontmatterOnly(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	dir := t.TempDir()
	makeSkillTree(t, dir, ".claude/skills", "demo", "Example", false)
	file := filepath.Join(dir, ".claude", "skills", "demo", skillFile)
	metadata := "---\nname: demo\ndescription: Example\n---\n"
	if err := os.WriteFile(file, []byte(metadata+strings.Repeat("body-marker\n", 10000)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := shellQuote(filepath.ToSlash(filepath.Dir(filepath.Dir(file))))
	out, err := exec.CommandContext(ctx, sh, "-c", skillScanScript([]string{skillFindAndCat(root, "", "")})).Output()
	if err != nil {
		t.Fatal(err)
	}
	output, err := skillScanOutput(out)
	if err != nil || !strings.Contains(string(output), metadata) || strings.Contains(string(output), "body-marker") {
		t.Fatalf("unexpected metadata output: %q, %v", output, err)
	}
}

func TestSkillScanDistinguishesMissingAndBlockedRoots(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	root := t.TempDir()
	makeSkillTree(t, root, "readable root", "visible", "Readable skill", false)
	blocked := filepath.Join(root, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(blocked, 0o700) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, sh, "-c", `test ! -x "$1"`, "sh", filepath.ToSlash(blocked)).Run(); err != nil {
		t.Skip("test account can traverse directories without execute permission")
	}
	visible := skillFindAndCat(shellQuote(filepath.ToSlash(filepath.Join(root, "readable root"))), "", "")
	for _, fixture := range []struct {
		name string
		dir  string
		want error
	}{
		{"missing", filepath.Join(root, "missing", "skills"), nil},
		{"blocked", filepath.Join(blocked, "skills"), errSkillScanIncomplete},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			check := skillFindAndCat(shellQuote(filepath.ToSlash(fixture.dir)), "", "")
			out, err := exec.CommandContext(ctx, sh, "-c", skillScanScript([]string{check, visible})).Output()
			if err != nil {
				t.Fatal(err)
			}
			records, err := skillScanOutput(out)
			if !errors.Is(err, fixture.want) || !strings.Contains(string(records), "name: visible") {
				t.Fatalf("unexpected scan: %q, %v", records, err)
			}
		})
	}
}

func TestSkillScanSkipsUnreadableMetadata(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	root := t.TempDir()
	makeSkillTree(t, root, ".", "unreadable", "hidden", false)
	makeSkillTree(t, root, ".", "readable", "visible", false)
	// 不依赖账户权限，强制制造读取错误。
	script := `head() {
  case "$4" in
    */unreadable/SKILL.md) return 1 ;;
    *) command head "$@" ;;
  esac
}
` + nativeSkillRecords
	unreadable := filepath.ToSlash(filepath.Join(root, "unreadable", skillFile))
	readable := filepath.ToSlash(filepath.Join(root, "readable", skillFile))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, sh, "-c", script, "sh", "0", unreadable, readable).Output()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("expected incomplete scan: %q, %v", out, err)
	}
	if strings.Contains(string(out), "/unreadable/") || !strings.Contains(string(out), "name: readable") {
		t.Fatalf("inconsistent skill records: %q", out)
	}
}

// waitRemoteSnapshotSkillsIdle 等待某个 key 的后台补扫结束。
// remoteSnapshotSkills 只读缓存并异步补扫，测试断言缓存内容前必须先等它落地。
func waitRemoteSnapshotSkillsIdle(t *testing.T, s *Server, key string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.snapshotSkillsMu.Lock()
		_, loading := s.snapshotSkillsLoading[key]
		s.snapshotSkillsMu.Unlock()
		if !loading {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("后台技能扫描未在期限内结束")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// remoteSnapshotSkills 的契约是“只读缓存、不扫描”。这里用一个真正阻塞的扫描器证明
// 请求路径不会等它：旧实现是同步扫描，WSL/SSH 项目让 /api/remote/snapshot 跑到
// 35~67 秒，Agent 60 秒超时后整份快照都丢了。
func TestRemoteSnapshotSkillsDoesNotWaitForBackgroundScan(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-nonblocking", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	s.snapshotSkillsMu.Lock()
	s.snapshotSkillsCache = map[string]snapshotSkillsEntry{
		key: {skills: []Skill{{Name: "cached"}}, at: time.Now().Add(-2 * remoteSnapshotSkillsTTL)},
	}
	s.snapshotSkillsMu.Unlock()

	release := make(chan struct{})
	started := make(chan struct{})
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		close(started)
		<-release
		return []Skill{{Name: "fresh"}}, nil
	}

	begin := time.Now()
	skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex)
	if elapsed := time.Since(begin); elapsed > 500*time.Millisecond {
		t.Fatalf("snapshot skill read blocked for %s", elapsed)
	}
	if len(skills) != 1 || skills[0].Name != "cached" {
		t.Fatalf("stale cache was not returned while scanning: %+v", skills)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background scan was not started")
	}
	close(release)
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	entry := s.snapshotSkillsCache[key]
	s.snapshotSkillsMu.Unlock()
	if len(entry.skills) != 1 || entry.skills[0].Name != "fresh" {
		t.Fatalf("background scan result was not cached: %+v", entry.skills)
	}
}

// 部分成功的扫描（WSL 原生扫描失败但 UNC 回退扫到了技能、插件状态查询失败等）
// 必须照常缓存并返回给手机：桌面端的 /skills?view=base 同样把这种结果标成 partial
// 后返回。丢弃部分结果会让手机端“永远没有技能”，而桌面端看得到。
func TestRemoteSnapshotSkillsKeepsPartialScanResults(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-partial", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		return []Skill{{Name: "partial"}}, errSkillScanIncomplete
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 0 {
		t.Fatalf("first scan should return empty before the background scan completes: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	entry, cached := s.snapshotSkillsCache[key]
	_, retrying := s.snapshotSkillsRetry[key]
	failures := s.snapshotSkillsFailures[key]
	s.snapshotSkillsMu.Unlock()
	if !cached || len(entry.skills) != 1 || entry.skills[0].Name != "partial" {
		t.Fatalf("partial scan result was not cached: cached=%v skills=%+v", cached, entry.skills)
	}
	if !retrying || failures != 1 {
		t.Fatalf("partial result must be served and backed off: retrying=%v failures=%d", retrying, failures)
	}
	// 部分结果的缓存窗口被缩短到退避窗口：约 30 秒后重新尝试完整扫描。
	if age := time.Since(entry.at); age < remoteSnapshotSkillsTTL-remoteSnapshotSkillsRetryDelay-5*time.Second {
		t.Fatalf("partial result cache window is too long: age=%s", age)
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 1 || skills[0].Name != "partial" {
		t.Fatalf("partial result was not returned to the snapshot: %+v", skills)
	}
}

// 已有完整结果时，新一轮只扫到部分结果不能把完整列表换掉（手机端技能会无谓缩水）；
// 保留旧值并进入退避重试即可。
func TestRemoteSnapshotSkillsKeepsPreviousResultWhenPartial(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-partial-previous", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	s.snapshotSkillsMu.Lock()
	s.snapshotSkillsCache = map[string]snapshotSkillsEntry{
		key: {skills: []Skill{{Name: "complete"}}, at: time.Now().Add(-2 * remoteSnapshotSkillsTTL), complete: true},
	}
	delete(s.snapshotSkillsRetry, key)
	delete(s.snapshotSkillsFailures, key)
	s.snapshotSkillsMu.Unlock()
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		return []Skill{{Name: "partial"}}, errSkillScanIncomplete
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 1 || skills[0].Name != "complete" {
		t.Fatalf("previous complete result was not returned: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	entry := s.snapshotSkillsCache[key]
	_, retrying := s.snapshotSkillsRetry[key]
	failures := s.snapshotSkillsFailures[key]
	s.snapshotSkillsMu.Unlock()
	if len(entry.skills) != 1 || entry.skills[0].Name != "complete" {
		t.Fatalf("partial result replaced the previous complete list: %+v", entry.skills)
	}
	if !retrying || failures != 1 {
		t.Fatalf("partial result must schedule a retry: retrying=%v failures=%d", retrying, failures)
	}
}

// 已有部分结果时，后续的部分结果仍然要写入：环境持续部分失败不代表技能没变。
func TestRemoteSnapshotSkillsRefreshesPartialCache(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-partial-refresh", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	s.snapshotSkillsMu.Lock()
	s.snapshotSkillsCache = map[string]snapshotSkillsEntry{
		key: {skills: []Skill{{Name: "old-partial"}}, at: time.Now().Add(-2 * remoteSnapshotSkillsTTL)},
	}
	delete(s.snapshotSkillsRetry, key)
	delete(s.snapshotSkillsFailures, key)
	s.snapshotSkillsMu.Unlock()
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		return []Skill{{Name: "new-partial"}}, errSkillScanIncomplete
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 1 || skills[0].Name != "old-partial" {
		t.Fatalf("stale partial result was not returned before refresh: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	entry := s.snapshotSkillsCache[key]
	_, retrying := s.snapshotSkillsRetry[key]
	failures := s.snapshotSkillsFailures[key]
	s.snapshotSkillsMu.Unlock()
	if len(entry.skills) != 1 || entry.skills[0].Name != "new-partial" || entry.complete {
		t.Fatalf("partial cache was not refreshed: %+v", entry)
	}
	if !retrying || failures != 1 {
		t.Fatalf("partial result must be served and backed off: retrying=%v failures=%d", retrying, failures)
	}
}

// 补扫 goroutine 里的 panic 必须被兜住：裸 goroutine 逃逸的 panic 会带走整个控制服务。
func TestRemoteSnapshotSkillsRecoversFromScanPanic(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-panic", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		panic("scan exploded")
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 0 {
		t.Fatalf("first scan should return empty before the background scan completes: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	_, cached := s.snapshotSkillsCache[key]
	retryAt, retrying := s.snapshotSkillsRetry[key]
	s.snapshotSkillsMu.Unlock()
	if cached || !retrying || time.Until(retryAt) <= 0 {
		t.Fatalf("panicking scan must be backed off, not cached: cached=%v retrying=%v retryAt=%s", cached, retrying, retryAt)
	}
}

func TestRemoteSnapshotSkillsCachesSuccessfulScan(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-success", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	scans := 0
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		scans++
		return []Skill{{Name: "ok"}}, nil
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 0 {
		t.Fatalf("first scan should return empty before the background scan completes: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	entry, cached := s.snapshotSkillsCache[key]
	s.snapshotSkillsMu.Unlock()
	if !cached || len(entry.skills) != 1 || entry.skills[0].Name != "ok" {
		t.Fatalf("successful scan was not cached: cached=%v skills=%+v", cached, entry.skills)
	}
	// 新鲜缓存不得再触发扫描。
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		t.Error("fresh cache must not trigger another scan")
		return nil, nil
	}
	if skills := s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex); len(skills) != 1 || skills[0].Name != "ok" {
		t.Fatalf("fresh cache was not returned: %+v", skills)
	}
	if scans != 1 {
		t.Fatalf("scan count = %d, want 1", scans)
	}
}

func TestRemoteSnapshotSkillsBacksOffOnRepeatedFailures(t *testing.T) {
	s := newTestServer(t)
	project := Project{ID: "skill-backoff", Path: t.TempDir(), Runner: "windows-local"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	s.snapshotSkillsScan = func(context.Context, Project, string, skillView) ([]Skill, error) {
		return nil, errSkillScanIncomplete
	}
	var previousWait time.Duration
	for attempt := 1; attempt <= 3; attempt++ {
		// 模拟退避到期：删掉重试时刻，但不重置连续失败次数。
		s.snapshotSkillsMu.Lock()
		delete(s.snapshotSkillsRetry, key)
		s.snapshotSkillsMu.Unlock()
		s.remoteSnapshotSkills(context.Background(), project, skillAgentCodex)
		waitRemoteSnapshotSkillsIdle(t, s, key)
		s.snapshotSkillsMu.Lock()
		retryAt, retrying := s.snapshotSkillsRetry[key]
		failures := s.snapshotSkillsFailures[key]
		s.snapshotSkillsMu.Unlock()
		if !retrying || failures != attempt {
			t.Fatalf("attempt %d: retrying=%v failures=%d", attempt, retrying, failures)
		}
		wait := time.Until(retryAt)
		if attempt > 1 && wait <= previousWait {
			t.Fatalf("retry delay did not grow: attempt=%d wait=%s previous=%s", attempt, wait, previousWait)
		}
		previousWait = wait
	}
}

func TestRemoteSnapshotDoesNotCacheIncompleteSkills(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	project := Project{ID: "skill-cache", Path: t.TempDir(), Runner: "ssh-unavailable"}
	key := project.ID + "\x00" + project.Runner + "\x00" + project.Path + "\x00" + skillAgentCodex
	// 快照路径不等扫描：没有缓存时先返回空数组，扫描结果只走后台。
	if skills := s.remoteSnapshotSkills(ctx, project, skillAgentCodex); len(skills) != 0 {
		t.Fatalf("first scan should return empty before the background scan completes: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	cached := len(s.snapshotSkillsCache)
	s.snapshotSkillsMu.Unlock()
	if cached != 0 {
		t.Fatalf("failed first scan was cached: %d entries", cached)
	}
	s.snapshotSkillsMu.Lock()
	s.snapshotSkillsCache = map[string]snapshotSkillsEntry{
		key: {skills: []Skill{{Name: "last-complete"}}, at: time.Now().Add(-2 * remoteSnapshotSkillsTTL), complete: true},
	}
	// 清掉上一轮失败留下的退避记录，确保这一次真的会触发后台补扫。
	delete(s.snapshotSkillsRetry, key)
	lastScan := s.snapshotSkillsCache[key].at
	s.snapshotSkillsMu.Unlock()
	if skills := s.remoteSnapshotSkills(ctx, project, skillAgentCodex); len(skills) != 1 || skills[0].Name != "last-complete" {
		t.Fatalf("failed scan replaced last complete result: %+v", skills)
	}
	waitRemoteSnapshotSkillsIdle(t, s, key)
	s.snapshotSkillsMu.Lock()
	defer s.snapshotSkillsMu.Unlock()
	if s.snapshotSkillsCache[key].at != lastScan {
		t.Fatal("failed scan extended the fresh cache window")
	}
}

func TestSkillViewsShowUnavailableSSHScanWithoutChangingLegacyArray(t *testing.T) {
	server := newTestServer(t)
	_, err := server.db.Exec(`insert into projects (id,name,path,runner,git_branch,claude_ready,created_at)
		values ('ssh-skill-project','Skill project','/srv/project','ssh-offline','main',0,?)`, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"?agentId=codex", "[]"},
		{"?agentId=codex&view=base", "{\"skills\":[],\"status\":\"failed\"}"},
	} {
		recorder := httptest.NewRecorder()
		server.routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/projects/ssh-skill-project/skills"+tc.query, nil))
		if recorder.Code != http.StatusOK || !json.Valid(recorder.Body.Bytes()) || strings.TrimSpace(recorder.Body.String()) != tc.want {
			t.Fatalf("%s: status=%d body=%s", tc.query, recorder.Code, recorder.Body.String())
		}
	}
}

func TestParseRemoteSkillOutput(t *testing.T) {
	marker := remoteSkillOutputMarker
	home := "/home/usr"
	proj := "/home/usr/work/app"
	output := "" +
		marker + "/home/usr/.claude/skills/alpha/SKILL.md\n---\nname: alpha\ndescription: Alpha skill\n---\nbody\n" +
		marker + "/home/usr/work/app/.codex/skills/beta/SKILL.md\n---\nname: beta\ndescription: Beta codex skill\n---\n"
	skills := parseRemoteSkillOutput(output, home, proj, "")
	byName := map[string]Skill{}
	for _, sk := range skills {
		byName[sk.Agent+":"+sk.Name] = sk
	}
	if sk, ok := byName[skillAgentClaude+":alpha"]; !ok || sk.Agent != skillAgentClaude || sk.Source != skillSourceUser || sk.Env != "remote-linux" {
		t.Errorf("alpha: %+v", sk)
	}
	if sk, ok := byName[skillAgentCodex+":beta"]; !ok || sk.Agent != skillAgentCodex || sk.Source != skillSourceProject {
		t.Errorf("beta: %+v", sk)
	}
	// 按 agentID 过滤。
	codexOnly := parseRemoteSkillOutput(output, home, proj, skillAgentCodex)
	if len(codexOnly) != 1 || codexOnly[0].Name != "beta" {
		t.Errorf("codex-only filter: %+v", codexOnly)
	}
}

// 远端 find 会递归列出技能目录内部的 SKILL.md；与本地/WSL 一致，只保留外层技能。
func TestParseRemoteSkillOutputPrunesNestedSkills(t *testing.T) {
	home := "/home/u"
	proj := "/home/u/work/app"
	marker := remoteSkillOutputMarker
	output := "" +
		marker + "/home/u/work/app/.codex/skills/outer/SKILL.md\n---\nname: outer\n---\n" +
		marker + "/home/u/work/app/.codex/skills/outer/inner/SKILL.md\n---\nname: inner\n---\n"
	skills := parseRemoteSkillOutput(output, home, proj, skillAgentCodex)
	if len(skills) != 1 || skills[0].Name != "outer" {
		t.Fatalf("nested remote skill should be pruned: %+v", skills)
	}
}

// TestParseRemoteSkillOutputSkipsDisabledPlugins 钉住 SSH 分支的禁用过滤：
// 远端插件路径是 Linux 路径，必须与远端 CLI 报出的 installPath 直接比对。
func TestParseRemoteSkillOutputSkipsDisabledPlugins(t *testing.T) {
	home := "/home/u"
	proj := "/home/u/work/app"
	marker := remoteSkillOutputMarker
	output := "" +
		marker + "/home/u/.claude/plugins/cache/demo/on/skills/alpha/SKILL.md\n---\nname: alpha\ndescription: on\n---\n" +
		marker + "/home/u/.claude/plugins/cache/demo/off/skills/beta/SKILL.md\n---\nname: beta\ndescription: off\n---\n"
	skills := parseRemoteSkillOutputExcept(output, home, proj, "", []string{"/home/u/.claude/plugins/cache/demo/off"})
	if len(skills) != 1 || skills[0].Name != "alpha" {
		t.Fatalf("被禁用插件目录下的技能应被丢弃：%+v", skills)
	}
}

// TestParseRemoteSkillOutputProjectWins 验证同名技能"后者覆盖前者"：
// 远端命令顺序 user → plugin → project，故 user 级 alpha 应被 project 级 alpha 覆盖（source=project）。
func TestParseRemoteSkillOutputProjectWins(t *testing.T) {
	home := "/home/u"
	proj := "/home/u/work/app"
	marker := remoteSkillOutputMarker
	output := "" +
		marker + "/home/u/.claude/skills/alpha/SKILL.md\n---\nname: alpha\ndescription: USER version\n---\n" +
		marker + "/home/u/.claude/plugins/p/skills/alpha/SKILL.md\n---\nname: alpha\ndescription: PLUGIN version\n---\n" +
		marker + "/home/u/work/app/.claude/skills/alpha/SKILL.md\n---\nname: alpha\ndescription: PROJECT version\n---\n"
	skills := parseRemoteSkillOutput(output, home, proj, "")
	var alpha *Skill
	for i := range skills {
		if skills[i].Name == "alpha" {
			alpha = &skills[i]
		}
	}
	if alpha == nil {
		t.Fatal("alpha skill missing")
	}
	if alpha.Source != skillSourceProject || alpha.Description != "PROJECT version" {
		t.Errorf("expected project to win, got source=%q desc=%q", alpha.Source, alpha.Description)
	}
}

func TestSkillAgentAndSourceForRemotePath(t *testing.T) {
	home := "/home/u"
	proj := "/home/u/work/app"
	if got := skillAgentForRemotePath("/home/u/.codex/skills/x/SKILL.md"); got != skillAgentCodex {
		t.Errorf("codex path agent: got %q", got)
	}
	if got := skillAgentForRemotePath("/home/u/.claude/plugins/p/skills/x/SKILL.md"); got != skillAgentClaude {
		t.Errorf("plugin path agent: got %q", got)
	}
	if got := skillSourceForRemotePath("/home/u/.claude/plugins/p/skills/x/SKILL.md", home, proj); got != skillSourcePlugin {
		t.Errorf("plugin source: got %q", got)
	}
	if got := skillSourceForRemotePath(proj+"/.claude/skills/x/SKILL.md", home, proj); got != skillSourceProject {
		t.Errorf("project source: got %q", got)
	}
	if got := skillSourceForRemotePath(home+"/.claude/skills/x/SKILL.md", home, proj); got != skillSourceUser {
		t.Errorf("user source: got %q", got)
	}
}

func TestRemoteSkillsUseAnchoredRootsAndNativePriority(t *testing.T) {
	for _, project := range []string{"/srv/plugins/app", "/home/u/.claude/skills/app"} {
		output := remoteSkillOutputMarker + project + "/.cursor/skills/x/SKILL.md\n---\nname: x\ndescription: native\n---\n"
		got := parseRemoteSkillOutput(output, "/home/u", project, "")
		if len(got) != 1 || got[0].Agent != "cursor" || got[0].Source != skillSourceProject {
			t.Errorf("project %s: %+v", project, got)
		}
	}
	// Discovery output order must not decide which directory overrides a compatibility root.
	project := "/srv/app"
	output := remoteSkillOutputMarker + project + "/.cursor/skills/x/SKILL.md\n---\nname: x\ndescription: native\n---\n" +
		remoteSkillOutputMarker + project + "/.claude/skills/x/SKILL.md\n---\nname: x\ndescription: compatibility\n---\n"
	got := parseRemoteSkillOutput(output, "/home/u", project, "cursor")
	if len(got) != 1 || got[0].Description != "native" {
		t.Errorf("native directory should win: %+v", got)
	}
	output = remoteSkillOutputMarker + "/elsewhere/.cursor/skills/x/SKILL.md\n---\nname: x\n---\n"
	if got := parseRemoteSkillOutput(output, "/home/u", project, ""); len(got) != 0 {
		t.Errorf("unscanned root accepted: %+v", got)
	}
}

// TestDiscoverSkillsForProjectLocalWindows 验证本地 windows 分支 + agentId 过滤，
// 走完整的 discoverProjectSkills（resolveAgentTargetEnv -> 扫描 -> 去重 -> 过滤）。
// 用零值 Server：本地路径不触 DB，也不触 runnerRegistry。
func TestDiscoverSkillsForProjectLocalWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("仅验证 windows 本机分支")
	}
	proj := t.TempDir()
	// 项目内同时放 claude 与 codex 的项目级技能。
	makeSkillTree(t, proj, ".claude/skills", "claude-proj", "A claude project skill", false)
	makeSkillTree(t, proj, ".codex/skills", "codex-proj", "A codex project skill", false)

	s := &Server{}
	p := Project{Runner: "windows-local", Path: proj}

	// 本地 windows 分支会合并真实用户/插件技能 + 项目级技能，因此不断言精确数量，
	// 只断言：项目级 claude 技能存在、agentId 过滤正确（claude 结果不含 codex 技能）。
	claudeSkills, _ := s.discoverProjectSkills(context.Background(), p, skillAgentClaude, "")
	byName := map[string]Skill{}
	for _, sk := range claudeSkills {
		byName[sk.Name] = sk
	}
	owned, ok := byName["claude-proj"]
	if !ok || owned.Agent != skillAgentClaude || owned.Source != skillSourceProject || owned.Env != "windows" {
		t.Fatalf("claude project skill missing/wrong: %+v", owned)
	}
	for name, sk := range byName {
		if sk.Agent != skillAgentClaude {
			t.Errorf("claude-agent query returned non-claude skill %q (%s)", name, sk.Agent)
		}
	}
	if _, has := byName["codex-proj"]; has {
		t.Errorf("claude-agent query must not include codex project skill")
	}

	codexSkills, _ := s.discoverProjectSkills(context.Background(), p, skillAgentCodex, "")
	byNameCodex := map[string]Skill{}
	for _, sk := range codexSkills {
		byNameCodex[sk.Name] = sk
	}
	if owned, ok := byNameCodex["codex-proj"]; !ok || owned.Agent != skillAgentCodex {
		t.Fatalf("codex project skill missing/wrong: %+v", owned)
	}
	for name, sk := range byNameCodex {
		if sk.Agent != skillAgentCodex {
			t.Errorf("codex-agent query returned non-codex skill %q (%s)", name, sk.Agent)
		}
	}

	all, _ := s.discoverProjectSkills(context.Background(), p, "", "")
	byNameAll := map[string]Skill{}
	for _, sk := range all {
		byNameAll[sk.Name] = sk
	}
	if _, ok := byNameAll["claude-proj"]; !ok {
		t.Errorf("empty agent query should include claude project skill")
	}
	if _, ok := byNameAll["codex-proj"]; !ok {
		t.Errorf("empty agent query should include codex project skill")
	}
}
