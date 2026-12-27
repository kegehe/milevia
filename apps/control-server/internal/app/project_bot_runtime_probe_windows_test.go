//go:build windows

package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestProjectBotSandboxedRuntimes(t *testing.T) {
	if os.Getenv("MILEVIA_TEST_PROJECT_BOT_RUNTIMES") != "1" {
		t.Skip("set MILEVIA_TEST_PROJECT_BOT_RUNTIMES=1 with Go, Python, npm and Rust MSVC tools installed")
	}
	for _, test := range []struct {
		command projectBotCheckCommand
		files   map[string]string
		token   string
	}{
		{projectBotCheckCommand{Program: "npm", Args: []string{"test"}}, map[string]string{
			"package.json": `{"name":"bot-fixture","scripts":{"test":"node check.cjs"}}`,
			"check.cjs":    `console.log("npm fixture passed");`,
		}, "npm fixture passed"},
		{projectBotCheckCommand{Program: "go", Args: []string{"test", "./..."}}, map[string]string{
			"go.mod":      "module example.invalid/botprobe\ngo 1.25\n",
			"bot_test.go": "package bot\nimport \"testing\"\nfunc TestFixture(t *testing.T) { t.TempDir() }\n",
		}, "ok"},
		{projectBotCheckCommand{Program: "python", Args: []string{"check.py"}}, map[string]string{
			"check.py": "assert 1 + 1 == 2\nprint('python fixture passed')\n",
		}, "python fixture passed"},
		{projectBotCheckCommand{Program: "cmd", Args: []string{"/c", "echo cmd fixture passed"}}, nil, "cmd fixture passed"},
		{projectBotCheckCommand{Program: "cargo", Args: []string{"test", "--lib"}}, map[string]string{
			"Cargo.toml": "[package]\nname = 'bot-fixture'\nversion = '0.1.0'\nedition = '2021'\n[lib]\npath = 'lib.rs'\n",
			"Cargo.lock": "version = 4\n[[package]]\nname = 'bot-fixture'\nversion = '0.1.0'\n",
			"lib.rs":     `#[test] fn sandbox_fixture() { assert_eq!(2 + 2, 4); }`,
		}, "test result: ok. 1 passed"},
	} {
		t.Run(test.command.Program, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), projectBotCheckTimeout(test.command.Program))
			defer cancel()
			root := t.TempDir()
			work := filepath.Join(root, "candidate")
			if err := os.Mkdir(work, 0700); err != nil {
				t.Fatal(err)
			}
			for name, contents := range test.files {
				if err := os.WriteFile(filepath.Join(work, name), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stdout, stderr, quiet, err := runProjectBotSandboxedCheck(ctx, root, work, supervisionJobPrefix+uuid.NewString(), test.command)
			output := stdout + "\n" + stderr
			if err != nil || !quiet || !strings.Contains(output, test.token) {
				t.Fatalf("quiet=%v error=%v output=%q", quiet, err, output)
			}
		})
	}
}
