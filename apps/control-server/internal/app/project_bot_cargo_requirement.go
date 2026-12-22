package app

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
)

var (
	projectBotCargoTestLiteral = regexp.MustCompile(`(?i)\bcargo[ \t]+test(?:[ \t\x60。，；、!?！？]|$)`)
	projectBotCargoDirective   = regexp.MustCompile(`(?i)(?:执行|运行|复跑|补跑|跑|使用|通过|验收命令|验证命令|\b(?:run|rerun|execute|verify with))[\s:：]*$`)
	projectBotCargoNonRequest  = regexp.MustCompile(`(?i)(?:(?:不要|无需|不必|不用|不需要|无法|不能|未能|已经|此前|上次|例如|示例)(?:再|先|额外|重新|实际)?|\b(?:do not|don't|cannot|can't|already|previously|example))[\s:：]*$`)
)

// A structured requirement is authoritative. Recover a literal command from a
// task instruction when the caller omitted it, including for saved tasks.
func projectBotCargoRequirement(stored, instruction string) (string, error) {
	if stored != "" {
		return stored, nil
	}
	var required []string
	for _, line := range strings.Split(instruction, "\n") {
		for _, match := range projectBotCargoTestLiteral.FindAllStringIndex(line, -1) {
			prefix := strings.TrimSpace(line[:match[0]])
			quoted := strings.HasSuffix(prefix, "`")
			prefix = strings.TrimSpace(strings.TrimSuffix(prefix, "`"))
			clause := prefix
			if phrases := strings.FieldsFunc(prefix, func(r rune) bool { return strings.ContainsRune("，,。；;！？!?", r) }); len(phrases) > 0 {
				clause = strings.TrimSpace(phrases[len(phrases)-1])
			}
			if prefix != "" && prefix != "-" && prefix != "*" {
				directive := projectBotCargoDirective.FindStringIndex(clause)
				if directive == nil || projectBotCargoNonRequest.MatchString(clause[:directive[0]]) {
					continue
				}
			}
			command := line[match[0]:]
			if quoted {
				var closed bool
				command, _, closed = strings.Cut(command, "`")
				if !closed {
					return "", errors.New("Cargo 验收命令的引号不完整，请用 cargoTest 提供准确参数")
				}
			} else if end := strings.IndexAny(command, "。，；、！？!?"); end >= 0 {
				command = command[:end]
			}
			fields := strings.Fields(command)
			args := append([]string{"test"}, fields[2:]...)
			if strings.ContainsAny(command, "\x60\"'|&;<>#$") || (!quoted && strings.IndexFunc(command, func(r rune) bool { return r > 127 }) >= 0) ||
				validateProjectBotCheck(projectBotCheckCommand{Program: "cargo", Args: args}) != nil {
				return "", errors.New("请用 cargoTest 提供这条 Cargo 验收命令的准确参数")
			}
			if len(required) > 0 && !slices.Equal(required, args) {
				return "", errors.New("任务里有多条 Cargo 验收命令，请明确必跑的命令")
			}
			required = args
		}
	}
	if required == nil {
		return "", nil
	}
	raw, _ := json.Marshal(required)
	return string(raw), nil
}
