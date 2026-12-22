package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

func (b projectBotBaseline) folderDiff(ctx context.Context, base, changed map[string]projectBotFile) (string, error) {
	var patch strings.Builder
	for _, key := range slices.Sorted(maps.Keys(changed)) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		file := changed[key]
		old, ok := base[key]
		if !ok {
			var err error
			old, err = b.file(ctx, file.Path)
			if err != nil {
				return "", err
			}
		}
		if old.Path != file.Path || !projectBotFolderAllowed(file.Path) || !projectBotEditablePath(file.Path) {
			return "", errors.New("目录补丁包含无效或冲突的路径")
		}
		if old.hash() == file.hash() && old.Executable == file.Executable {
			continue
		}
		if !utf8.Valid(old.Data) || !utf8.Valid(file.Data) || bytes.IndexByte(old.Data, 0) >= 0 || bytes.IndexByte(file.Data, 0) >= 0 {
			return "", errors.New("目录快照只支持导出 UTF-8 文本补丁")
		}
		writeProjectBotFolderDiff(&patch, old, file)
		if patch.Len() > 24<<20 {
			return "", errors.New("补丁输出超过上限")
		}
	}
	return patch.String(), nil
}

func projectBotPatchPath(name string) string {
	var out strings.Builder
	out.WriteByte('"')
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c == '"' || c == '\\':
			out.WriteByte('\\')
			out.WriteByte(c)
		case c < 32 || c >= 127:
			fmt.Fprintf(&out, "\\%03o", c)
		default:
			out.WriteByte(c)
		}
	}
	out.WriteByte('"')
	return out.String()
}

func writeProjectBotFolderDiff(out *strings.Builder, old, file projectBotFile) {
	left, right := projectBotPatchPath("a/"+file.Path), projectBotPatchPath("b/"+file.Path)
	fmt.Fprintf(out, "diff --git %s %s\n", left, right)
	mode := func(executable bool) string {
		if executable {
			return "100755"
		}
		return "100644"
	}
	switch {
	case old.Deleted:
		fmt.Fprintf(out, "new file mode %s\n", mode(file.Executable))
		left = "/dev/null"
	case file.Deleted:
		fmt.Fprintf(out, "deleted file mode %s\n", mode(old.Executable))
		right = "/dev/null"
	case old.Executable != file.Executable:
		fmt.Fprintf(out, "old mode %s\nnew mode %s\n", mode(old.Executable), mode(file.Executable))
	}
	if bytes.Equal(old.Data, file.Data) {
		return
	}
	// Keep terminators so CRLF and missing final newlines round-trip exactly.
	lines := func(data []byte) []string {
		items := strings.SplitAfter(string(data), "\n")
		if items[len(items)-1] == "" {
			items = items[:len(items)-1]
		}
		return items
	}
	before, after := lines(old.Data), lines(file.Data)
	prefix, suffix := 0, 0
	for prefix < min(len(before), len(after)) && before[prefix] == after[prefix] {
		prefix++
	}
	for suffix < min(len(before), len(after))-prefix && before[len(before)-1-suffix] == after[len(after)-1-suffix] {
		suffix++
	}
	start := max(0, prefix-3)
	contextAfter := min(suffix, 3)
	oldEnd, newEnd := len(before)-suffix, len(after)-suffix
	rangeText := func(end int) string {
		count := end + contextAfter - start
		first := start + 1
		if count == 0 {
			first = start
		}
		return fmt.Sprintf("%d,%d", first, count)
	}
	fmt.Fprintf(out, "--- %s\n+++ %s\n@@ -%s +%s @@\n", left, right, rangeText(oldEnd), rangeText(newEnd))
	write := func(marker byte, items []string) {
		for _, line := range items {
			out.WriteByte(marker)
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	write(' ', before[start:prefix])
	write('-', before[prefix:oldEnd])
	write('+', after[prefix:newEnd])
	write(' ', before[oldEnd:oldEnd+contextAfter])
}
