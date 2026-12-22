package app

import "testing"

func TestProjectBotCargoRequirementFromTaskInstruction(t *testing.T) {
	const command = `["test","-p","note-core","--lib","snapshot::"]`
	for _, tt := range []struct {
		name, stored, instruction, want string
		ambiguous                       bool
	}{
		{name: "plain", instruction: "修复无法保存的问题后执行 cargo test -p note-core --lib snapshot::", want: command},
		{name: "quoted", instruction: "验收命令 `cargo test -p note-core --lib snapshot::`，通过再交付。", want: command},
		{name: "quoted Unicode filter", instruction: "执行 `cargo test --lib snapshot::备份`。", want: `["test","--lib","snapshot::备份"]`},
		{name: "structured arguments take precedence", stored: `["test","--lib","a b"]`, instruction: `执行 cargo test --lib "a b"`, want: `["test","--lib","a b"]`},
		{name: "discussion", instruction: "评估 cargo test 是否适合这个项目"},
		{name: "negative", instruction: "这次不需要重新执行 `cargo test`"},
		{name: "past evidence", instruction: "上次运行 cargo test 返回了错误"},
		{name: "negative then affirmative", instruction: "无需先运行 cargo test，改完后执行 `cargo test -p note-core --lib snapshot::`。", want: command},
		{name: "shell sequence", instruction: "执行 `cargo test && node smoke.cjs`", ambiguous: true},
		{name: "multiple commands", instruction: "执行 `cargo test --lib alpha`，然后执行 `cargo test --lib beta`。", ambiguous: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := projectBotCargoRequirement(tt.stored, tt.instruction)
			if got != tt.want || (err != nil) != tt.ambiguous {
				t.Fatalf("requirement = %q, error = %v, want %q, ambiguous = %v", got, err, tt.want, tt.ambiguous)
			}
		})
	}
}
